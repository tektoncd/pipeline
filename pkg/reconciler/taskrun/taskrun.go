/*
Copyright 2019 The Tekton Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package taskrun

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tektoncd/pipeline/pkg/apis/config"
	"github.com/tektoncd/pipeline/pkg/apis/pipeline"
	pipelineErrors "github.com/tektoncd/pipeline/pkg/apis/pipeline/errors"
	"github.com/tektoncd/pipeline/pkg/apis/pipeline/pod"
	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	clientset "github.com/tektoncd/pipeline/pkg/client/clientset/versioned"
	taskrunreconciler "github.com/tektoncd/pipeline/pkg/client/injection/reconciler/pipeline/v1/taskrun"
	listers "github.com/tektoncd/pipeline/pkg/client/listers/pipeline/v1"
	alphalisters "github.com/tektoncd/pipeline/pkg/client/listers/pipeline/v1alpha1"
	ctrl "github.com/tektoncd/pipeline/pkg/controller"
	"github.com/tektoncd/pipeline/pkg/internal/affinityassistant"
	"github.com/tektoncd/pipeline/pkg/internal/computeresources"
	"github.com/tektoncd/pipeline/pkg/internal/defaultresourcerequirements"
	resolutionutil "github.com/tektoncd/pipeline/pkg/internal/resolution"
	podconvert "github.com/tektoncd/pipeline/pkg/pod"
	tknreconciler "github.com/tektoncd/pipeline/pkg/reconciler"
	"github.com/tektoncd/pipeline/pkg/reconciler/apiserver"
	"github.com/tektoncd/pipeline/pkg/reconciler/events"
	"github.com/tektoncd/pipeline/pkg/reconciler/taskrun/resources"
	"github.com/tektoncd/pipeline/pkg/reconciler/volumeclaim"
	"github.com/tektoncd/pipeline/pkg/remote"
	resolution "github.com/tektoncd/pipeline/pkg/remoteresolution/resource"
	resolutioncommon "github.com/tektoncd/pipeline/pkg/resolution/common"
	"github.com/tektoncd/pipeline/pkg/spire"
	"github.com/tektoncd/pipeline/pkg/taskrunmetrics"
	"github.com/tektoncd/pipeline/pkg/trustedresources"
	"github.com/tektoncd/pipeline/pkg/workspace"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	corev1Listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/utils/clock"
	"knative.dev/pkg/apis"
	"knative.dev/pkg/changeset"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/kmap"
	"knative.dev/pkg/kmeta"
	"knative.dev/pkg/logging"
	pkgreconciler "knative.dev/pkg/reconciler"
	"sigs.k8s.io/yaml"
)

// Reconciler implements controller.Reconciler for Configuration resources.
type Reconciler struct {
	KubeClientSet     kubernetes.Interface
	PipelineClientSet clientset.Interface
	Images            pipeline.Images
	Clock             clock.PassiveClock

	// listers index properties about resources
	spireClient              spire.ControllerAPIClient
	taskRunLister            listers.TaskRunLister
	limitrangeLister         corev1Listers.LimitRangeLister
	podLister                corev1Listers.PodLister
	verificationPolicyLister alphalisters.VerificationPolicyLister
	entrypointCache          podconvert.EntrypointCache
	metrics                  *taskrunmetrics.Recorder
	pvcHandler               volumeclaim.PvcHandler
	resolutionRequester      resolution.Requester
	tracerProvider           trace.TracerProvider

	// Native-sidecar detection (ServerVersion + IsNativeSidecarSupport) when EnableKubernetesSidecar
	// is set is memoized via sync.OnceValues after lazy init guarded by nativeSidecarOnce (#9755).
	// Status.Sidecars cannot be used to skip stopSidecars: injected containers (e.g. Istio)
	// are not listed there but buildSidecarStopPatch stops them using the live Pod.
	nativeSidecarOnce        sync.Once
	nativeSidecarFromCluster func() (useTektonNop bool, err error)
	// podEventStates retains exhausted records for live TaskRuns so unrelated
	// reconciles cannot renew the three-List budget. Lifecycle observations,
	// including ObserveDeletion, remove records; elapsed time alone does not.
	podEventStateMu sync.Mutex
	podEventStates  map[types.NamespacedName]podEventState
}

const (
	ImagePullBackOff           = "ImagePullBackOff"
	InvalidImageName           = "InvalidImageName"           // Invalid image reference
	CreateContainerConfigError = "CreateContainerConfigError" // Missing ConfigMap/Secret, invalid env vars, etc.
	CreateContainerError       = "CreateContainerError"       // Other container creation failures
	ErrImagePull               = "ErrImagePull"               // Initial image pull failure

	// remoteResolutionRequeueAfter is how long to wait before re-reconciling a
	// TaskRun that is awaiting an in-progress ResolutionRequest. Periodic
	// requeue ensures progress even if the ResolutionRequest completion event
	// is missed or cannot be mapped back via owner references (see #10414).
	remoteResolutionRequeueAfter = time.Second
	podEventInitialRetryAfter    = 5 * time.Second
	podEventFinalRetryAfter      = 30 * time.Second
	podEventMaxLookupAttempts    = 3
)

type podEventState struct {
	taskRunUID types.UID
	podUID     types.UID
	attempts   int
	retryAt    time.Time
	// warningFromCurrentPod is provenance, not a security assertion. It is true
	// only when the persisted Event fallback was observed for taskRunUID and podUID.
	warningFromCurrentPod bool
}

func shouldLookupPodEvents(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodPending && podconvert.IsGenericPending(pod)
}

func podEventStateKey(tr *v1.TaskRun) types.NamespacedName {
	return types.NamespacedName{Namespace: tr.Namespace, Name: tr.Name}
}

// observePodEventState clears state for a replaced TaskRun or Pod. The new Pod
// receives an independent budget when it first needs an Event lookup.
func (c *Reconciler) observePodEventState(tr *v1.TaskRun, pod *corev1.Pod) {
	if pod.UID == "" {
		return
	}
	key := podEventStateKey(tr)
	c.podEventStateMu.Lock()
	defer c.podEventStateMu.Unlock()
	if state, ok := c.podEventStates[key]; ok &&
		(state.taskRunUID != tr.UID || state.podUID != pod.UID) {
		delete(c.podEventStates, key)
	}
}

func (c *Reconciler) beginPodEventLookup(tr *v1.TaskRun, pod *corev1.Pod) bool {
	if pod.UID == "" {
		return false
	}
	now := c.Clock.Now()
	key := podEventStateKey(tr)
	c.podEventStateMu.Lock()
	defer c.podEventStateMu.Unlock()
	state, ok := c.podEventStates[key]
	if ok {
		if state.taskRunUID != tr.UID || state.podUID != pod.UID || state.attempts >= podEventMaxLookupAttempts || state.retryAt.After(now) {
			return false
		}
		state.attempts++
		state.retryAt = time.Time{}
		c.podEventStates[key] = state
		return true
	}
	if c.podEventStates == nil {
		c.podEventStates = make(map[types.NamespacedName]podEventState)
	}
	c.podEventStates[key] = podEventState{taskRunUID: tr.UID, podUID: pod.UID, attempts: 1}
	return true
}

func (c *Reconciler) schedulePodEventRetry(tr *v1.TaskRun, pod *corev1.Pod) {
	if pod.UID == "" {
		return
	}
	now := c.Clock.Now()
	key := podEventStateKey(tr)
	c.podEventStateMu.Lock()
	defer c.podEventStateMu.Unlock()
	state, ok := c.podEventStates[key]
	if !ok || state.taskRunUID != tr.UID || state.podUID != pod.UID || state.attempts >= podEventMaxLookupAttempts || state.retryAt.After(now) {
		return
	}
	switch state.attempts {
	case 1:
		state.retryAt = now.Add(podEventInitialRetryAfter)
	case 2:
		state.retryAt = now.Add(podEventFinalRetryAfter)
	}
	c.podEventStates[key] = state
}

func (c *Reconciler) pendingPodEventRetryForTaskRun(tr *v1.TaskRun) (time.Duration, bool) {
	if tr.Status.PodName == "" {
		return 0, false
	}
	pod, err := c.podLister.Pods(tr.Namespace).Get(tr.Status.PodName)
	if k8serrors.IsNotFound(err) {
		c.clearPodEventStateForTaskRun(tr)
		return 0, false
	}
	if err != nil || pod.UID == "" {
		return 0, false
	}
	now := c.Clock.Now()
	key := podEventStateKey(tr)
	c.podEventStateMu.Lock()
	defer c.podEventStateMu.Unlock()
	state, ok := c.podEventStates[key]
	if !ok || state.taskRunUID != tr.UID || state.podUID != pod.UID || state.retryAt.IsZero() || !state.retryAt.After(now) {
		return 0, false
	}
	return state.retryAt.Sub(now), true
}

func (c *Reconciler) clearPodEventStateForTaskRun(tr *v1.TaskRun) {
	key := podEventStateKey(tr)
	c.podEventStateMu.Lock()
	defer c.podEventStateMu.Unlock()
	if state, ok := c.podEventStates[key]; ok && state.taskRunUID == tr.UID {
		delete(c.podEventStates, key)
	}
}

func (c *Reconciler) hasCurrentPodWarning(tr *v1.TaskRun, pod *corev1.Pod) bool {
	if pod.UID == "" {
		return false
	}
	key := podEventStateKey(tr)
	c.podEventStateMu.Lock()
	defer c.podEventStateMu.Unlock()
	state, ok := c.podEventStates[key]
	return ok && state.taskRunUID == tr.UID && state.podUID == pod.UID && state.warningFromCurrentPod
}

func (c *Reconciler) markCurrentPodWarning(tr *v1.TaskRun, pod *corev1.Pod) {
	if pod.UID == "" {
		return
	}
	key := podEventStateKey(tr)
	c.podEventStateMu.Lock()
	defer c.podEventStateMu.Unlock()
	state, ok := c.podEventStates[key]
	if ok && state.taskRunUID == tr.UID && state.podUID == pod.UID {
		state.warningFromCurrentPod = true
		state.retryAt = time.Time{}
		c.podEventStates[key] = state
	}
}

func (c *Reconciler) discardCurrentPodWarning(tr *v1.TaskRun, pod *corev1.Pod) {
	if pod.UID == "" {
		return
	}
	key := podEventStateKey(tr)
	c.podEventStateMu.Lock()
	defer c.podEventStateMu.Unlock()
	state, ok := c.podEventStates[key]
	if ok && state.taskRunUID == tr.UID && state.podUID == pod.UID {
		state.warningFromCurrentPod = false
		c.podEventStates[key] = state
	}
}

func (c *Reconciler) hasCurrentPodWarningForTaskRun(tr *v1.TaskRun) bool {
	if tr.Status.PodName == "" {
		return false
	}
	pod, err := c.podLister.Pods(tr.Namespace).Get(tr.Status.PodName)
	if k8serrors.IsNotFound(err) {
		c.clearPodEventStateForTaskRun(tr)
		return false
	}
	if err != nil {
		return false
	}
	return c.hasCurrentPodWarning(tr, pod)
}

func (c *Reconciler) ObserveDeletion(_ context.Context, key types.NamespacedName) error {
	c.podEventStateMu.Lock()
	defer c.podEventStateMu.Unlock()
	delete(c.podEventStates, key)
	return nil
}

var (
	// Check that our Reconciler implements taskrunreconciler.Interface
	_ taskrunreconciler.Interface       = (*Reconciler)(nil)
	_ pkgreconciler.OnDeletionInterface = (*Reconciler)(nil)
	// Pod failure reasons that trigger failure of the TaskRun
	// Note: ErrImagePull is intentionally not included as it's a transient state
	// that Kubernetes will automatically retry before transitioning to ImagePullBackOff
	podFailureReasons = map[string]struct{}{
		ImagePullBackOff:           {},
		InvalidImageName:           {},
		CreateContainerConfigError: {},
		CreateContainerError:       {},
	}
)

// ReconcileKind compares the actual state with the desired, and attempts to
// converge the two. It then updates the Status block of the Task Run
// resource with the current status of the resource.
func (c *Reconciler) ReconcileKind(ctx context.Context, tr *v1.TaskRun) (reconcileErr pkgreconciler.Event) {
	logger := logging.FromContext(ctx)

	// initTracing can persist span context into the status, a real write. Hold
	// the prior value so that write is not lost when the baseline is taken
	// after. Holding the map rather than copying it is safe because initTracing
	// assigns a whole new map, and never writes through the one already there.
	oldSpanContext := tr.Status.SpanContext

	ctx, rootSpan := initTracing(ctx, c.tracerProvider, tr)
	defer rootSpan.End()
	ctx, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "TaskRun:ReconcileKind")
	defer span.End()

	// Everything the attribute needs is set up here rather than above, so a
	// reconcile whose span does not record pays for none of it. Recording is
	// the only thing checked: a span can record without being exported.
	if span.IsRecording() {
		var metadataUpdateAttempted *atomic.Bool
		ctx, metadataUpdateAttempted = tknreconciler.TrackMetadataUpdate(ctx)
		oldStatus := tr.Status.DeepCopy()
		// Cloned, so the baseline does not depend on initTracing never writing
		// into a map it was handed.
		oldStatus.SpanContext = maps.Clone(oldSpanContext)
		defer func() {
			tknreconciler.RecordWriteIntent(span, oldStatus, &tr.Status, metadataUpdateAttempted.Load())
		}()
	}

	span.SetAttributes(attribute.String("taskrun", tr.Name), attribute.String("namespace", tr.Namespace))
	if spanCtx := span.SpanContext(); spanCtx.IsValid() {
		logger = logger.With(zap.String("traceID", spanCtx.TraceID().String()), zap.String("spanID", spanCtx.SpanID().String()))
		ctx = logging.WithLogger(ctx, logger)
	}

	// Set the release annotation early so it's available throughout reconciliation.
	// Only set for TaskRuns that haven't completed yet, to avoid overwriting
	// the annotation with the current controller version on resyncs of done runs.
	if !tr.IsDone() {
		if tr.Annotations == nil {
			tr.Annotations = make(map[string]string, 1)
		}
		tr.Annotations[podconvert.ReleaseAnnotation] = changeset.Get()
	}

	// Sync metadata (labels/annotations) at the end of every reconciliation.
	// This is deferred to ensure it runs on every exit path.
	// Knative's generated reconciler only calls UpdateStatus(), never writes .metadata,
	// so we must persist label/annotation changes ourselves.
	defer func() {
		if err := c.syncMetadata(ctx, tr); err != nil {
			logger.Warn("Failed to sync TaskRun metadata", zap.Error(err))
			events.EmitError(controller.GetEventRecorder(ctx), err, tr)
			reconcileErr = errors.Join(reconcileErr, err)
		}
	}()
	// Read the initial condition
	before := tr.Status.GetCondition(apis.ConditionSucceeded)

	// Record the duration and count after the reconcile cycle.
	defer c.durationAndCountMetrics(ctx, tr, before)

	// If the TaskRun is just starting, this will also set the starttime,
	// from which the timeout will immediately begin counting down.
	if !tr.HasStarted() && !tr.IsPending() {
		tr.Status.InitializeConditions()
		// In case node time was not synchronized, when controller has been scheduled to other nodes.
		if tr.Status.StartTime.Sub(tr.CreationTimestamp.Time) < 0 {
			logger.Warnf("TaskRun %s createTimestamp %s is after the taskRun started %s", tr.GetNamespacedName().String(), tr.CreationTimestamp, tr.Status.StartTime)
			tr.Status.StartTime = &tr.CreationTimestamp
		}
		// Emit k8s events. During the first reconcile the status of the TaskRun may change twice
		// from not Started to Started and then to Running, so we need to sent the event here
		// and at the end of 'Reconcile' again.
		// We also want to send the "Started" event as soon as possible for anyone who may be waiting
		// on the event to perform user facing initialisations, such has reset a CI check status
		afterCondition := tr.Status.GetCondition(apis.ConditionSucceeded)
		events.Emit(ctx, nil, afterCondition, tr)
	}

	// If the TaskRun is complete, run some post run fixtures when applicable
	if tr.IsDone() {
		c.clearPodEventStateForTaskRun(tr)
		logger.Infof("taskrun done : %s \n", tr.Name)

		// stopSidecars must run whenever we use Tekton-managed sidecars: TaskRun status only
		// lists containers with the sidecar- prefix; injected sidecars are visible only on
		// the Pod (see buildSidecarStopPatch). Cache ServerVersion + native-sidecar detection
		// so we do not call Discovery on every resync (#9755).
		useTektonSidecar, err := c.useTektonSidecarMode(ctx, logger)
		if err != nil {
			return err
		}
		if useTektonSidecar {
			if err := c.stopSidecars(ctx, tr); err != nil {
				return err
			}
		}

		return c.emitReconcileEvents(ctx, tr, before, nil)
	}

	// If the TaskRun is cancelled, kill resources and update status
	if tr.IsCancelled() {
		span.SetAttributes(attribute.String("reason", "Cancelled"))
		message := fmt.Sprintf("TaskRun %q was cancelled. %s", tr.Name, tr.Spec.StatusMessage)
		message = appendPreviousConditionContext(before, message)
		err := c.failTaskRun(ctx, tr, v1.TaskRunReasonCancelled, message)
		return c.emitReconcileEvents(ctx, tr, before, err)
	}

	// When TaskRun is pending, do not create a Pod. Set condition and return.
	if tr.IsPending() {
		tr.Status.MarkResourceOngoing(v1.TaskRunReasonPending, fmt.Sprintf("TaskRun %q is pending", tr.Name))
		return c.emitReconcileEvents(ctx, tr, before, nil)
	}

	// Check if the TaskRun has timed out; if it is, this will set its status
	// accordingly.
	if tr.HasTimedOut(ctx, c.Clock) {
		span.SetAttributes(attribute.String("reason", "TimedOut"))
		// Before failing the TaskRun, ensure step statuses are populated from the pod
		// This prevents a race condition where the timeout occurs before pod status is fetched
		if err := c.updateStepStatusesFromPod(ctx, tr); err != nil {
			logger.Warnf("Failed to update step statuses from pod before timeout: %v", err)
		}
		message := fmt.Sprintf("TaskRun %q failed to finish within %q", tr.Name, tr.GetTimeout(ctx))
		message = appendPreviousConditionContext(before, message)
		if c.hasCurrentPodWarningForTaskRun(tr) {
			message = appendLastObservedPodWarning(before, message)
		}
		err := c.failTaskRun(ctx, tr, v1.TaskRunReasonTimedOut, message)
		return c.emitReconcileEvents(ctx, tr, before, err)
	}

	// Check for Pod Failures
	// Note: appendPreviousConditionContext is intentionally NOT used here because
	// checkPodFailed already provides a specific, actionable error message derived
	// from the current pod state (e.g., ImagePullBackOff, CreateContainerConfigError).
	if failed, reason, message := c.checkPodFailed(ctx, tr); failed {
		err := c.failTaskRun(ctx, tr, reason, message)
		return c.emitReconcileEvents(ctx, tr, before, err)
	}

	// prepare fetches all required resources, validates them together with the
	// taskrun, runs API conversions. In case of error we update, emit events and return.
	_, rtr, err := c.prepare(ctx, tr)
	if err != nil {
		logger.Errorf("TaskRun prepare error: %v", err.Error())
		// We only return an error if update failed, otherwise we don't want to
		// reconcile an invalid TaskRun anymore
		span.SetStatus(codes.Error, "taskrun prepare error")
		span.RecordError(err)
		return c.emitReconcileEvents(ctx, tr, nil, err)
	}

	// Store the condition before reconcile
	before = tr.Status.GetCondition(apis.ConditionSucceeded)

	// Reconcile this copy of the task run and then write back any status
	// updates regardless of whether the reconciliation errored out.
	if err = c.reconcile(ctx, tr, rtr); err != nil {
		logger.Errorf("Reconcile: %v", err.Error())
		if errors.Is(err, podconvert.ErrSizeExceeded) {
			message := fmt.Sprintf("%s TaskRun \"%q\" failed: %s", pipelineErrors.UserErrorLabel, tr.Name, err.Error())
			err := c.failTaskRun(ctx, tr, v1.TaskRunReasonResultLargerThanAllowedLimit, message)
			return c.emitReconcileEvents(ctx, tr, before, err)
		}
	}

	// Emit events (only when ConditionSucceeded was changed)
	if err = c.emitReconcileEvents(ctx, tr, before, err); err != nil {
		return err
	}

	if tr.Status.StartTime != nil {
		retryAfter, hasRetry := c.pendingPodEventRetryForTaskRun(tr)
		// Compute the time since the task started.
		elapsed := c.Clock.Since(tr.Status.StartTime.Time)
		// Snooze this resource until the timeout has elapsed.
		timeout := tr.GetTimeout(ctx)
		// If timeout is NoTimeoutDuration (0), it means no timeout is configured.
		// This can happen in two ways:
		// 1. User explicitly set tr.Spec.Timeout.Duration to 0 (wants no timeout)
		// 2. User didn't set tr.Spec.Timeout (nil) AND default-timeout-minutes config is "0"
		// In both cases, we should not requeue based on timeout. The reconciler will
		// still be triggered appropriately by pod watch events when the TaskRun changes.
		if requeueAfter, ok := earliestPodEventOrTimeoutRequeue(retryAfter, hasRetry, timeout, elapsed); ok {
			return controller.NewRequeueAfter(requeueAfter)
		}
		return nil
	}
	return nil
}

func earliestPodEventOrTimeoutRequeue(retryAfter time.Duration, hasRetry bool, timeout, elapsed time.Duration) (time.Duration, bool) {
	if timeout == config.NoTimeoutDuration {
		return retryAfter, hasRetry
	}
	waitTime := timeout - elapsed
	if hasRetry && retryAfter < waitTime {
		return retryAfter, true
	}
	return waitTime, true
}

func (c *Reconciler) checkPodFailed(ctx context.Context, tr *v1.TaskRun) (bool, v1.TaskRunReason, string) {
	for _, step := range tr.Status.Steps {
		if step.Waiting == nil {
			continue
		}

		if _, found := podFailureReasons[step.Waiting.Reason]; !found {
			continue
		}

		failed, reason, message := c.checkContainerFailure(
			ctx,
			tr,
			step.Waiting,
			step.Name,
			step.ImageID,
			"step",
		)
		if failed {
			return true, reason, message
		}
	}

	for _, sidecar := range tr.Status.Sidecars {
		if sidecar.Waiting == nil {
			continue
		}

		if _, found := podFailureReasons[sidecar.Waiting.Reason]; !found {
			continue
		}

		failed, reason, message := c.checkContainerFailure(
			ctx,
			tr,
			sidecar.Waiting,
			sidecar.Name,
			sidecar.ImageID,
			"sidecar",
		)
		if failed {
			return true, reason, message
		}
	}

	return false, "", ""
}

func (c *Reconciler) checkContainerFailure(
	ctx context.Context,
	tr *v1.TaskRun,
	waiting *corev1.ContainerStateWaiting,
	name,
	imageID,
	containerType string,
) (bool, v1.TaskRunReason, string) {
	if waiting.Reason == ImagePullBackOff {
		imagePullBackOffTimeOut := config.FromContextOrDefaults(ctx).Defaults.DefaultImagePullBackOffTimeout
		// only attempt to recover from the imagePullBackOff if specified
		if imagePullBackOffTimeOut.Seconds() != 0 {
			p, err := c.KubeClientSet.CoreV1().Pods(tr.Namespace).Get(ctx, tr.Status.PodName, metav1.GetOptions{})
			if err != nil {
				message := fmt.Sprintf(`the %s %q in TaskRun %q failed to pull the image %q. Failed to get pod with error: "%s."`, containerType, name, tr.Name, imageID, err)
				return true, v1.TaskRunReasonImagePullFailed, message
			}
			imagePullBackOffTimeoutPodConditions := []string{string(corev1.PodInitialized), "PodReadyToStartContainers"}
			for _, condition := range p.Status.Conditions {
				// check the pod condition to get the time when the pod was ready to start containers / initialized.
				// keep trying until the pod schedule time has exceeded the specified imagePullBackOff timeout duration
				if slices.Contains(imagePullBackOffTimeoutPodConditions, string(condition.Type)) {
					if c.Clock.Since(condition.LastTransitionTime.Time) < imagePullBackOffTimeOut {
						return false, "", ""
					}
				}
			}
		}
		// ImagePullBackOff timeout exceeded or not configured
		message := fmt.Sprintf(`the %s %q in TaskRun %q failed to pull the image %q. The pod errored with the message: "%s."`, containerType, name, tr.Name, imageID, waiting.Message)
		return true, v1.TaskRunReasonImagePullFailed, message
	}

	// For CreateContainerError/CreateContainerConfigError with "context deadline exceeded",
	// give the container runtime a grace period to recover (e.g. CRI-O under heavy load).
	if (waiting.Reason == CreateContainerConfigError || waiting.Reason == CreateContainerError) &&
		strings.Contains(waiting.Message, "context deadline exceeded") {
		createContainerErrorTimeout := config.FromContextOrDefaults(ctx).Defaults.DefaultCreateContainerErrorTimeout
		if createContainerErrorTimeout != 0 {
			p, err := c.podLister.Pods(tr.Namespace).Get(tr.Status.PodName)
			if err != nil {
				message := fmt.Sprintf(`the %s %q in TaskRun %q failed to start. Failed to get pod with error: "%s."`, containerType, name, tr.Name, err)
				return true, v1.TaskRunReasonPodCreationFailed, message
			}
			podConditions := []string{string(corev1.PodInitialized), "PodReadyToStartContainers"}
			for _, condition := range p.Status.Conditions {
				if slices.Contains(podConditions, string(condition.Type)) {
					if c.Clock.Since(condition.LastTransitionTime.Time) < createContainerErrorTimeout {
						return false, "", ""
					}
				}
			}
		}
	}

	// Handle CreateContainerConfigError (missing ConfigMap/Secret, invalid env vars, etc.)
	if waiting.Reason == CreateContainerConfigError {
		message := fmt.Sprintf(`the %s %q in TaskRun %q failed to start. The pod errored with the message: "%s."`, containerType, name, tr.Name, waiting.Message)
		return true, v1.TaskRunReasonCreateContainerConfigError, message
	}

	// Handle InvalidImageName (unrecoverable error)
	if waiting.Reason == InvalidImageName {
		message := fmt.Sprintf(`the %s %q in TaskRun %q failed to pull the image %q. The pod errored with the message: "%s."`, containerType, name, tr.Name, imageID, waiting.Message)
		return true, v1.TaskRunReasonImagePullFailed, message
	}

	// Handle CreateContainerError and other generic failures
	message := fmt.Sprintf(`the %s %q in TaskRun %q failed to start. The pod errored with the message: "%s."`, containerType, name, tr.Name, waiting.Message)
	return true, v1.TaskRunReasonPodCreationFailed, message
}

func (c *Reconciler) durationAndCountMetrics(ctx context.Context, tr *v1.TaskRun, beforeCondition *apis.Condition) {
	ctx, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "durationAndCountMetrics")
	defer span.End()
	logger := logging.FromContext(ctx)
	if tr.IsDone() {
		if err := c.metrics.DurationAndCount(ctx, tr, beforeCondition); err != nil {
			logger.Warnf("Failed to log the duration and count of taskruns : %v", err)
		}
	}
}

// useTektonSidecarMode returns whether the done path should run stopSidecars (Tekton nop
// image) vs skipping it for native Kubernetes sidecars. When EnableKubernetesSidecar is enabled,
// ServerVersion is queried at most once per reconciler; later reconciles reuse the memoized result.
func (c *Reconciler) useTektonSidecarMode(ctx context.Context, logger *zap.SugaredLogger) (bool, error) {
	if !config.FromContextOrDefaults(ctx).FeatureFlags.EnableKubernetesSidecar {
		return true, nil
	}
	c.nativeSidecarOnce.Do(func() {
		c.nativeSidecarFromCluster = newNativeSidecarFromCluster(c.KubeClientSet, logger)
	})
	return c.nativeSidecarFromCluster()
}

// newNativeSidecarFromCluster returns a function that queries ServerVersion at most once and
// returns whether to use Tekton nop sidecar teardown (true) vs native Kubernetes sidecars (false).
func newNativeSidecarFromCluster(client kubernetes.Interface, log *zap.SugaredLogger) func() (bool, error) {
	return sync.OnceValues(func() (bool, error) {
		sv, err := client.Discovery().ServerVersion()
		if err != nil {
			return false, err
		}
		if podconvert.IsNativeSidecarSupport(sv) {
			log.Info("Using Kubernetes Native Sidecars")
			return false, nil
		}
		return true, nil
	})
}

func (c *Reconciler) stopSidecars(ctx context.Context, tr *v1.TaskRun) error {
	ctx, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "stopSidecars")
	defer span.End()
	logger := logging.FromContext(ctx)
	// do not continue without knowing the associated pod
	if tr.Status.PodName == "" {
		return nil
	}

	// do not continue if the TaskRun was canceled or timed out as this caused the pod to be deleted in failTaskRun
	condition := tr.Status.GetCondition(apis.ConditionSucceeded)
	if condition != nil {
		reason := v1.TaskRunReason(condition.Reason)
		if reason == v1.TaskRunReasonCancelled || reason == v1.TaskRunReasonTimedOut {
			return nil
		}
	}

	pod, err := podconvert.StopSidecars(ctx, c.Images.NopImage, c.KubeClientSet, tr.Namespace, tr.Status.PodName)
	if err == nil {
		// Check if any SidecarStatuses are still shown as Running after stopping
		// Sidecars. If any Running, update SidecarStatuses based on Pod ContainerStatuses.
		if podconvert.IsSidecarStatusRunning(tr) {
			err = updateStoppedSidecarStatus(pod, tr)
		}
	}
	if k8serrors.IsNotFound(err) {
		// At this stage the TaskRun has been completed if the pod is not found, it won't come back,
		// it has probably evicted. We can return the error, but we consider it a permanent one.
		return controller.NewPermanentError(err)
	} else if err != nil {
		// It is admissible for Pods to fail with concurrentModification errors
		// when stopping sideCars. Instead of failing the TaskRun, we shall just
		// let the reconciler requeue.
		if isConcurrentModificationError(err) {
			return controller.NewRequeueAfter(time.Second)
		}
		logger.Errorf("Error stopping sidecars for TaskRun %q: %v", tr.Name, err)
		tr.Status.MarkResourceFailed(v1.TaskRunReasonStopSidecarFailed, err)
	}
	return nil
}

func (c *Reconciler) emitReconcileEvents(ctx context.Context, tr *v1.TaskRun, beforeCondition *apis.Condition, previousError error) error {
	ctx, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "emitReconcileEvents")
	defer span.End()
	logger := logging.FromContext(ctx)

	afterCondition := tr.Status.GetCondition(apis.ConditionSucceeded)
	var rescheduleErr error
	if beforeCondition != nil && beforeCondition.IsUnknown() && afterCondition.IsFalse() && !tr.IsCancelled() && isReschedulableFailure(afterCondition.Reason) {
		cfg := config.FromContextOrDefaults(ctx)
		if cfg.FeatureFlags.EnablePodRescheduling {
			if rescheduled, err := c.rescheduleTaskRunPod(ctx, tr); err != nil {
				logger.Errorf("Failed to reschedule pod for TaskRun %q: %v", tr.Name, err)
				// Leave the run active so the controller can retry the pod operation.
				tr.Status.CompletionTime = nil
				tr.Status.MarkResourceOngoing(v1.TaskRunReason(beforeCondition.Reason), beforeCondition.Message)
				afterCondition = tr.Status.GetCondition(apis.ConditionSucceeded)
				rescheduleErr = err
			} else if rescheduled {
				afterCondition = tr.Status.GetCondition(apis.ConditionSucceeded)
			}
		}
	}
	if rescheduleErr == nil && afterCondition.IsFalse() && !tr.IsCancelled() && tr.IsRetriable() {
		retryTaskRun(tr, afterCondition.Message)
		afterCondition = tr.Status.GetCondition(apis.ConditionSucceeded)
	}
	events.Emit(ctx, beforeCondition, afterCondition, tr)

	joinedErr := errors.Join(previousError, rescheduleErr)
	if controller.IsPermanentError(previousError) {
		return controller.NewPermanentError(joinedErr)
	}
	return joinedErr
}

// `prepare` fetches resources the taskrun depends on, runs validation and conversion
// It may report errors back to Reconcile, it updates the taskrun status in case of
// error but it does not sync updates back to etcd. It does not emit events.
// All errors returned by `prepare` are always handled by `Reconcile`, so they don't cause
// the key to be re-queued directly.
// `prepare` returns spec and resources. The resolved TaskSpec is stored in the
// TaskRun.Status so we don't need to re-fetch and re-validate it at every reconcile.
func (c *Reconciler) prepare(ctx context.Context, tr *v1.TaskRun) (*v1.TaskSpec, *resources.ResolvedTask, error) {
	ctx, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "prepare")
	defer span.End()
	logger := logging.FromContext(ctx)
	tr.SetDefaults(ctx)

	// list VerificationPolicies for trusted resources
	vp, err := c.verificationPolicyLister.VerificationPolicies(tr.Namespace).List(labels.Everything())
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list VerificationPolicies from namespace %s with error %w", tr.Namespace, err)
	}
	getTaskfunc := resources.GetTaskFuncFromTaskRun(ctx, c.KubeClientSet, c.PipelineClientSet, c.resolutionRequester, tr, vp)

	taskMeta, taskSpec, err := resources.GetTaskData(ctx, tr, getTaskfunc)
	switch {
	case errors.Is(err, remote.ErrRequestInProgress):
		message := fmt.Sprintf("TaskRun %s/%s awaiting remote resource", tr.Namespace, tr.Name)
		tr.Status.MarkResourceOngoing(v1.TaskRunReasonResolvingTaskRef, message)
		return nil, nil, controller.NewRequeueAfter(remoteResolutionRequeueAfter)
	case errors.Is(err, apiserver.ErrReferencedObjectValidationFailed), errors.Is(err, apiserver.ErrCouldntValidateObjectPermanent):
		tr.Status.MarkResourceFailed(v1.TaskRunReasonTaskFailedValidation, err)
		return nil, nil, controller.NewPermanentError(err)
	case errors.Is(err, apiserver.ErrCouldntValidateObjectRetryable):
		return nil, nil, err
	case err != nil:
		logger.Errorf("Failed to determine Task spec to use for taskrun %s: %v", tr.Name, err)
		if resolutioncommon.IsErrTransient(err) {
			return nil, nil, err
		}
		tr.Status.MarkResourceFailed(v1.TaskRunReasonFailedResolution, err)
		return nil, nil, controller.NewPermanentError(err)
	default:
		// Store the fetched TaskSpec on the TaskRun for auditing
		if err := storeTaskSpecAndMergeMeta(ctx, tr, taskSpec, taskMeta); err != nil {
			logger.Errorf("Failed to store TaskSpec on TaskRun.Status for taskrun %s: %v", tr.Name, err)
		}

		// Persist the resolved Task's namespace in Status only when it comes from
		// the in-cluster resolver. Namespaces on Tasks returned by external
		// resolvers are untrusted metadata and must not authorize cross-namespace
		// local StepAction reads.
		tr.Status.ResolvedTaskNamespace = ""
		if taskNamespace := resources.ResolvedTaskNamespaceForStepActions(tr, taskMeta.Namespace); taskNamespace != tr.Namespace {
			tr.Status.ResolvedTaskNamespace = taskNamespace
		}
	}

	// Determine the trusted Task namespace for StepAction resolution. Cached
	// status is only honored for the in-cluster resolver; all other TaskRefs fall
	// back to the TaskRun namespace.
	taskNamespace := resources.ResolvedTaskNamespaceForStepActions(tr, tr.Status.ResolvedTaskNamespace)
	steps, err := resources.GetStepActionsData(ctx, *taskSpec, tr, c.PipelineClientSet, c.KubeClientSet, c.resolutionRequester, taskNamespace)
	switch {
	case errors.Is(err, remote.ErrRequestInProgress):
		message := fmt.Sprintf("TaskRun %s/%s awaiting remote StepAction", tr.Namespace, tr.Name)
		tr.Status.MarkResourceOngoing(v1.TaskRunReasonResolvingStepActionRef, message)
		return nil, nil, controller.NewRequeueAfter(remoteResolutionRequeueAfter)
	case errors.Is(err, apiserver.ErrReferencedObjectValidationFailed), errors.Is(err, apiserver.ErrCouldntValidateObjectPermanent):
		tr.Status.MarkResourceFailed(v1.TaskRunReasonTaskFailedValidation, err)
		return nil, nil, controller.NewPermanentError(err)
	case errors.Is(err, apiserver.ErrCouldntValidateObjectRetryable):
		return nil, nil, err
	case err != nil:
		logger.Errorf("Failed to determine StepAction to use for TaskRun %s: %v", tr.Name, err)
		if resolutioncommon.IsErrTransient(err) {
			return nil, nil, err
		}
		tr.Status.MarkResourceFailed(v1.TaskRunReasonFailedResolution, err)
		return nil, nil, controller.NewPermanentError(err)
	default:
		// Store the fetched StepActions to TaskSpec, and update the stored TaskSpec again
		taskSpec.Steps = steps
		if err := storeTaskSpecAndMergeMeta(ctx, tr, taskSpec, taskMeta); err != nil {
			logger.Errorf("Failed to store TaskSpec on TaskRun.Status for taskrun %s: %v", tr.Name, err)
		}
	}

	if taskMeta.VerificationResult != nil {
		switch taskMeta.VerificationResult.VerificationResultType {
		case trustedresources.VerificationError:
			logger.Errorf("TaskRun %s/%s referred task failed signature verification", tr.Namespace, tr.Name)
			tr.Status.MarkResourceFailed(v1.TaskRunReasonResourceVerificationFailed, taskMeta.VerificationResult.Err)
			tr.Status.SetCondition(&apis.Condition{
				Type:    trustedresources.ConditionTrustedResourcesVerified,
				Status:  corev1.ConditionFalse,
				Message: taskMeta.VerificationResult.Err.Error(),
			})
			return nil, nil, controller.NewPermanentError(taskMeta.VerificationResult.Err)
		case trustedresources.VerificationSkip:
			// do nothing
		case trustedresources.VerificationWarn:
			tr.Status.SetCondition(&apis.Condition{
				Type:    trustedresources.ConditionTrustedResourcesVerified,
				Status:  corev1.ConditionFalse,
				Message: taskMeta.VerificationResult.Err.Error(),
			})
		case trustedresources.VerificationPass:
			tr.Status.SetCondition(&apis.Condition{
				Type:   trustedresources.ConditionTrustedResourcesVerified,
				Status: corev1.ConditionTrue,
			})
		}
	}

	rtr := &resources.ResolvedTask{
		TaskName: taskMeta.Name,
		TaskSpec: taskSpec,
		Kind:     resources.GetTaskKind(tr),
	}

	if err := func() error {
		_, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "validateTaskSpecRequestResources")
		defer span.End()
		return validateTaskSpecRequestResources(taskSpec)
	}(); err != nil {
		logger.Errorf("TaskRun %s taskSpec request resources are invalid: %v", tr.Name, err)
		tr.Status.MarkResourceFailed(v1.TaskRunReasonFailedValidation, err)
		return nil, nil, controller.NewPermanentError(err)
	}

	if err := func() error {
		spanCtx, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "ValidateResolvedTask")
		defer span.End()
		return ValidateResolvedTask(spanCtx, tr.Spec.Params, &v1.Matrix{}, rtr)
	}(); err != nil {
		logger.Errorf("TaskRun %q resources are invalid: %v", tr.Name, err)
		tr.Status.MarkResourceFailed(v1.TaskRunReasonFailedValidation, err)
		return nil, nil, controller.NewPermanentError(err)
	}

	if config.FromContextOrDefaults(ctx).FeatureFlags.EnableParamEnum {
		if err := func() error {
			spanCtx, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "ValidateEnumParam")
			defer span.End()
			return ValidateEnumParam(spanCtx, tr.Spec.Params, rtr.TaskSpec.Params)
		}(); err != nil {
			logger.Errorf("TaskRun %q Param Enum validation failed: %v", tr.Name, err)
			tr.Status.MarkResourceFailed(v1.TaskRunReasonInvalidParamValue, err)
			return nil, nil, controller.NewPermanentError(err)
		}
	}

	if err := func() error {
		_, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "ValidateParamArrayIndex")
		defer span.End()
		return resources.ValidateParamArrayIndex(rtr.TaskSpec, tr.Spec.Params)
	}(); err != nil {
		logger.Errorf("TaskRun %q Param references are invalid: %v", tr.Name, err)
		tr.Status.MarkResourceFailed(v1.TaskRunReasonFailedValidation, err)
		return nil, nil, controller.NewPermanentError(err)
	}

	if err := c.updateTaskRunWithDefaultWorkspaces(ctx, tr, taskSpec); err != nil {
		logger.Errorf("Failed to update taskrun %s with default workspace: %v", tr.Name, err)
		tr.Status.MarkResourceFailed(v1.TaskRunReasonFailedResolution, err)
		return nil, nil, controller.NewPermanentError(err)
	}

	var workspaceDeclarations []v1.WorkspaceDeclaration
	// Propagating workspaces allows users to skip declarations
	// In order to validate the workspace bindings we create declarations based on
	// the workspaces provided in the task run spec. We only allow this feature for embedded taskSpec.
	if tr.Spec.TaskSpec != nil {
		for _, ws := range tr.Spec.Workspaces {
			wspaceDeclaration := v1.WorkspaceDeclaration{Name: ws.Name}
			workspaceDeclarations = append(workspaceDeclarations, wspaceDeclaration)
		}
		workspaceDeclarations = append(workspaceDeclarations, taskSpec.Workspaces...)
	} else {
		workspaceDeclarations = taskSpec.Workspaces
	}
	if err := func() error {
		spanCtx, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "ValidateBindings")
		defer span.End()
		return workspace.ValidateBindings(spanCtx, workspaceDeclarations, tr.Spec.Workspaces)
	}(); err != nil {
		logger.Errorf("TaskRun %q workspaces are invalid: %v", tr.Name, err)
		tr.Status.MarkResourceFailed(v1.TaskRunReasonFailedValidation, err)
		return nil, nil, controller.NewPermanentError(err)
	}

	aaBehavior, err := affinityassistant.GetAffinityAssistantBehavior(ctx)
	if err != nil {
		return nil, nil, controller.NewPermanentError(err)
	}
	if aaBehavior == affinityassistant.AffinityAssistantPerWorkspace {
		if err := workspace.ValidateOnlyOnePVCIsUsed(tr.Spec.Workspaces); err != nil {
			logger.Errorf("TaskRun %q workspaces incompatible with Affinity Assistant: %v", tr.Name, err)
			tr.Status.MarkResourceFailed(v1.TaskRunReasonFailedValidation, err)
			return nil, nil, controller.NewPermanentError(err)
		}
	}

	if err := func() error {
		_, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "validateOverrides")
		defer span.End()
		return validateOverrides(taskSpec, &tr.Spec)
	}(); err != nil {
		logger.Errorf("TaskRun %q step or sidecar overrides are invalid: %v", tr.Name, err)
		tr.Status.MarkResourceFailed(v1.TaskRunReasonFailedValidation, err)
		return nil, nil, controller.NewPermanentError(err)
	}

	return taskSpec, rtr, nil
}

// `reconcile` creates the Pod associated to the TaskRun, and it pulls back status
// updates from the Pod to the TaskRun.
// It reports errors back to Reconcile, it updates the taskrun status in case of
// error but it does not sync updates back to etcd. It does not emit events.
// `reconcile` consumes spec and resources returned by `prepare`
func (c *Reconciler) reconcile(ctx context.Context, tr *v1.TaskRun, rtr *resources.ResolvedTask) error {
	ctx, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "reconcile")
	defer span.End()

	logger := logging.FromContext(ctx)
	recorder := controller.GetEventRecorder(ctx)
	var err error

	// Get the TaskRun's Pod if it should have one. Otherwise, create the Pod.
	var pod *corev1.Pod

	if tr.Status.PodName != "" {
		pod, err = c.podLister.Pods(tr.Namespace).Get(tr.Status.PodName)
		if k8serrors.IsNotFound(err) {
			// Keep going, this will result in the Pod being created below.
		} else if err != nil {
			// This is considered a transient error, so we return error, do not update
			// the task run condition, and return an error which will cause this key to
			// be requeued for reconcile.
			logger.Errorf("Error getting pod %q: %v", tr.Status.PodName, err)
			return err
		}
	} else {
		// List pods that have a label with this TaskRun name.  Do not include other labels from the
		// TaskRun in this selector.  The user could change them during the lifetime of the TaskRun so the
		// current labels may not be set on a previously created Pod.
		labelSelector := labels.Set{pipeline.TaskRunLabelKey: tr.Name}
		pos, err := c.podLister.Pods(tr.Namespace).List(labelSelector.AsSelector())
		if err != nil {
			logger.Errorf("Error listing pods: %v", err)
			return err
		}
		for index := range pos {
			po := pos[index]
			if metav1.IsControlledBy(po, tr) && !podconvert.DidTaskRunFail(po) && !podconvert.IsPodArchived(po, &tr.Status) {
				pod = po
			}
		}
	}

	// Please note that this block is required to run before `applyParamsContextsResultsAndWorkspaces` is called the first time,
	// and that `applyParamsContextsResultsAndWorkspaces` _must_ be called on every reconcile.
	if pod == nil && tr.HasVolumeClaimTemplate() {
		for _, ws := range tr.Spec.Workspaces {
			if err := c.pvcHandler.CreatePVCFromVolumeClaimTemplate(ctx, ws, *kmeta.NewControllerRef(tr), tr.Namespace); err != nil {
				logger.Errorf("Failed to create PVC for TaskRun %s: %v", tr.Name, err)
				tr.Status.MarkResourceFailed(volumeclaim.ReasonCouldntCreateWorkspacePVC,
					fmt.Errorf("failed to create PVC for TaskRun %s workspaces correctly: %w",
						fmt.Sprintf("%s/%s", tr.Namespace, tr.Name), err))
				return controller.NewPermanentError(err)
			}
		}

		taskRunWorkspaces := applyVolumeClaimTemplates(tr.Spec.Workspaces, *kmeta.NewControllerRef(tr))
		// This is used by createPod below. Changes to the Spec are not updated.
		tr.Spec.Workspaces = taskRunWorkspaces
	}

	resources.ApplyParametersToWorkspaceBindings(rtr.TaskSpec, tr)
	// Get the randomized volume names assigned to workspace bindings
	workspaceVolumes := workspace.CreateVolumes(tr.Spec.Workspaces)

	ts, err := applyParamsContextsResultsAndWorkspaces(ctx, c.tracerProvider.Tracer(TracerName), tr, rtr, workspaceVolumes)
	if err != nil {
		logger.Errorf("Error updating task spec parameters, contexts, results and workspaces: %s", err)
		return err
	}
	tr.Status.TaskSpec = ts
	// strip a copy: ts stays live for the rest of the reconcile and is handed to createPod
	if !config.FromContextOrDefaults(ctx).FeatureFlags.KeepStatusSpecDescriptions {
		statusSpec := ts.DeepCopy()
		statusSpec.StripDescriptions()
		tr.Status.TaskSpec = statusSpec
	}

	if len(tr.Status.TaskSpec.Steps) > 0 {
		logger.Debugf("set taskspec for %s/%s - script: %s", tr.Namespace, tr.Name, tr.Status.TaskSpec.Steps[0].Script)
	}

	if pod == nil {
		pod, err = c.createPod(ctx, ts, tr, rtr, workspaceVolumes)
		if err != nil {
			newErr := c.handlePodCreationError(tr, err)
			logger.Errorf("Failed to create task run pod for taskrun %q: %v", tr.Name, newErr)
			return newErr
		}
	}

	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		c.clearPodEventStateForTaskRun(tr)
	}
	if config.FromContextOrDefaults(ctx).FeatureFlags.EnableSurfacePodEvents {
		c.observePodEventState(tr, pod)
		if pod.Status.Phase == corev1.PodPending && !shouldLookupPodEvents(pod) {
			c.discardCurrentPodWarning(tr, pod)
		}
	}

	lookupPodEvents := false
	lookupAttempted := false
	if config.FromContextOrDefaults(ctx).FeatureFlags.EnableSurfacePodEvents && shouldLookupPodEvents(pod) {
		condition := tr.Status.GetCondition(apis.ConditionSucceeded)
		if condition != nil && podconvert.IsLastObservedPodWarning(condition.Message) && c.hasCurrentPodWarning(tr, pod) {
			// The warning was produced for this Pod UID and remains the best
			// available diagnosis until the Pod reports a useful one.
		} else {
			// A prefix alone does not prove that the warning belongs to this Pod.
			// Prevent the Pod status renderer from carrying it forward while a
			// current-UID lookup is pending, exhausted, or being re-established.
			if condition != nil && podconvert.IsLastObservedPodWarning(condition.Message) {
				condition.Message = ""
			}
			lookupPodEvents = c.beginPodEventLookup(tr, pod)
			lookupAttempted = lookupPodEvents
		}
	}
	if !lookupPodEvents {
		ctx = podconvert.WithPodEventLookup(ctx, false)
	}

	if podconvert.IsPodExceedingNodeResources(pod) {
		recorder.Eventf(tr, corev1.EventTypeWarning, podconvert.ReasonExceededNodeResources, "Insufficient resources to schedule pod %q", pod.Name)
	}

	if podconvert.SidecarsReady(pod.Status) {
		if err := podconvert.UpdateReady(ctx, c.KubeClientSet, *pod); err != nil {
			return err
		}
		if err := c.metrics.RecordPodLatency(ctx, pod, tr); err != nil {
			logger.Warnf("Failed to log the metrics : %v", err)
		}
	}

	// Convert the Pod's status to the equivalent TaskRun Status.
	tr.Status, err = podconvert.MakeTaskRunStatus(ctx, logger, *tr, pod, c.KubeClientSet, rtr.TaskSpec)
	if err != nil {
		return err
	}
	if config.FromContextOrDefaults(ctx).FeatureFlags.EnableSurfacePodEvents && shouldLookupPodEvents(pod) {
		condition := tr.Status.GetCondition(apis.ConditionSucceeded)
		if condition != nil && podconvert.IsLastObservedPodWarning(condition.Message) {
			if lookupAttempted || c.hasCurrentPodWarning(tr, pod) {
				c.markCurrentPodWarning(tr, pod)
			}
		} else if lookupAttempted {
			c.schedulePodEventRetry(tr, pod)
		}
	}

	if err := func() error {
		_, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "validateTaskRunResults")
		defer span.End()
		return validateTaskRunResults(tr, rtr.TaskSpec)
	}(); err != nil {
		tr.Status.MarkResourceFailed(v1.TaskRunReasonFailedValidation, err)
		return err
	}

	logger.Infof("Successfully reconciled taskrun %s/%s with status: %#v", tr.Name, tr.Namespace, tr.Status.GetCondition(apis.ConditionSucceeded))
	return nil
}

func (c *Reconciler) updateTaskRunWithDefaultWorkspaces(ctx context.Context, tr *v1.TaskRun, taskSpec *v1.TaskSpec) error {
	ctx, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "updateTaskRunWithDefaultWorkspaces")
	defer span.End()
	configMap := config.FromContextOrDefaults(ctx)
	defaults := configMap.Defaults
	if defaults.DefaultTaskRunWorkspaceBinding != "" {
		var defaultWS v1.WorkspaceBinding
		if err := yaml.Unmarshal([]byte(defaults.DefaultTaskRunWorkspaceBinding), &defaultWS); err != nil {
			return fmt.Errorf("failed to unmarshal %v", defaults.DefaultTaskRunWorkspaceBinding)
		}
		workspaceBindings := map[string]v1.WorkspaceBinding{}
		for _, tsWorkspace := range taskSpec.Workspaces {
			if !tsWorkspace.Optional {
				workspaceBindings[tsWorkspace.Name] = v1.WorkspaceBinding{
					Name:                  tsWorkspace.Name,
					SubPath:               defaultWS.SubPath,
					VolumeClaimTemplate:   defaultWS.VolumeClaimTemplate,
					PersistentVolumeClaim: defaultWS.PersistentVolumeClaim,
					EmptyDir:              defaultWS.EmptyDir,
					ConfigMap:             defaultWS.ConfigMap,
					Secret:                defaultWS.Secret,
				}
			}
		}

		for _, trWorkspace := range tr.Spec.Workspaces {
			workspaceBindings[trWorkspace.Name] = trWorkspace
		}

		tr.Spec.Workspaces = []v1.WorkspaceBinding{}
		for _, wsBinding := range workspaceBindings {
			tr.Spec.Workspaces = append(tr.Spec.Workspaces, wsBinding)
		}
	}
	return nil
}

// syncMetadata persists label and annotation changes made during reconciliation.
// Knative's generated reconciler only calls UpdateStatus() after ReconcileKind returns,
// so metadata changes must be persisted separately. This is called via defer in
// ReconcileKind to ensure it runs on every exit path.
func (c *Reconciler) syncMetadata(ctx context.Context, tr *v1.TaskRun) (err error) {
	ctx, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "syncMetadata")
	defer span.End()
	defer func() {
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
			span.RecordError(err)
		}
	}()

	existing, err := c.taskRunLister.TaskRuns(tr.Namespace).Get(tr.Name)
	if err != nil {
		return fmt.Errorf("error getting TaskRun %s when syncing metadata: %w", tr.Name, err)
	}

	// Merge labels and annotations: existing values are preserved, reconciled values take precedence
	mergedLabels := kmap.Union(existing.Labels, tr.Labels)
	mergedAnnotations := kmap.Union(
		kmap.ExcludeKeys(existing.Annotations, tknreconciler.KubectlLastAppliedAnnotationKey),
		tr.Annotations,
	)

	if maps.Equal(mergedLabels, existing.ObjectMeta.Labels) && maps.Equal(mergedAnnotations, existing.ObjectMeta.Annotations) {
		return nil
	}

	updated := existing.DeepCopy()
	updated.Labels = mergedLabels
	updated.Annotations = mergedAnnotations
	tknreconciler.MarkMetadataUpdate(ctx)
	_, err = c.PipelineClientSet.TektonV1().TaskRuns(tr.Namespace).Update(ctx, updated, metav1.UpdateOptions{})
	return err
}

func (c *Reconciler) handlePodCreationError(tr *v1.TaskRun, err error) error {
	switch {
	case isResourceQuotaConflictError(err):
		// Requeue if it runs into ResourceQuotaConflictError Error i.e https://github.com/kubernetes/kubernetes/issues/67761
		tr.Status.StartTime = nil
		tr.Status.MarkResourceOngoing(podconvert.ReasonPodPending, "tried to create pod, but it failed with ResourceQuotaConflictError")
		return controller.NewRequeueAfter(time.Second)
	case isExceededResourceQuotaError(err):
		// If we are struggling to create the pod, then it hasn't started.
		tr.Status.StartTime = nil
		tr.Status.MarkResourceOngoing(podconvert.ReasonExceededResourceQuota, fmt.Sprint("TaskRun Pod exceeded available resources: ", err))
		return controller.NewRequeueAfter(time.Minute)
	case isTaskRunValidationFailed(err):
		tr.Status.MarkResourceFailed(v1.TaskRunReasonFailedValidation, err)
	case k8serrors.IsAlreadyExists(err):
		tr.Status.MarkResourceOngoing(podconvert.ReasonPodPending, "tried to create pod, but it already exists")
	case isPodAdmissionFailed(err):
		tr.Status.MarkResourceFailed(podconvert.ReasonPodAdmissionFailed, err)
	default:
		// The pod creation failed with unknown reason. The most likely
		// reason is that something is wrong with the spec of the Task, that we could
		// not check with validation before - i.e. pod template fields
		msg := fmt.Sprintf("failed to create task run pod %q: %v. Maybe ", tr.Name, err)
		if tr.Spec.TaskRef != nil {
			msg += fmt.Sprintf("missing or invalid Task %s/%s", tr.Namespace, tr.Spec.TaskRef.Name)
		} else {
			msg += "invalid TaskSpec"
		}
		err = controller.NewPermanentError(errors.New(msg))
		tr.Status.MarkResourceFailed(podconvert.ReasonPodCreationFailed, err)
	}
	return err
}

// failTaskRun stops a TaskRun with the provided Reason
// If a pod is associated to the TaskRun, it stops it
// failTaskRun function may return an error in case the pod could not be deleted
// failTaskRun may update the local TaskRun status, but it won't push the updates to etcd
func (c *Reconciler) failTaskRun(ctx context.Context, tr *v1.TaskRun, reason v1.TaskRunReason, message string) error {
	ctx, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "failTaskRun")
	defer span.End()
	logger := logging.FromContext(ctx)

	logger.Warnf("stopping task run %q because of %q", tr.Name, reason)
	tr.Status.MarkResourceFailed(reason, errors.New(message))

	completionTime := metav1.Time{Time: c.Clock.Now()}
	// update tr completed time
	tr.Status.CompletionTime = &completionTime

	if tr.Status.PodName == "" {
		logger.Warnf("task run %q has no pod running yet", tr.Name)
		return nil
	}

	// When the TaskRun is failed, we mark all running/waiting steps as failed
	// This is regardless of what happens with the Pod, which may be cancelled,
	// deleted, non existing or fail to delete
	// See https://github.com/tektoncd/pipeline/issues/8293 for more details.
	terminateStepsInPod(tr, reason)

	var err error
	if (reason == v1.TaskRunReasonCancelled || reason == v1.TaskRunReasonTimedOut) && (config.FromContextOrDefaults(ctx).FeatureFlags.EnableKeepPodOnCancel) {
		logger.Infof("Canceling task run %q by entrypoint, Reason: %s", tr.Name, reason)
		err = podconvert.CancelPod(ctx, c.KubeClientSet, tr.Namespace, tr.Status.PodName)
	} else {
		err = c.KubeClientSet.CoreV1().Pods(tr.Namespace).Delete(ctx, tr.Status.PodName, metav1.DeleteOptions{})
	}
	if err != nil && !k8serrors.IsNotFound(err) {
		logger.Errorf("Failed to terminate pod %s: %v", tr.Status.PodName, err)
		return err
	}

	return nil
}

// appendPreviousConditionContext preserves diagnostic context from the previous Succeeded
// condition when a TaskRun is being failed (e.g. due to cancellation or timeout). If the
// condition had a meaningful prior reason (not just Started/Running/Pending), the previous
// reason and message are appended to the new message so operators can see why the TaskRun
// was in its prior state. The prevCondition should be captured before InitializeConditions
// can overwrite it (e.g. the "before" variable from ReconcileKind).
func appendPreviousConditionContext(prevCondition *apis.Condition, message string) string {
	if prevCondition == nil {
		return message
	}
	if podconvert.IsLastObservedPodWarning(prevCondition.Message) {
		return message
	}
	switch prevCondition.Reason {
	case v1.TaskRunReasonStarted.String(),
		v1.TaskRunReasonRunning.String(),
		v1.TaskRunReasonPending.String():
		return message
	}
	if prevCondition.Message != "" {
		return fmt.Sprintf("%s\nPrevious status: [%s] %s", message, prevCondition.Reason, prevCondition.Message)
	}
	return message
}

func appendLastObservedPodWarning(prevCondition *apis.Condition, message string) string {
	if prevCondition == nil || !podconvert.IsLastObservedPodWarning(prevCondition.Message) || strings.Contains(message, prevCondition.Message) {
		return message
	}
	return fmt.Sprintf("%s. %s", message, prevCondition.Message)
}

// updateStepStatusesFromPod fetches the pod and updates step statuses in the TaskRun
// This is called before failing a TaskRun to ensure step statuses are populated
func (c *Reconciler) updateStepStatusesFromPod(ctx context.Context, tr *v1.TaskRun) error {
	logger := logging.FromContext(ctx)

	// If there's no pod yet, nothing to update
	if tr.Status.PodName == "" {
		return nil
	}

	// Fetch the pod
	pod, err := c.podLister.Pods(tr.Namespace).Get(tr.Status.PodName)
	if k8serrors.IsNotFound(err) {
		// Pod doesn't exist yet, nothing to update
		return nil
	} else if err != nil {
		return err
	}

	// Update step statuses from pod using the existing MakeTaskRunStatus function
	// This ensures consistency with the normal reconciliation path
	status, err := podconvert.MakeTaskRunStatus(podconvert.WithPodEventLookup(ctx, false), logger, *tr, pod, c.KubeClientSet, tr.Status.TaskSpec)
	if err != nil {
		return err
	}

	// Only update the Steps field to avoid overwriting other status fields
	tr.Status.Steps = status.Steps
	return nil
}

// terminateStepsInPod updates step states for TaskRun on TaskRun object since pod has been deleted for cancel or timeout
func terminateStepsInPod(tr *v1.TaskRun, taskRunReason v1.TaskRunReason) {
	// In Tekton's sequential model a Running step was actively executing only
	// if every earlier step already completed. Later Running containers and
	// those after a Waiting step are entrypoints polling for a predecessor's
	// post file; their StartedAt is container-creation time (#8479).
	activeRunningStepSeen := false
	allPreviousCompleted := true
	for i, step := range tr.Status.Steps {
		if step.Running != nil {
			startedAt := *tr.Status.CompletionTime
			if !activeRunningStepSeen && allPreviousCompleted {
				// First Running step after only completed steps; keep its start time.
				startedAt = step.Running.StartedAt
				activeRunningStepSeen = true
			}
			step.Terminated = &corev1.ContainerStateTerminated{
				ExitCode:   1,
				StartedAt:  startedAt,
				FinishedAt: *tr.Status.CompletionTime,
				// TODO(#7385): replace with more pod/container termination reason instead of overloading taskRunReason
				Reason:  taskRunReason.String(),
				Message: fmt.Sprintf("Step %s terminated as pod %s is terminated", step.Name, tr.Status.PodName),
			}
			step.TerminationReason = taskRunReason.String()
			step.Running = nil
			tr.Status.Steps[i] = step
			allPreviousCompleted = false
		} else if step.Waiting != nil {
			// Waiting steps never started; synthesize StartedAt == FinishedAt == CompletionTime.
			step.Terminated = &corev1.ContainerStateTerminated{
				ExitCode:   1,
				StartedAt:  *tr.Status.CompletionTime,
				FinishedAt: *tr.Status.CompletionTime,
				// TODO(#7385): replace with more pod/container termination reason instead of overloading taskRunReason
				Reason:  taskRunReason.String(),
				Message: fmt.Sprintf("Step %s terminated as pod %s is terminated", step.Name, tr.Status.PodName),
			}
			step.TerminationReason = taskRunReason.String()
			step.Waiting = nil
			tr.Status.Steps[i] = step
			allPreviousCompleted = false
		}
	}
}

// createPod creates a Pod based on the Task's configuration, with pvcName as a volumeMount
// TODO(dibyom): Refactor resource setup/substitution logic to its own function in the resources package
func (c *Reconciler) createPod(ctx context.Context, ts *v1.TaskSpec, tr *v1.TaskRun, rtr *resources.ResolvedTask, workspaceVolumes map[string]corev1.Volume) (_ *corev1.Pod, err error) {
	ctx, span := c.tracerProvider.Tracer(TracerName).Start(ctx, "createPod")
	defer span.End()
	defer func() {
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
			span.RecordError(err)
		}
	}()
	logger := logging.FromContext(ctx)

	// We don't want to mutate tr.Status.TaskSpec inside
	// the createPod function. It's possible that pod will
	// be killed before running and when rescheduling it
	// will cause bugs. As this function could be called
	// multiple times, we copy tr.Status.TaskSpec to help
	// in scheduling Pod.
	ts = ts.DeepCopy()

	// By this time, params and workspaces should be propagated down so we can
	// validate that all parameter variables and workspaces used in the TaskSpec are declared by the Task.
	if validateErr := v1.ValidateUsageOfDeclaredParameters(ctx, ts.Steps, ts.Params); validateErr != nil {
		logger.Errorf("Failed to create a pod for taskrun: %s due to task validation error %v", tr.Name, validateErr)
		return nil, validateErr
	}
	if validateErr := ts.Validate(ctx); validateErr != nil {
		logger.Errorf("Failed to create a pod for taskrun: %s due to task validation error %v", tr.Name, validateErr)
		return nil, validateErr
	}

	ts, err = workspace.Apply(ctx, *ts, tr.Spec.Workspaces, workspaceVolumes)
	if err != nil {
		logger.Errorf("Failed to create a pod for taskrun: %s due to workspace error %v", tr.Name, err)
		return nil, err
	}

	// Apply path substitutions for the legacy credentials helper (aka "creds-init")
	ts = resources.ApplyCredentialsPath(ts, pipeline.CredsDir)

	// Apply parameter substitution to PodTemplate if it exists
	if tr.Spec.PodTemplate != nil {
		var defaults []v1.ParamSpec
		if len(ts.Params) > 0 {
			defaults = append(defaults, ts.Params...)
		}
		updatedPodTemplate := resources.ApplyPodTemplateReplacements(tr.Spec.PodTemplate, tr, defaults...)
		if updatedPodTemplate != nil {
			trCopy := tr.DeepCopy()
			trCopy.Spec.PodTemplate = updatedPodTemplate
			tr = trCopy
		}
	}

	podbuilder := podconvert.Builder{
		Images:          c.Images,
		KubeClient:      c.KubeClientSet,
		EntrypointCache: c.entrypointCache,
	}
	pod, err := podbuilder.Build(ctx, tr, *ts,
		defaultresourcerequirements.NewTransformer(ctx),
		computeresources.NewTransformer(ctx, tr.Namespace, c.limitrangeLister),
		affinityassistant.NewTransformer(ctx, tr.Annotations),
	)
	if err != nil {
		return nil, fmt.Errorf("translating TaskSpec to Pod: %w", err)
	}

	// Stash the podname in case there's create conflict so that we can try
	// to fetch it.
	podName := pod.Name

	cfg := config.FromContextOrDefaults(ctx)
	if !cfg.FeatureFlags.EnableWaitExponentialBackoff {
		pod, err = c.KubeClientSet.CoreV1().Pods(tr.Namespace).Create(ctx, pod, metav1.CreateOptions{})
	} else {
		backoff := wait.Backoff{
			Duration: cfg.WaitExponentialBackoff.Duration, // Initial delay before retry
			Factor:   cfg.WaitExponentialBackoff.Factor,   // Multiplier for exponential growth
			Steps:    cfg.WaitExponentialBackoff.Steps,    // Maximum number of retry attempts
			Cap:      cfg.WaitExponentialBackoff.Cap,      // Maximum time spent before giving up
		}
		var result *corev1.Pod
		err = wait.ExponentialBackoff(backoff, func() (bool, error) {
			result = nil
			result, err = c.KubeClientSet.CoreV1().Pods(tr.Namespace).Create(ctx, pod, metav1.CreateOptions{})
			if err != nil {
				if ctrl.IsWebhookTimeout(err) {
					return false, nil // retry
				}
				return false, err // do not retry
			}
			pod = result
			return true, nil
		})
	}

	if err == nil && willOverwritePodSetAffinity(tr) {
		if recorder := controller.GetEventRecorder(ctx); recorder != nil {
			recorder.Eventf(tr, corev1.EventTypeWarning, "PodAffinityOverwrite", "Pod template affinity is overwritten by affinity assistant for pod %q", pod.Name)
		}
	}
	// If the pod failed to be created because it already exists, try to fetch
	// from the informer and return if successful. Otherwise, return the
	// original error.
	if err != nil && k8serrors.IsAlreadyExists(err) {
		if p, getErr := c.podLister.Pods(tr.Namespace).Get(podName); getErr == nil {
			return p, nil
		}
	}
	if err != nil {
		return nil, err
	}
	return pod, nil
}

// applyParamsContextsResultsAndWorkspaces applies parameter, context, results and workspace substitutions to the TaskSpec.
func applyParamsContextsResultsAndWorkspaces(ctx context.Context, tracer trace.Tracer, tr *v1.TaskRun, rtr *resources.ResolvedTask, workspaceVolumes map[string]corev1.Volume) (*v1.TaskSpec, error) {
	ctx, span := tracer.Start(ctx, "applyParamsContextsResultsAndWorkspaces")
	defer span.End()

	ts := rtr.TaskSpec.DeepCopy()
	var defaults []v1.ParamSpec
	if len(ts.Params) > 0 {
		defaults = append(defaults, ts.Params...)
	}
	// Apply parameter substitution from the taskrun.
	_, paramSpan := tracer.Start(ctx, "ApplyParameters")
	ts = resources.ApplyParameters(ts, tr, defaults...)
	paramSpan.End()

	// Apply context substitution from the taskrun
	ts = resources.ApplyContexts(ts, rtr.TaskName, tr)

	// Apply task result substitution
	ts = resources.ApplyResults(ts)

	// Apply step Artifacts substitution
	ts = resources.ApplyArtifacts(ts)
	// Apply step exitCode path substitution
	ts = resources.ApplyStepExitCodePath(ts)

	// Apply workspace resource substitution
	// propagate workspaces from taskrun to task.
	twn := []string{}
	for _, tw := range ts.Workspaces {
		twn = append(twn, tw.Name)
	}

	for _, trw := range tr.Spec.Workspaces {
		skip := false
		for _, tw := range twn {
			if tw == trw.Name {
				skip = true
				break
			}
		}
		if !skip {
			ts.Workspaces = append(ts.Workspaces, v1.WorkspaceDeclaration{Name: trw.Name})
		}
	}
	_, workspaceSpan := tracer.Start(ctx, "ApplyWorkspaces")
	ts = resources.ApplyWorkspaces(ctx, ts, ts.Workspaces, tr.Spec.Workspaces, workspaceVolumes)
	workspaceSpan.End()
	return ts, nil
}

func isExceededResourceQuotaError(err error) bool {
	return err != nil && k8serrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota")
}

func isTaskRunValidationFailed(err error) bool {
	return err != nil && strings.Contains(err.Error(), "TaskRun validation failed")
}

func isPodAdmissionFailed(err error) bool {
	return err != nil && k8serrors.IsForbidden(err) && (strings.Contains(err.Error(), "violates PodSecurity") ||
		strings.Contains(err.Error(), "security context constraint"))
}

// updateStoppedSidecarStatus updates SidecarStatus for sidecars that were
// terminated by nop image
func updateStoppedSidecarStatus(pod *corev1.Pod, tr *v1.TaskRun) error {
	tr.Status.Sidecars = []v1.SidecarState{}
	for _, s := range pod.Status.ContainerStatuses {
		if podconvert.IsContainerSidecar(s.Name) {
			var sidecarState corev1.ContainerState
			if s.LastTerminationState.Terminated != nil {
				// Sidecar has successfully by terminated by nop image
				lastTerminatedState := s.LastTerminationState.Terminated
				sidecarState = corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode:    lastTerminatedState.ExitCode,
						Reason:      "Completed",
						Message:     "Sidecar container successfully stopped by nop image",
						StartedAt:   lastTerminatedState.StartedAt,
						FinishedAt:  lastTerminatedState.FinishedAt,
						ContainerID: lastTerminatedState.ContainerID,
					},
				}
			} else {
				// Sidecar has not been terminated
				sidecarState = s.State
			}

			tr.Status.Sidecars = append(tr.Status.Sidecars, v1.SidecarState{
				ContainerState: *sidecarState.DeepCopy(),
				Name:           podconvert.TrimSidecarPrefix(s.Name),
				Container:      s.Name,
				ImageID:        s.ImageID,
			})
		}
	}
	return nil
}

// applyVolumeClaimTemplates and return WorkspaceBindings were templates is translated to PersistentVolumeClaims
func applyVolumeClaimTemplates(workspaceBindings []v1.WorkspaceBinding, owner metav1.OwnerReference) []v1.WorkspaceBinding {
	taskRunWorkspaceBindings := make([]v1.WorkspaceBinding, 0, len(workspaceBindings))
	for _, wb := range workspaceBindings {
		if wb.VolumeClaimTemplate == nil {
			taskRunWorkspaceBindings = append(taskRunWorkspaceBindings, wb)
			continue
		}

		// apply template
		b := v1.WorkspaceBinding{
			Name:    wb.Name,
			SubPath: wb.SubPath,
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: volumeclaim.GeneratePVCNameFromWorkspaceBinding(wb.VolumeClaimTemplate.Name, wb, owner),
			},
		}
		taskRunWorkspaceBindings = append(taskRunWorkspaceBindings, b)
	}
	return taskRunWorkspaceBindings
}

func storeTaskSpecAndMergeMeta(ctx context.Context, tr *v1.TaskRun, ts *v1.TaskSpec, meta *resolutionutil.ResolvedObjectMeta) error {
	// Only store the TaskSpec once, if it has never been set before.
	if tr.Status.TaskSpec == nil {
		// Snapshot the spec, stripping documentation-only descriptions to reduce etcd usage unless opted out. See #10321.
		snapshot := ts.DeepCopy()
		if !config.FromContextOrDefaults(ctx).FeatureFlags.KeepStatusSpecDescriptions {
			snapshot.StripDescriptions()
		}
		tr.Status.TaskSpec = snapshot
		if meta == nil {
			return nil
		}

		// Propagate annotations from Task to TaskRun. TaskRun annotations take precedences over Task.
		tr.ObjectMeta.Annotations = kmap.Union(kmap.ExcludeKeys(meta.Annotations, tknreconciler.KubectlLastAppliedAnnotationKey), tr.ObjectMeta.Annotations)
		// Propagate labels from Task to TaskRun. TaskRun labels take precedences over Task.
		tr.ObjectMeta.Labels = kmap.Union(meta.Labels, tr.ObjectMeta.Labels)
		if tr.Spec.TaskRef != nil {
			tr.ObjectMeta.Labels[pipeline.TaskLabelKey] = meta.Name
		}
	}

	cfg := config.FromContextOrDefaults(ctx)
	if cfg.FeatureFlags.EnableProvenanceInStatus {
		if tr.Status.Provenance == nil {
			tr.Status.Provenance = &v1.Provenance{}
		}
		// Store FeatureFlags in the Provenance.
		tr.Status.Provenance.FeatureFlags = cfg.FeatureFlags
		// Propagate RefSource from remote resolution to TaskRun Status
		// This lives outside of the status.spec check to avoid the case where only the spec is available in the first reconcile and refSource comes in next reconcile.
		if meta != nil && meta.RefSource != nil && tr.Status.Provenance.RefSource == nil {
			tr.Status.Provenance.RefSource = meta.RefSource
		}
	}

	return nil
}

// willOverwritePodSetAffinity returns a bool indicating whether the
// affinity for pods will be overwritten with affinity assistant.
func willOverwritePodSetAffinity(taskRun *v1.TaskRun) bool {
	var podTemplate pod.Template
	if taskRun.Spec.PodTemplate != nil {
		podTemplate = *taskRun.Spec.PodTemplate
	}
	return taskRun.Annotations[workspace.AnnotationAffinityAssistantName] != "" && podTemplate.Affinity != nil
}

// isResourceQuotaConflictError returns a bool indicating whether the
// k8 error is of kind resourcequotas or not
func isResourceQuotaConflictError(err error) bool {
	var k8Err k8serrors.APIStatus
	if !errors.As(err, &k8Err) {
		return false
	}
	k8ErrStatus := k8Err.Status()
	if k8ErrStatus.Reason != metav1.StatusReasonConflict {
		return false
	}
	return k8ErrStatus.Details != nil && k8ErrStatus.Details.Kind == "resourcequotas"
}

const (
	// optimisticLockErrorMsg is an error message exported from k8s.io/apiserver/pkg/registry/generic/registry.OptimisticLockErrorMsg
	// We made a tradeoff here because importing the package would introduce approximately 94klines
	// of code as a new dependency, and it would only be used to export one constant in one place.
	// In future we might find a better way to maintain consistency for this upstream error message.
	optimisticLockErrorMsg = "the object has been modified; please apply your changes to the latest version and try again"
)

// isConcurrentModificationError determines whether it is a concurrent
// modification  error depending on its error type and error message.
func isConcurrentModificationError(err error) bool {
	if !k8serrors.IsConflict(err) {
		return false
	}

	var se *k8serrors.StatusError
	if !errors.As(err, &se) {
		return false
	}

	return strings.Contains(err.Error(), optimisticLockErrorMsg)
}

// retryTaskRun archives taskRun.Status to taskRun.Status.RetriesStatus, and set
// taskRun status to Unknown with Reason v1.TaskRunReasonToBeRetried.
func retryTaskRun(tr *v1.TaskRun, message string) {
	newStatus := tr.Status.DeepCopy()
	newStatus.RetriesStatus = nil
	tr.Status.RetriesStatus = append(tr.Status.RetriesStatus, *newStatus)
	tr.Status.StartTime = nil
	tr.Status.CompletionTime = nil
	tr.Status.PodName = ""
	tr.Status.Results = nil
	taskRunCondSet := apis.NewBatchConditionSet()
	taskRunCondSet.Manage(&tr.Status).MarkUnknown(apis.ConditionSucceeded, v1.TaskRunReasonToBeRetried.String(), message)
}

var reschedulableReasons = map[string]struct{}{
	v1.TaskRunReasonInitContainerFailed.String(): {},
	v1.TaskRunReasonInitContainerOOM.String():    {},
}

func isReschedulableFailure(reason string) bool {
	_, ok := reschedulableReasons[reason]
	return ok
}

func (c *Reconciler) rescheduleTaskRunPod(ctx context.Context, tr *v1.TaskRun) (bool, error) {
	logger := logging.FromContext(ctx)

	count := 0
	if tr.Annotations != nil {
		if v, ok := tr.Annotations[v1.TaskRunPodRescheduleCountAnnotation]; ok {
			var err error
			count, err = strconv.Atoi(v)
			if err != nil {
				logger.Warnf("Invalid pod reschedule count annotation %q: %v", v, err)
				count = 0
			} else if count < 0 {
				logger.Warnf("Invalid negative pod reschedule count annotation %q", v)
				count = 0
			}
		}
	}

	if count >= v1.MaxPodRescheduleCount {
		logger.Infof("TaskRun %q reached max pod reschedule count (%d), not rescheduling", tr.Name, v1.MaxPodRescheduleCount)
		return false, nil
	}

	if tr.Status.PodName != "" {
		// Check the pod before incrementing the reschedule count so transient API
		// errors do not consume either the pod-reschedule budget or spec.retries.
		// If the pod is already gone, continue and clear the stale status below.
		_, err := c.KubeClientSet.CoreV1().Pods(tr.Namespace).Get(ctx, tr.Status.PodName, metav1.GetOptions{})
		if k8serrors.IsNotFound(err) {
			logger.Infof("Pod %q already deleted for TaskRun %q, continuing reschedule", tr.Status.PodName, tr.Name)
			err = nil
		}
		if err != nil {
			return false, fmt.Errorf("checking pod %s existence for reschedule: %w", tr.Status.PodName, err)
		}
		if err := c.KubeClientSet.CoreV1().Pods(tr.Namespace).Delete(ctx, tr.Status.PodName, metav1.DeleteOptions{}); err != nil && !k8serrors.IsNotFound(err) {
			return false, fmt.Errorf("deleting pod %s for reschedule: %w", tr.Status.PodName, err)
		}
	}

	count++
	if tr.Annotations == nil {
		tr.Annotations = make(map[string]string)
	}
	tr.Annotations[v1.TaskRunPodRescheduleCountAnnotation] = strconv.Itoa(count)

	condition := tr.Status.GetCondition(apis.ConditionSucceeded)
	msg := fmt.Sprintf("pod failed before step execution (%s), rescheduling (attempt %d/%d)", condition.Reason, count, v1.MaxPodRescheduleCount)
	logger.Infof("Rescheduling pod for TaskRun %q: %s", tr.Name, msg)

	// Clear stale status fields from the previous pod attempt so they don't
	// leak into the new pod's lifecycle.
	tr.Status.Steps = nil
	tr.Status.Sidecars = nil
	tr.Status.Results = nil
	tr.Status.Artifacts = nil
	tr.Status.CompletionTime = nil
	tr.Status.PodName = ""
	taskRunCondSet := apis.NewBatchConditionSet()
	taskRunCondSet.Manage(&tr.Status).MarkUnknown(apis.ConditionSucceeded, v1.TaskRunReasonPodRescheduled.String(), msg)

	recorder := controller.GetEventRecorder(ctx)
	recorder.Eventf(tr, corev1.EventTypeWarning, v1.TaskRunReasonPodRescheduled.String(), msg)

	return true, nil
}
