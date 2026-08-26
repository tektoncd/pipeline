/*
Copyright 2022 The Tekton Authors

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

package framework

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	pipelineapi "github.com/tektoncd/pipeline/pkg/apis/pipeline"
	pipelinev1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	pipelinev1beta1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1beta1"
	"github.com/tektoncd/pipeline/pkg/apis/resolution/v1beta1"
	rrclient "github.com/tektoncd/pipeline/pkg/client/resolution/clientset/versioned"
	rrv1beta1 "github.com/tektoncd/pipeline/pkg/client/resolution/listers/resolution/v1beta1"
	rrcache "github.com/tektoncd/pipeline/pkg/remoteresolution/resolver/framework/cache"
	resolutioncommon "github.com/tektoncd/pipeline/pkg/resolution/common"
	"github.com/tektoncd/pipeline/pkg/resolvermetrics"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/clock"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/logging"
	"knative.dev/pkg/reconciler"
	"sigs.k8s.io/yaml"
)

// defaultMaximumResolutionDuration is the maximum amount of time
// resolution may take.

// defaultMaximumResolutionDuration is the max time that a call to
// Resolve() may take. It can be overridden by a resolver implementing
// the framework.TimedResolution interface.
const defaultMaximumResolutionDuration = time.Minute

// statusDataPatch is the json structure that will be PATCHed into
// a ResolutionRequest with its data and annotations once successfully
// resolved.
type statusDataPatch struct {
	Annotations map[string]string             `json:"annotations"`
	Data        string                        `json:"data"`
	Source      *pipelinev1beta1.ConfigSource `json:"source"`
	RefSource   *pipelinev1.RefSource         `json:"refSource"`
}

// allowedResourceKinds lists the kinds of resources which
// are allowed to be resolved by resolvers
var allowedResourceKinds = []string{
	pipelineapi.PipelineRunControllerName,
	pipelineapi.PipelineControllerName,
	pipelineapi.TaskRunControllerName,
	pipelineapi.TaskControllerName,
	pipelineapi.RunControllerName,
	pipelineapi.CustomRunControllerName,
	pipelinev1beta1.StepActionKind,
}

// Reconciler handles ResolutionRequest objects, performs functionality
// common to all resolvers and delegates resolver-specific actions
// to its embedded type-specific Resolver object.
type Reconciler struct {
	// Implements reconciler.LeaderAware
	reconciler.LeaderAwareFuncs

	// Clock is used by the reconciler to track the passage of time
	// and can be overridden for tests.
	Clock clock.PassiveClock

	resolver                   Resolver
	kubeClientSet              kubernetes.Interface
	resolutionRequestLister    rrv1beta1.ResolutionRequestLister
	resolutionRequestClientSet rrclient.Interface

	configStore *ConfigStore
	metrics     *resolvermetrics.Recorder
}

var _ reconciler.LeaderAware = &Reconciler{}

// Reconcile receives the string key of a ResolutionRequest object, looks
// it up, checks it for common errors, and then delegates
// resolver-specific functionality to the reconciler's embedded
// type-specific resolver. Any errors that occur during validation or
// resolution are handled by updating or failing the ResolutionRequest.
func (r *Reconciler) Reconcile(ctx context.Context, key string) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		err = &resolutioncommon.InvalidResourceKeyError{Key: key, Original: err}
		return controller.NewPermanentError(err)
	}

	// Resolver controllers use controller.NewContext directly rather than a
	// generated reconciler, so they must enforce bucket ownership here.
	if !r.IsLeaderFor(types.NamespacedName{Namespace: namespace, Name: name}) {
		return controller.NewSkipKey(key)
	}

	rr, err := r.resolutionRequestLister.ResolutionRequests(namespace).Get(name)
	if err != nil {
		err := &resolutioncommon.GetResourceError{ResolverName: "resolutionrequest", Key: key, Original: err}
		return controller.NewPermanentError(err)
	}

	// If the pipelines controller has a deep queue, resolvers may reprocess
	// a ResolutionRequest before the pipelines controller marks the resolved
	// request as Done.
	if rr.IsResolved() || rr.IsDone() {
		return nil
	}

	// Inject request-scoped information into the context, such as
	// the namespace that the request originates from and the
	// configuration from the configmap this resolver is watching.
	ctx = resolutioncommon.InjectRequestNamespace(ctx, namespace)
	ctx = resolutioncommon.InjectRequestName(ctx, name)
	if r.configStore != nil {
		ctx = r.configStore.ToContext(ctx)
	}

	return r.resolve(ctx, key, rr)
}

// resolveResult carries the single terminal outcome of a resolver worker
// goroutine: either err is set or resource is set, never both.
type resolveResult struct {
	resource ResolvedResource
	err      error
}

func (r *Reconciler) resolve(ctx context.Context, key string, rr *v1beta1.ResolutionRequest) error {
	startTime := r.Clock.Now()
	resolverType := rr.Labels[resolutioncommon.LabelKeyResolverType]
	metricsStatus := resolvermetrics.StatusError
	resourceKind := resolvermetrics.ResourceKindUnknown
	defer func() {
		if r.metrics != nil && metricsStatus != "" {
			r.metrics.RecordResolution(ctx, resolverType, metricsStatus, resourceKind, r.Clock.Now().Sub(startTime))
		}
	}()

	resultChan := make(chan resolveResult, 1)

	paramsMap := make(map[string]string)
	for _, p := range rr.Spec.Params {
		paramsMap[p.Name] = p.Value.StringVal
	}

	// Centralized cache parameter validation for all resolvers
	if cacheMode, exists := paramsMap[rrcache.CacheParam]; exists && cacheMode != "" {
		if err := rrcache.Validate(cacheMode); err != nil {
			metricsStatus = resolvermetrics.StatusInvalidRequest
			return &resolutioncommon.InvalidRequestError{
				ResolutionRequestKey: key,
				Message:              err.Error(),
			}
		}
	}

	timeoutDuration := defaultMaximumResolutionDuration
	if timed, ok := r.resolver.(TimedResolution); ok {
		var err error
		timeoutDuration, err = timed.GetResolutionTimeout(ctx, defaultMaximumResolutionDuration, paramsMap)
		if err != nil {
			metricsStatus = resolutionMetricStatus(err)
			return err
		}
	}

	// A new context is created for resolution so that timeouts can
	// be enforced without affecting other uses of ctx (e.g. sending
	// Updates to ResolutionRequest objects).
	resolutionCtx, cancelFn := context.WithTimeout(ctx, timeoutDuration)
	defer cancelFn()

	go func() {
		resultChan <- r.asyncResolve(resolutionCtx, key, &rr.Spec)
	}()

	select {
	case res := <-resultChan:
		if res.err != nil {
			metricsStatus = resolutionMetricStatus(res.err)
			return r.OnError(ctx, rr, res.err)
		}
		resourceKind = resolvedResourceKind(res.resource)
		if err := r.writeResolvedData(ctx, rr, res.resource); err != nil {
			metricsStatus = resolutionMetricStatus(err)
			return err
		}
		metricsStatus = resolvermetrics.StatusSuccess
		return nil
	case <-resolutionCtx.Done():
		if err := resolutionCtx.Err(); err != nil {
			metricsStatus = resolutionMetricStatus(err)
			return r.OnError(ctx, rr, err)
		}
	}

	return errors.New("unknown error")
}

// asyncResolve validates and resolves off the reconcile path and returns
// exactly one result so the worker goroutine cannot send twice.
func (r *Reconciler) asyncResolve(ctx context.Context, key string, spec *v1beta1.ResolutionRequestSpec) resolveResult {
	validationError := r.resolver.Validate(ctx, spec)
	if validationError != nil {
		return resolveResult{err: &resolutioncommon.InvalidRequestError{
			ResolutionRequestKey: key,
			Message:              validationError.Error(),
		}}
	}
	resource, resolveErr := r.resolver.Resolve(ctx, spec)
	if resolveErr != nil {
		return resolveResult{err: &resolutioncommon.GetResourceError{
			ResolverName: r.resolver.GetName(ctx),
			Key:          key,
			Original:     resolveErr,
		}}
	}
	if err := ValidateResolvedResource(resource); err != nil {
		return resolveResult{err: &resolutioncommon.GetResourceError{
			ResolverName: r.resolver.GetName(ctx),
			Key:          key,
			Original:     fmt.Errorf("resolved resource validation error: %w", err),
		}}
	}
	return resolveResult{resource: resource}
}

// OnError is used to handle any situation where a ResolutionRequest has
// reached a terminal situation that cannot be recovered from.
func (r *Reconciler) OnError(ctx context.Context, rr *v1beta1.ResolutionRequest, err error) error {
	if resolutioncommon.IsErrTransient(err) {
		return err
	}
	if rr == nil {
		return controller.NewPermanentError(err)
	}
	if err != nil {
		_ = r.MarkFailed(ctx, rr, err)
		return controller.NewPermanentError(err)
	}
	return nil
}

// MarkFailed updates a ResolutionRequest as having failed. It returns
// errors that occur during the update process or nil if the update
// appeared to succeed.
func (r *Reconciler) MarkFailed(ctx context.Context, rr *v1beta1.ResolutionRequest, resolutionErr error) error {
	key := fmt.Sprintf("%s/%s", rr.Namespace, rr.Name)
	reason, resolutionErr := resolutioncommon.ReasonError(resolutionErr)
	latestGeneration, err := r.resolutionRequestClientSet.ResolutionV1beta1().ResolutionRequests(rr.Namespace).Get(ctx, rr.Name, metav1.GetOptions{})
	if err != nil {
		logging.FromContext(ctx).Warnf("error getting latest generation of resolutionrequest %q: %v", key, err)
		return err
	}
	if latestGeneration.IsDone() {
		return nil
	}
	latestGeneration.Status.MarkFailed(reason, resolutionErr.Error())
	_, err = r.resolutionRequestClientSet.ResolutionV1beta1().ResolutionRequests(rr.Namespace).UpdateStatus(ctx, latestGeneration, metav1.UpdateOptions{})
	if err != nil {
		logging.FromContext(ctx).Warnf("error marking resolutionrequest %q as failed: %v", key, err)
		return err
	}
	return nil
}

func (r *Reconciler) writeResolvedData(ctx context.Context, rr *v1beta1.ResolutionRequest, resource ResolvedResource) error {
	encodedData := base64.StdEncoding.Strict().EncodeToString(resource.Data())
	patchBytes, err := json.Marshal(map[string]statusDataPatch{
		"status": {
			Data:        encodedData,
			Annotations: resource.Annotations(),
			RefSource:   resource.RefSource(),
			Source:      (*pipelinev1beta1.ConfigSource)(resource.RefSource()),
		},
	})
	if err != nil {
		logging.FromContext(ctx).Warnf("writeResolvedData error serializing resource request patch for resolution request %s:%s: %s", rr.Namespace, rr.Name, err.Error())
		return r.OnError(ctx, rr, &resolutioncommon.UpdatingRequestError{
			ResolutionRequestKey: fmt.Sprintf("%s/%s", rr.Namespace, rr.Name),
			Original:             fmt.Errorf("error serializing resource request patch: %w", err),
		})
	}
	_, err = r.resolutionRequestClientSet.ResolutionV1beta1().ResolutionRequests(rr.Namespace).Patch(ctx, rr.Name, types.MergePatchType, patchBytes, metav1.PatchOptions{}, "status")
	if err != nil {
		logging.FromContext(ctx).Warnf("writeResolvedData error patching resolution request %s:%s: %s", rr.Namespace, rr.Name, err.Error())
		return r.OnError(ctx, rr, &resolutioncommon.UpdatingRequestError{
			ResolutionRequestKey: fmt.Sprintf("%s/%s", rr.Namespace, rr.Name),
			Original:             err,
		})
	}

	return nil
}

func resolutionMetricStatus(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return resolvermetrics.StatusTimeout
	case errors.Is(err, context.Canceled):
		return ""
	case isInvalidRequestError(err):
		return resolvermetrics.StatusInvalidRequest
	case resolutioncommon.IsErrTransient(err):
		return resolvermetrics.StatusError
	default:
		return resolvermetrics.StatusError
	}
}

func isInvalidRequestError(err error) bool {
	var invalidErr *resolutioncommon.InvalidRequestError
	return errors.As(err, &invalidErr)
}

func resolvedResourceKind(resource ResolvedResource) string {
	var metadata struct {
		Kind string
	}
	if err := yaml.Unmarshal(resource.Data(), &metadata); err != nil {
		return resolvermetrics.ResourceKindUnknown
	}
	switch metadata.Kind {
	case "Task", "Pipeline", "StepAction":
		return metadata.Kind
	default:
		return resolvermetrics.ResourceKindUnknown
	}
}
