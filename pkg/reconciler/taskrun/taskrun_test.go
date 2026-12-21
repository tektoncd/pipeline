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
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/sigstore/sigstore/pkg/signature"
	"github.com/tektoncd/pipeline/pkg/apis/config"
	cfgtesting "github.com/tektoncd/pipeline/pkg/apis/config/testing"
	"github.com/tektoncd/pipeline/pkg/apis/pipeline"
	pipelineErrors "github.com/tektoncd/pipeline/pkg/apis/pipeline/errors"
	"github.com/tektoncd/pipeline/pkg/apis/pipeline/pod"
	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	"github.com/tektoncd/pipeline/pkg/apis/pipeline/v1alpha1"
	"github.com/tektoncd/pipeline/pkg/apis/pipeline/v1beta1"
	resolutionv1beta1 "github.com/tektoncd/pipeline/pkg/apis/resolution/v1beta1"
	resolutionutil "github.com/tektoncd/pipeline/pkg/internal/resolution"
	podconvert "github.com/tektoncd/pipeline/pkg/pod"
	"github.com/tektoncd/pipeline/pkg/reconciler/events/k8sevent"
	"github.com/tektoncd/pipeline/pkg/reconciler/taskrun/resources"
	ttesting "github.com/tektoncd/pipeline/pkg/reconciler/testing"
	"github.com/tektoncd/pipeline/pkg/reconciler/volumeclaim"
	resolutioncommon "github.com/tektoncd/pipeline/pkg/resolution/common"
	remoteresource "github.com/tektoncd/pipeline/pkg/resolution/resource"
	_ "github.com/tektoncd/pipeline/pkg/taskrunmetrics/fake"
	"github.com/tektoncd/pipeline/pkg/trustedresources"
	"github.com/tektoncd/pipeline/pkg/trustedresources/verifier"
	"github.com/tektoncd/pipeline/pkg/workspace"
	"github.com/tektoncd/pipeline/test"
	"github.com/tektoncd/pipeline/test/diff"
	"github.com/tektoncd/pipeline/test/names"
	"github.com/tektoncd/pipeline/test/parse"
	"go.opentelemetry.io/otel/trace"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	k8sapierrors "k8s.io/apimachinery/pkg/api/errors"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8sruntimeschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	fakekubeclientset "k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/record"
	clock "k8s.io/utils/clock/testing"
	ptr "k8s.io/utils/pointer"
	"knative.dev/pkg/apis"
	duckv1 "knative.dev/pkg/apis/duck/v1"
	cminformer "knative.dev/pkg/configmap/informer"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/kmeta"
	"knative.dev/pkg/logging"
	pkgreconciler "knative.dev/pkg/reconciler"
	"knative.dev/pkg/system"
	_ "knative.dev/pkg/system/testing" // Setup system.Namespace()
	"sigs.k8s.io/yaml"
)

const (
	entrypointLocation = "/tekton/bin/entrypoint"
	workspaceDir       = "/workspace"
	currentAPIVersion  = "tekton.dev/v1"
)

var (
	defaultActiveDeadlineSeconds = int64(config.DefaultTimeoutMinutes * 60 * 1.5)
	images                       = pipeline.Images{
		EntrypointImage: "override-with-entrypoint:latest",
		NopImage:        "override-with-nop:latest",
		ShellImage:      "busybox",
	}
	now                      = time.Date(2022, time.January, 1, 0, 0, 0, 0, time.UTC)
	ignoreLastTransitionTime = cmpopts.IgnoreFields(apis.Condition{}, "LastTransitionTime.Inner.Time")
	// Pods are created with a random 5-character suffix that we want to
	// ignore in our diffs.
	ignoreRandomPodNameSuffix = cmp.FilterPath(func(path cmp.Path) bool {
		return path.GoString() == "{v1.ObjectMeta}.Name"
	}, cmp.Comparer(func(name1, name2 string) bool {
		return name1[:len(name1)-5] == name2[:len(name2)-5]
	}))
	ignoreStartTime           = cmpopts.IgnoreFields(v1.TaskRunStatusFields{}, "StartTime")
	ignoreCompletionTime      = cmpopts.IgnoreFields(v1.TaskRunStatusFields{}, "CompletionTime")
	ignoreObjectMeta          = cmpopts.IgnoreFields(metav1.ObjectMeta{}, "Labels", "ResourceVersion", "Annotations")
	ignoreStatusTaskSpec      = cmpopts.IgnoreFields(v1.TaskRunStatusFields{}, "TaskSpec")
	ignoreTaskRunStatusFields = cmpopts.IgnoreFields(v1.TaskRunStatusFields{}, "Steps", "Sidecars")

	resourceQuantityCmp = cmp.Comparer(func(x, y resource.Quantity) bool {
		return x.Cmp(y) == 0
	})

	ignoreEnvVarOrdering = cmpopts.SortSlices(func(x, y corev1.EnvVar) bool { return x.Name < y.Name })
	volumeSort           = cmpopts.SortSlices(func(i, j corev1.Volume) bool { return i.Name < j.Name })
	volumeMountSort      = cmpopts.SortSlices(func(i, j corev1.VolumeMount) bool { return i.Name < j.Name })

	simpleStep = v1.Step{
		Name:    "simple-step",
		Image:   "foo",
		Command: []string{"/mycmd"},
	}
	simpleTask = &v1.Task{
		ObjectMeta: objectMeta("test-task", "foo"),
		Spec: v1.TaskSpec{
			Steps: []v1.Step{simpleStep},
		},
	}
	simpleTypedTask = &v1.Task{
		ObjectMeta: objectMeta("test-task", "foo"),
		TypeMeta: metav1.TypeMeta{
			APIVersion: "tekton.dev/v1",
			Kind:       "Task",
		},
		Spec: v1.TaskSpec{
			Steps: []v1.Step{simpleStep},
		},
	}
	simpleTaskWithParamEnum = &v1.Task{
		ObjectMeta: objectMeta("test-task-param-enum", "foo"),
		TypeMeta: metav1.TypeMeta{
			APIVersion: "tekton.dev/v1",
			Kind:       "Task",
		},
		Spec: v1.TaskSpec{
			Params: []v1.ParamSpec{{
				Name: "param1",
				Enum: []string{"v1", "v2"},
			}, {
				Name:    "param2",
				Enum:    []string{"v1", "v2"},
				Default: &v1.ParamValue{Type: v1.ParamTypeString, StringVal: "v1"},
			}},
			Steps: []v1.Step{simpleStep},
		},
	}
	resultsTask = &v1.Task{
		ObjectMeta: objectMeta("test-results-task", "foo"),
		Spec: v1.TaskSpec{
			Steps: []v1.Step{simpleStep},
			Results: []v1.TaskResult{
				{
					Name: "aResult",
					Type: v1.ResultsTypeArray,
				}, {
					Name:       "objectResult",
					Type:       v1.ResultsTypeObject,
					Properties: map[string]v1.PropertySpec{"url": {Type: "string"}, "commit": {Type: "string"}},
				},
			},
		},
	}

	taskSidecar = &v1.Task{
		ObjectMeta: objectMeta("test-task-sidecar", "foo"),
		Spec: v1.TaskSpec{
			Steps: []v1.Step{{
				Name:  "step1",
				Image: "foo",
			}},
			Sidecars: []v1.Sidecar{{
				Name:  "sidecar1",
				Image: "image-id",
			}},
		},
	}
	taskMultipleSidecars = &v1.Task{
		ObjectMeta: objectMeta("test-task-sidecar", "foo"),
		Spec: v1.TaskSpec{
			Steps: []v1.Step{{
				Name:  "step1",
				Image: "foo",
			}},
			Sidecars: []v1.Sidecar{
				{
					Name:  "sidecar",
					Image: "image-id",
				},
				{
					Name:  "sidecar2",
					Image: "image-id",
				},
			},
		},
	}

	saTask = &v1.Task{
		ObjectMeta: objectMeta("test-with-sa", "foo"),
		Spec: v1.TaskSpec{
			Steps: []v1.Step{{
				Name:    "sa-step",
				Image:   "foo",
				Command: []string{"/mycmd"},
			}},
		},
	}

	templatedTask = &v1.Task{
		ObjectMeta: objectMeta("test-task-with-substitution", "foo"),
		Spec: v1.TaskSpec{
			Params: []v1.ParamSpec{
				{
					Name: "myarg",
					Type: v1.ParamTypeString,
				},
				{
					Name:    "myarghasdefault",
					Type:    v1.ParamTypeString,
					Default: v1.NewStructuredValues("dont see me"),
				},
				{
					Name:    "myarghasdefault2",
					Type:    v1.ParamTypeString,
					Default: v1.NewStructuredValues("thedefault"),
				},
				{
					Name: "configmapname",
					Type: v1.ParamTypeString,
				},
			},
			Steps: []v1.Step{
				{
					Image:   "myimage",
					Name:    "mycontainer",
					Command: []string{"/mycmd"},
					Args: []string{
						"--my-arg=$(inputs.params.myarg)",
						"--my-arg-with-default=$(inputs.params.myarghasdefault)",
						"--my-arg-with-default2=$(inputs.params.myarghasdefault2)",
						"--my-taskname-arg=$(context.task.name)",
						"--my-taskrun-arg=$(context.taskRun.name)",
					},
				},
				{
					Image:   "myotherimage",
					Name:    "myothercontainer",
					Command: []string{"/mycmd"},
					Args:    []string{"--my-other-arg=https://foo.git"},
				},
			},
			Volumes: []corev1.Volume{{
				Name: "volume-configmap",
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "$(inputs.params.configmapname)",
						},
					},
				},
			}},
		},
	}

	binVolume = corev1.Volume{
		Name: "tekton-internal-bin",
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
	internalStepsMount = corev1.VolumeMount{
		Name:      "tekton-internal-steps",
		MountPath: pipeline.StepsDir,
	}

	workspaceVolume = corev1.Volume{
		Name: "tekton-internal-workspace",
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
	homeVolume = corev1.Volume{
		Name: "tekton-internal-home",
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
	resultsVolume = corev1.Volume{
		Name: "tekton-internal-results",
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}

	artifactsVolume = corev1.Volume{
		Name: "tekton-internal-artifacts",
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
	downwardVolume = corev1.Volume{
		Name: "tekton-internal-downward",
		VolumeSource: corev1.VolumeSource{
			DownwardAPI: &corev1.DownwardAPIVolumeSource{
				Items: []corev1.DownwardAPIVolumeFile{{
					Path: "ready",
					FieldRef: &corev1.ObjectFieldSelector{
						FieldPath: "metadata.annotations['tekton.dev/ready']",
					},
				}},
			},
		},
	}
	stepsVolume = corev1.Volume{
		Name: "tekton-internal-steps",
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
)

const fakeVersion string = "unknown"

func placeToolsInitContainer(steps []string) corev1.Container {
	c := corev1.Container{
		Command: append([]string{"/ko-app/entrypoint", "init", "/ko-app/entrypoint", entrypointLocation}, steps...),
		VolumeMounts: []corev1.VolumeMount{{
			MountPath: "/tekton/bin",
			Name:      "tekton-internal-bin",
		}, internalStepsMount},
		WorkingDir: "/",
		Name:       "prepare",
		Image:      "override-with-entrypoint:latest",
	}
	c.SecurityContext = podconvert.SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}.GetSecurityContext(false)
	return c
}

var testClock = clock.NewFakePassiveClock(now)

func runVolume(i int) corev1.Volume {
	return corev1.Volume{
		Name: fmt.Sprintf("tekton-internal-run-%d", i),
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
}

func createServiceAccount(t *testing.T, assets test.Assets, name string, namespace string) {
	t.Helper()
	if name == "" {
		name = "default"
	}
	if _, err := assets.Clients.Kube.CoreV1().ServiceAccounts(namespace).Create(assets.Ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func init() {
	os.Setenv("KO_DATA_PATH", "./testdata/")
}

func getRunName(tr *v1.TaskRun) string {
	return strings.Join([]string{tr.Namespace, tr.Name}, "/")
}

// getTaskRunController returns an instance of the TaskRun controller/reconciler that has been seeded with
// d, where d represents the state of the system (existing resources) needed for the test.
func getTaskRunController(t *testing.T, d test.Data) (test.Assets, func()) {
	t.Helper()
	names.TestingSeed()
	return initializeTaskRunControllerAssets(t, d, pipeline.Options{Images: images})
}

func initializeTaskRunControllerAssets(t *testing.T, d test.Data, opts pipeline.Options) (test.Assets, func()) {
	t.Helper()
	assets, cancel, _ := initializeTaskRunControllerAssetsWithWatcher(t, d, opts)
	return assets, cancel
}

func initializeTaskRunControllerAssetsWithWatcher(t *testing.T, d test.Data, opts pipeline.Options) (test.Assets, func(), *cminformer.InformedWatcher) {
	t.Helper()
	ctx, _ := ttesting.SetupFakeContext(t)
	ctx, cancel := context.WithCancel(ctx)
	test.EnsureConfigurationConfigMapsExist(&d)
	c, informers := test.SeedTestData(t, ctx, d)
	configMapWatcher := cminformer.NewInformedWatcher(c.Kube, system.Namespace())
	ctl := NewController(&opts, testClock)(ctx, configMapWatcher)
	if err := configMapWatcher.Start(ctx.Done()); err != nil {
		t.Fatalf("error starting configmap watcher: %v", err)
	}

	if la, ok := ctl.Reconciler.(pkgreconciler.LeaderAware); ok {
		la.Promote(pkgreconciler.UniversalBucket(), func(pkgreconciler.Bucket, types.NamespacedName) {})
	}

	return test.Assets{
		Logger:     logging.FromContext(ctx),
		Controller: ctl,
		Clients:    c,
		Informers:  informers,
		Recorder:   controller.GetEventRecorder(ctx).(*record.FakeRecorder),
		Ctx:        ctx,
	}, cancel, configMapWatcher
}

func TestReconcile_ExplicitDefaultSA(t *testing.T) {
	taskRunSuccess := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-success
  namespace: foo
  uid: bar
spec:
  taskRef:
    apiVersion: v1
    name: test-task
`)
	taskRunWithSaSuccess := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-with-sa-run-success
  namespace: foo
  uid: bar
spec:
  serviceAccountName: test-sa
  taskRef:
    apiVersion: v1
    name: test-with-sa
`)
	taskruns := []*v1.TaskRun{taskRunSuccess, taskRunWithSaSuccess}
	defaultSAName := "pipelines"
	d := test.Data{
		TaskRuns: taskruns,
		Tasks:    []*v1.Task{simpleTask, saTask},
		ConfigMaps: []*corev1.ConfigMap{
			{
				ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
				Data: map[string]string{
					"default-service-account":        defaultSAName,
					"default-timeout-minutes":        "60",
					"default-managed-by-label-value": "tekton-pipelines",
				},
			},
		},
	}
	for _, tc := range []struct {
		name    string
		taskRun *v1.TaskRun
		wantPod *corev1.Pod
	}{{
		name:    "success",
		taskRun: taskRunSuccess,
		wantPod: expectedPod("test-taskrun-run-success-pod", "test-task", "test-taskrun-run-success", "bar", "foo", defaultSAName, nil, []stepForExpectedPod{{
			image: "foo",
			name:  "simple-step",
			cmd:   "/mycmd",
		}}),
	}, {
		name:    "serviceaccount",
		taskRun: taskRunWithSaSuccess,
		wantPod: expectedPod("test-taskrun-with-sa-run-success-pod", "test-with-sa", "test-taskrun-with-sa-run-success", "bar", "foo", "test-sa", nil, []stepForExpectedPod{{
			image: "foo",
			name:  "sa-step",
			cmd:   "/mycmd",
		}}),
	}} {
		t.Run(tc.name, func(t *testing.T) {
			saName := tc.taskRun.Spec.ServiceAccountName
			if saName == "" {
				saName = defaultSAName
			}
			d.ServiceAccounts = append(d.ServiceAccounts, &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{
					Name:      saName,
					Namespace: tc.taskRun.Namespace,
				},
			})
			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			c := testAssets.Controller
			clients := testAssets.Clients

			if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tc.taskRun)); err == nil {
				t.Error("Wanted a wrapped requeue error, but got nil.")
			} else if ok, _ := controller.IsRequeueKey(err); !ok {
				t.Errorf("expected no error. Got error %v", err)
			}
			if len(clients.Kube.Actions()) == 0 {
				t.Errorf("Expected actions to be logged in the kubeclient, got none")
			}

			tr, err := clients.Pipeline.TektonV1().TaskRuns(tc.taskRun.Namespace).Get(testAssets.Ctx, tc.taskRun.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("getting updated taskrun: %v", err)
			}
			condition := tr.Status.GetCondition(apis.ConditionSucceeded)
			if condition == nil || condition.Status != corev1.ConditionUnknown {
				t.Errorf("Expected invalid TaskRun to have in progress status, but had %v", condition)
			}
			if condition != nil && condition.Reason != v1.TaskRunReasonRunning.String() {
				t.Errorf("Expected reason %q but was %s", v1.TaskRunReasonRunning.String(), condition.Reason)
			}

			if tr.Status.PodName == "" {
				t.Fatalf("Reconcile didn't set pod name")
			}

			pod, err := clients.Kube.CoreV1().Pods(tr.Namespace).Get(testAssets.Ctx, tr.Status.PodName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("Failed to fetch build pod: %v", err)
			}

			if d := cmp.Diff(tc.wantPod.ObjectMeta, pod.ObjectMeta, ignoreRandomPodNameSuffix); d != "" {
				t.Errorf("Pod metadata doesn't match %s", diff.PrintWantGot(d))
			}

			if d := cmp.Diff(tc.wantPod.Spec, pod.Spec, resourceQuantityCmp, volumeSort, volumeMountSort, ignoreEnvVarOrdering); d != "" {
				t.Errorf("Pod spec doesn't match, %s", diff.PrintWantGot(d))
			}
			if len(clients.Kube.Actions()) == 0 {
				t.Fatalf("Expected actions to be logged in the kubeclient, got none")
			}
		})
	}
}

// TestReconcile_K8sEventsEmitted verifies that the core TaskRun reconciler emits k8s events.
// Cloud events are now sent exclusively by the dedicated tekton-events-controller (TEP-0137);
// the core reconciler has no cloudEventClient field and does not inject a CE client into context.
func TestReconcile_K8sEventsEmitted(t *testing.T) {
	task := parse.MustParseV1Task(t, `
metadata:
  name: test-task
  namespace: foo
spec:
  steps:
  - command:
    - /mycmd
    env:
    - name: foo
      value: bar
    image: foo
    name: simple-step
`)
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-not-started
  namespace: foo
  selfLink: /test/taskrun1
spec:
  taskRef:
    name: test-task
`)
	d := test.Data{
		Tasks:    []*v1.Task{task},
		TaskRuns: []*v1.TaskRun{taskRun},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	c := testAssets.Controller
	clients := testAssets.Clients
	saName := "default"
	if _, err := clients.Kube.CoreV1().ServiceAccounts(taskRun.Namespace).Create(testAssets.Ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      saName,
			Namespace: taskRun.Namespace,
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Error("Wanted a wrapped requeue error, but got nil.")
	} else if ok, _ := controller.IsRequeueKey(err); !ok {
		t.Errorf("expected no error. Got error %v", err)
	}
	if len(clients.Kube.Actions()) == 0 {
		t.Errorf("Expected actions to be logged in the kubeclient, got none")
	}

	tr, err := clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting updated taskrun: %v", err)
	}
	condition := tr.Status.GetCondition(apis.ConditionSucceeded)
	if condition == nil || condition.Status != corev1.ConditionUnknown {
		t.Errorf("Expected fresh TaskRun to have in progress status, but had %v", condition)
	}
	if condition != nil && condition.Reason != v1.TaskRunReasonRunning.String() {
		t.Errorf("Expected reason %q but was %s", v1.TaskRunReasonRunning.String(), condition.Reason)
	}

	// K8s events are still emitted by the core reconciler
	wantK8sEvents := []string{
		"Normal Start",
		"Normal Running",
	}
	err = k8sevent.CheckEventsOrdered(t, testAssets.Recorder.Events, "reconcile-k8s-events", wantK8sEvents)
	if err != nil {
		t.Error(err.Error())
	}
}

func TestReconcile(t *testing.T) {
	taskRunSuccess := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-success
  namespace: foo
  uid: bar
spec:
  taskRef:
    apiVersion: v1
    name: test-task
`)
	taskRunWithSaSuccess := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-with-sa-run-success
  namespace: foo
  uid: bar
spec:
  serviceAccountName: test-sa
  taskRef:
    apiVersion: v1
    name: test-with-sa
`)
	taskRunSubstitution := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-substitution
  namespace: foo
  uid: bar
spec:
  params:
  - name: myarg
    value: foo
  - name: myarghasdefault
    value: bar
  - name: configmapname
    value: configbar
  taskRef:
    apiVersion: v1
    name: test-task-with-substitution
`)
	taskRunWithTaskSpec := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-with-taskspec
  namespace: foo
  uid: bar
spec:
  params:
  - name: myarg
    value: foo
  taskSpec:
    params:
    - default: mydefault
      name: myarg
      type: string
    steps:
    - args:
      command:
      - /mycmd
      image: myimage
      name: mycontainer
`)

	taskRunWithLabels := parse.MustParseV1TaskRun(t, `
metadata:
  labels:
    TaskRunLabel: TaskRunValue
    tekton.dev/taskRun: WillNotBeUsed
  name: test-taskrun-with-labels
  namespace: foo
  uid: bar
spec:
  taskRef:
    name: test-task
`)

	taskRunWithAnnotations := parse.MustParseV1TaskRun(t, `
metadata:
  annotations:
    TaskRunAnnotation: TaskRunValue
  name: test-taskrun-with-annotations
  namespace: foo
  uid: bar
spec:
  taskRef:
    name: test-task
`)

	taskRunWithPod := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-with-pod
  namespace: foo
  uid: bar
spec:
  taskRef:
    name: test-task
status:
  podName: some-pod-abcdethat-no-longer-exists
`)

	taskRunWithCredentialsVariable := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-with-credentials-variable
  namespace: foo
  uid: bar
spec:
  taskSpec:
    steps:
    - command:
      - /mycmd $(credentials.path)
      image: myimage
      name: mycontainer
`)

	// Set up a fake registry to push an image to.
	s := httptest.NewServer(registry.New())
	defer s.Close()
	u, err := url.Parse(s.URL)
	if err != nil {
		t.Fatal(err)
	}

	// Upload the simple task to the registry for our taskRunBundle TaskRun.
	ref, err := test.CreateImage(u.Host+"/"+simpleTypedTask.Name, simpleTypedTask)
	if err != nil {
		t.Fatalf("failed to upload image with simple task: %s", err.Error())
	}

	taskRunBundle := parse.MustParseV1TaskRun(t, fmt.Sprintf(`
metadata:
  name: test-taskrun-bundle
  namespace: foo
  uid: bar
spec:
  taskRef:
    bundle: %s
    name: test-task
`, ref))

	taskruns := []*v1.TaskRun{
		taskRunSuccess, taskRunWithSaSuccess, taskRunSubstitution,
		taskRunWithTaskSpec, taskRunWithLabels, taskRunWithAnnotations, taskRunWithPod,
		taskRunWithCredentialsVariable, taskRunBundle,
	}

	d := test.Data{
		TaskRuns: taskruns,
		Tasks:    []*v1.Task{simpleTask, saTask, templatedTask},
	}
	for _, tc := range []struct {
		name       string
		taskRun    *v1.TaskRun
		wantPod    *corev1.Pod
		wantEvents []string
	}{{
		name:    "success",
		taskRun: taskRunSuccess,
		wantEvents: []string{
			"Normal Started ",
			"Normal Running Not all Steps",
		},
		wantPod: expectedPod("test-taskrun-run-success-pod", "test-task", "test-taskrun-run-success", "bar", "foo", config.DefaultServiceAccountValue, nil, []stepForExpectedPod{{
			image: "foo",
			name:  "simple-step",
			cmd:   "/mycmd",
		}}),
	}, {
		name:    "serviceaccount",
		taskRun: taskRunWithSaSuccess,
		wantEvents: []string{
			"Normal Started ",
			"Normal Running Not all Steps",
		},
		wantPod: expectedPod("test-taskrun-with-sa-run-success-pod", "test-with-sa", "test-taskrun-with-sa-run-success", "bar", "foo", "test-sa", nil, []stepForExpectedPod{{
			image: "foo",
			name:  "sa-step",
			cmd:   "/mycmd",
		}}),
	}, {
		name:    "params",
		taskRun: taskRunSubstitution,
		wantEvents: []string{
			"Normal Started ",
			"Normal Running Not all Steps",
		},
		wantPod: expectedPod("test-taskrun-substitution-pod", "test-task-with-substitution", "test-taskrun-substitution", "bar", "foo", config.DefaultServiceAccountValue, []corev1.Volume{{
			Name: "volume-configmap",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: "configbar",
					},
				},
			},
		}}, []stepForExpectedPod{
			{
				name:  "mycontainer",
				image: "myimage",
				cmd:   "/mycmd",
				args: []string{
					"--my-arg=foo",
					"--my-arg-with-default=bar",
					"--my-arg-with-default2=thedefault",
					"--my-taskname-arg=test-task-with-substitution",
					"--my-taskrun-arg=test-taskrun-substitution",
				},
			},
			{
				name:  "myothercontainer",
				image: "myotherimage",
				cmd:   "/mycmd",
				args:  []string{"--my-other-arg=https://foo.git"},
			},
		}),
	}, {
		name:    "taskrun-with-taskspec",
		taskRun: taskRunWithTaskSpec,
		wantEvents: []string{
			"Normal Started ",
			"Normal Running Not all Steps",
		},
		wantPod: expectedPod("test-taskrun-with-taskspec-pod", "", "test-taskrun-with-taskspec", "bar", "foo", config.DefaultServiceAccountValue, nil, []stepForExpectedPod{
			{
				name:  "mycontainer",
				image: "myimage",
				cmd:   "/mycmd",
			},
		}),
	}, {
		name:    "taskrun-with-pod",
		taskRun: taskRunWithPod,
		wantEvents: []string{
			"Normal Started ",
			"Normal Running Not all Steps",
		},
		wantPod: expectedPod("test-taskrun-with-pod-pod", "test-task", "test-taskrun-with-pod", "bar", "foo", config.DefaultServiceAccountValue, nil, []stepForExpectedPod{{
			name:  "simple-step",
			image: "foo",
			cmd:   "/mycmd",
		}}),
	}, {
		name:    "taskrun-with-credentials-variable-default-tekton-creds",
		taskRun: taskRunWithCredentialsVariable,
		wantEvents: []string{
			"Normal Started ",
			"Normal Running Not all Steps",
		},
		wantPod: expectedPod("test-taskrun-with-credentials-variable-pod", "", "test-taskrun-with-credentials-variable", "bar", "foo", config.DefaultServiceAccountValue, nil, []stepForExpectedPod{{
			name:  "mycontainer",
			image: "myimage",
			cmd:   "/mycmd /tekton/creds",
		}}),
	}, {
		name:    "remote-task",
		taskRun: taskRunBundle,
		wantEvents: []string{
			"Normal Started ",
			"Normal Running Not all Steps",
		},
		wantPod: expectedPod("test-taskrun-bundle-pod", "test-task", "test-taskrun-bundle", "bar", "foo", config.DefaultServiceAccountValue, nil, []stepForExpectedPod{{
			name:  "simple-step",
			image: "foo",
			cmd:   "/mycmd",
		}}),
	}} {
		t.Run(tc.name, func(t *testing.T) {
			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			c := testAssets.Controller
			clients := testAssets.Clients
			saName := tc.taskRun.Spec.ServiceAccountName
			createServiceAccount(t, testAssets, saName, tc.taskRun.Namespace)

			if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tc.taskRun)); err == nil {
				t.Error("Wanted a wrapped requeue error, but got nil.")
			} else if ok, _ := controller.IsRequeueKey(err); !ok {
				t.Errorf("expected no error. Got error %v", err)
			}
			if len(clients.Kube.Actions()) == 0 {
				t.Errorf("Expected actions to be logged in the kubeclient, got none")
			}

			tr, err := clients.Pipeline.TektonV1().TaskRuns(tc.taskRun.Namespace).Get(testAssets.Ctx, tc.taskRun.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("getting updated taskrun: %v", err)
			}
			condition := tr.Status.GetCondition(apis.ConditionSucceeded)
			if condition == nil || condition.Status != corev1.ConditionUnknown {
				t.Errorf("Expected invalid TaskRun to have in progress status, but had %v", condition)
			}
			if condition != nil && condition.Reason != v1.TaskRunReasonRunning.String() {
				t.Errorf("Expected reason %q but was %s", v1.TaskRunReasonRunning.String(), condition.Reason)
			}

			if tr.Status.PodName == "" {
				t.Fatalf("Reconcile didn't set pod name")
			}

			pod, err := clients.Kube.CoreV1().Pods(tr.Namespace).Get(testAssets.Ctx, tr.Status.PodName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("Failed to fetch build pod: %v", err)
			}

			if d := cmp.Diff(tc.wantPod.ObjectMeta, pod.ObjectMeta, ignoreRandomPodNameSuffix); d != "" {
				t.Errorf("Pod metadata doesn't match %s", diff.PrintWantGot(d))
			}

			pod.Name = tc.wantPod.Name // Ignore pod name differences, the pod name is generated and tested in pod_test.go
			if d := cmp.Diff(tc.wantPod.Spec, pod.Spec, resourceQuantityCmp, volumeSort, volumeMountSort, ignoreEnvVarOrdering); d != "" {
				t.Errorf("Pod spec doesn't match %s", diff.PrintWantGot(d))
			}
			if len(clients.Kube.Actions()) == 0 {
				t.Fatalf("Expected actions to be logged in the kubeclient, got none")
			}

			err = k8sevent.CheckEventsOrdered(t, testAssets.Recorder.Events, tc.name, tc.wantEvents)
			if err != nil {
				t.Error(err.Error())
			}
		})
	}
}

func TestAlphaReconcile(t *testing.T) {
	names.TestingSeed()
	taskRunWithOutputConfig := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-with-output-config
  namespace: foo
  uid: bar
spec:
  taskSpec:
    steps:
      - command:
        - /mycmd
        image: myimage
        name: mycontainer
        stdoutConfig:
          path: stdout.txt
`)

	taskRunWithOutputConfigAndWorkspace := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-with-output-config-ws
  namespace: foo
  uid: bar
spec:
  workspaces:
    - name: data
      emptyDir: {}
  taskSpec:
    workspaces:
      - name: data
    steps:
      - command:
        - /mycmd
        image: myimage
        name: mycontainer
        stdoutConfig:
          path: stdout.txt
`)

	taskruns := []*v1.TaskRun{
		taskRunWithOutputConfig, taskRunWithOutputConfigAndWorkspace,
	}

	cms := []*corev1.ConfigMap{{
		ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetFeatureFlagsConfigName()},
		Data: map[string]string{
			"enable-api-fields": config.AlphaAPIFields,
		},
	}}
	d := test.Data{
		ConfigMaps: cms,
		TaskRuns:   taskruns,
		Tasks:      []*v1.Task{simpleTask, saTask, templatedTask},
	}
	for _, tc := range []struct {
		name       string
		taskRun    *v1.TaskRun
		wantPod    *corev1.Pod
		wantEvents []string
	}{{
		name:    "taskrun-with-output-config",
		taskRun: taskRunWithOutputConfig,
		wantEvents: []string{
			"Normal Started ",
			"Normal Running Not all Steps",
		},
		wantPod: expectedPod("test-taskrun-with-output-config-pod", "", "test-taskrun-with-output-config", "bar", "foo", config.DefaultServiceAccountValue, nil, []stepForExpectedPod{{
			name:       "mycontainer",
			image:      "myimage",
			stdoutPath: "stdout.txt",
			cmd:        "/mycmd",
		}}),
	}, {
		name:    "taskrun-with-output-config-ws",
		taskRun: taskRunWithOutputConfigAndWorkspace,
		wantEvents: []string{
			"Normal Started ",
			"Normal Running Not all Steps",
		},
		wantPod: addVolumeMounts(expectedPod("test-taskrun-with-output-config-ws-pod", "", "test-taskrun-with-output-config-ws", "bar", "foo", config.DefaultServiceAccountValue, []corev1.Volume{{
			Name: "ws-d872e",
			VolumeSource: corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			},
		}}, []stepForExpectedPod{{
			name:       "mycontainer",
			image:      "myimage",
			stdoutPath: "stdout.txt",
			cmd:        "/mycmd",
		}}),
			[]corev1.VolumeMount{{
				Name:      "ws-d872e",
				MountPath: "/workspace/data",
			}}),
	}} {
		t.Run(tc.name, func(t *testing.T) {
			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			c := testAssets.Controller
			clients := testAssets.Clients
			saName := tc.taskRun.Spec.ServiceAccountName
			createServiceAccount(t, testAssets, saName, tc.taskRun.Namespace)

			if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tc.taskRun)); err == nil {
				t.Error("Wanted a wrapped requeue error, but got nil.")
			} else if ok, _ := controller.IsRequeueKey(err); !ok {
				t.Errorf("expected no error. Got error %v", err)
			}
			if len(clients.Kube.Actions()) == 0 {
				t.Errorf("Expected actions to be logged in the kubeclient, got none")
			}

			tr, err := clients.Pipeline.TektonV1().TaskRuns(tc.taskRun.Namespace).Get(testAssets.Ctx, tc.taskRun.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("getting updated taskrun: %v", err)
			}
			condition := tr.Status.GetCondition(apis.ConditionSucceeded)
			if condition == nil || condition.Status != corev1.ConditionUnknown {
				t.Errorf("Expected invalid TaskRun to have in progress status, but had %v", condition)
			}
			if condition != nil && condition.Reason != v1.TaskRunReasonRunning.String() {
				t.Errorf("Expected reason %q but was %s", v1.TaskRunReasonRunning.String(), condition.Reason)
			}

			if tr.Status.PodName == "" {
				t.Fatalf("Reconcile didn't set pod name")
			}

			pod, err := clients.Kube.CoreV1().Pods(tr.Namespace).Get(testAssets.Ctx, tr.Status.PodName, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("Failed to fetch build pod: %v", err)
			}

			if d := cmp.Diff(tc.wantPod.ObjectMeta, pod.ObjectMeta, ignoreRandomPodNameSuffix); d != "" {
				t.Errorf("Pod metadata doesn't match %s", diff.PrintWantGot(d))
			}

			pod.Name = tc.wantPod.Name // Ignore pod name differences, the pod name is generated and tested in pod_test.go
			if d := cmp.Diff(tc.wantPod.Spec, pod.Spec, resourceQuantityCmp, volumeSort, volumeMountSort, ignoreEnvVarOrdering); d != "" {
				t.Errorf("Pod spec doesn't match %s", diff.PrintWantGot(d))
			}
			if len(clients.Kube.Actions()) == 0 {
				t.Fatalf("Expected actions to be logged in the kubeclient, got none")
			}

			err = k8sevent.CheckEventsOrdered(t, testAssets.Recorder.Events, tc.name, tc.wantEvents)
			if err != nil {
				t.Error(err.Error())
			}
		})
	}
}

func addVolumeMounts(p *corev1.Pod, vms []corev1.VolumeMount) *corev1.Pod {
	for i, vm := range vms {
		p.Spec.Containers[i].VolumeMounts = append(p.Spec.Containers[i].VolumeMounts, vm)
	}
	return p
}

// TestReconcileWithResolver checks that a TaskRun with a populated Resolver
// field creates a ResolutionRequest object for that Resolver's type, and
// that when the request is successfully resolved the TaskRun begins running.
func TestReconcileWithResolver(t *testing.T) {
	resolverName := "foobar"
	tr := parse.MustParseV1TaskRun(t, `
metadata:
  name: tr
  namespace: default
spec:
  taskRef:
    resolver: foobar
  serviceAccountName: default
`)

	d := test.Data{
		TaskRuns: []*v1.TaskRun{tr},
		ServiceAccounts: []*corev1.ServiceAccount{{
			ObjectMeta: metav1.ObjectMeta{Name: tr.Spec.ServiceAccountName, Namespace: "foo"},
		}},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	c := testAssets.Controller
	clients := testAssets.Clients
	saName := "default"
	if _, err := clients.Kube.CoreV1().ServiceAccounts(tr.Namespace).Create(testAssets.Ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      saName,
			Namespace: tr.Namespace,
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tr)); err == nil {
		t.Error("Wanted a resource request in progress error, but got nil.")
	} else if controller.IsPermanentError(err) {
		t.Errorf("expected no error. Got error %v", err)
	}

	client := testAssets.Clients.ResolutionRequests.ResolutionV1beta1().ResolutionRequests("default")
	resolutionrequests, err := client.List(testAssets.Ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("unexpected error listing resource requests: %v", err)
	}
	numResolutionRequests := len(resolutionrequests.Items)
	if numResolutionRequests != 1 {
		t.Fatalf("expected exactly 1 resource request but found %d", numResolutionRequests)
	}

	resreq := &resolutionrequests.Items[0]
	resolutionRequestType := resreq.ObjectMeta.Labels["resolution.tekton.dev/type"]
	if resolutionRequestType != resolverName {
		t.Fatalf("expected resource request type %q but saw %q", resolutionRequestType, resolverName)
	}

	// Mock a successful resolution
	taskBytes := []byte(`
          kind: Task
          apiVersion: tekton.dev/v1
          metadata:
            name: foo
          spec:
            steps:
            - name: step1
              image: docker.io/library/ubuntu
              script: |
                echo "hello world!"
        `)
	resreq.Status.ResolutionRequestStatusFields.Data = base64.StdEncoding.Strict().EncodeToString(taskBytes)
	resreq.Status.MarkSucceeded()
	resreq, err = client.UpdateStatus(testAssets.Ctx, resreq, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("unexpected error updating resource request with resolved task data: %v", err)
	}

	// Check that the resolved task was recognized by the
	// TaskRun reconciler and that the TaskRun has now
	// started executing.
	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tr)); err != nil {
		if ok, _ := controller.IsRequeueKey(err); !ok {
			t.Errorf("expected no error. Got error %v", err)
		}
	}

	updatedTR, err := clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).Get(testAssets.Ctx, tr.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting updated taskrun: %v", err)
	}
	condition := updatedTR.Status.GetCondition(apis.ConditionSucceeded)
	if condition == nil || condition.Status != corev1.ConditionUnknown {
		t.Errorf("Expected fresh TaskRun to have in progress status, but had %v", condition)
	}
	if condition != nil && condition.Reason != v1.TaskRunReasonRunning.String() {
		t.Errorf("Expected reason %q but was %s", v1.TaskRunReasonRunning.String(), condition.Reason)
	}
}

// TestReconcileWithFailingResolver checks that a TaskRun with a failing Resolver
// field creates a ResolutionRequest object for that Resolver's type, and
// that when the request fails, the TaskRun fails.
func TestReconcileWithFailingResolver(t *testing.T) {
	resolverName := "foobar"
	tr := parse.MustParseV1TaskRun(t, `
metadata:
  name: tr
  namespace: default
spec:
  taskRef:
    resolver: foobar
  serviceAccountName: default
`)

	d := test.Data{
		TaskRuns: []*v1.TaskRun{tr},
		ServiceAccounts: []*corev1.ServiceAccount{{
			ObjectMeta: metav1.ObjectMeta{Name: tr.Spec.ServiceAccountName, Namespace: "foo"},
		}},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	c := testAssets.Controller
	clients := testAssets.Clients
	saName := "default"
	if _, err := clients.Kube.CoreV1().ServiceAccounts(tr.Namespace).Create(testAssets.Ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      saName,
			Namespace: tr.Namespace,
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tr)); err == nil {
		t.Error("Wanted a resource request in progress error, but got nil.")
	} else if controller.IsPermanentError(err) {
		t.Errorf("expected no error. Got error %v", err)
	}

	client := testAssets.Clients.ResolutionRequests.ResolutionV1beta1().ResolutionRequests("default")
	resolutionrequests, err := client.List(testAssets.Ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("unexpected error listing resource requests: %v", err)
	}
	numResolutionRequests := len(resolutionrequests.Items)
	if numResolutionRequests != 1 {
		t.Fatalf("expected exactly 1 resource request but found %d", numResolutionRequests)
	}

	resreq := &resolutionrequests.Items[0]
	resolutionRequestType := resreq.ObjectMeta.Labels["resolution.tekton.dev/type"]
	if resolutionRequestType != resolverName {
		t.Fatalf("expected resource request type %q but saw %q", resolutionRequestType, resolverName)
	}

	resreq.Status.MarkFailed(resolutioncommon.ReasonResolutionTimedOut, "resolution took longer than global timeout of 1 minute")
	resreq, err = client.UpdateStatus(testAssets.Ctx, resreq, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("unexpected error updating resource request with resolved pipeline data: %v", err)
	}

	// Check that the TaskRun fails.
	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tr)); err == nil {
		t.Fatalf("expected an error")
	}

	updatedTR, err := clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).Get(testAssets.Ctx, tr.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting updated taskrun: %v", err)
	}
	condition := updatedTR.Status.GetCondition(apis.ConditionSucceeded)
	if condition == nil || condition.Status != corev1.ConditionFalse {
		t.Errorf("Expected fresh TaskRun to have failed, but had %v", condition)
	}
	if condition != nil && condition.Reason != podconvert.ReasonFailedResolution {
		t.Errorf("Expected reason %q but was %s", podconvert.ReasonFailedResolution, condition.Reason)
	}
}

func TestReconcile_SetsStartTime(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun
  namespace: foo
spec:
  taskRef:
    name: test-task
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, "default", "foo")

	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Error("Wanted a wrapped requeue error, but got nil.")
	} else if ok, _ := controller.IsRequeueKey(err); !ok {
		t.Errorf("expected no error reconciling valid TaskRun but got %v", err)
	}

	newTr, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected TaskRun %s to exist but instead got error when getting it: %v", taskRun.Name, err)
	}
	if newTr.Status.StartTime == nil || newTr.Status.StartTime.IsZero() {
		t.Errorf("expected startTime to be set by reconcile but was %q", newTr.Status.StartTime)
	}
}

func TestReconcile_DoesntChangeStartTime(t *testing.T) {
	startTime := time.Date(2000, 1, 1, 1, 1, 1, 1, time.UTC)
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun
  namespace: foo
spec:
  taskRef:
    name: test-task
status:
  podName: the-pod
  taskSpec:
    steps:
    - image: foo
`)
	taskRun.Status.StartTime = &metav1.Time{Time: startTime}
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
		Pods: []*corev1.Pod{{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "foo",
				Name:      "the-pod",
			},
		}},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()

	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err != nil {
		t.Errorf("expected no error reconciling valid TaskRun but got %v", err)
	}

	if taskRun.Status.StartTime.Time != startTime {
		t.Errorf("expected startTime %q to be preserved by reconcile but was %q", startTime, taskRun.Status.StartTime)
	}
}

func TestReconcileOnPendingTaskRun(t *testing.T) {
	pendingTaskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-pending
  namespace: foo
spec:
  taskRef:
    name: test-task
  status: TaskRunPending
`)
	pendingCancelledTaskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-pending-cancelled
  namespace: foo
spec:
  taskRef:
    name: test-task
  status: TaskRunPending
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{pendingTaskRun, pendingCancelledTaskRun},
		Tasks:    []*v1.Task{simpleTask},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, "default", "foo")

	clients := testAssets.Clients

	// Pending -> Pending (first reconcile should keep it pending and not create a Pod).
	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(pendingTaskRun)); err != nil {
		t.Errorf("expected no error reconciling pending TaskRun but got %v", err)
	}

	updatedTR, err := clients.Pipeline.TektonV1().TaskRuns(pendingTaskRun.Namespace).Get(testAssets.Ctx, pendingTaskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected TaskRun %s to exist but instead got error when getting it: %v", pendingTaskRun.Name, err)
	}

	condition := updatedTR.Status.GetCondition(apis.ConditionSucceeded)
	if condition == nil || condition.Status != corev1.ConditionUnknown {
		t.Errorf("Expected pending TaskRun to have condition status Unknown, but had %v", condition)
	}
	if condition != nil && condition.Reason != v1.TaskRunReasonPending.String() {
		t.Errorf("Expected reason %q but was %q", v1.TaskRunReasonPending, condition.Reason)
	}
	if updatedTR.Status.StartTime != nil {
		t.Errorf("Start time should be nil for pending TaskRun, not: %s", updatedTR.Status.StartTime)
	}
	if updatedTR.Status.PodName != "" {
		t.Errorf("Pod should not be created for pending TaskRun, but PodName was %q", updatedTR.Status.PodName)
	}

	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(pendingCancelledTaskRun)); err != nil {
		t.Errorf("expected no error reconciling pending TaskRun but got %v", err)
	}

	updatedCancelledTR, err := clients.Pipeline.TektonV1().TaskRuns(pendingCancelledTaskRun.Namespace).Get(testAssets.Ctx, pendingCancelledTaskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected TaskRun %s to exist but instead got error when getting it: %v", pendingCancelledTaskRun.Name, err)
	}

	condition = updatedCancelledTR.Status.GetCondition(apis.ConditionSucceeded)
	if condition == nil || condition.Status != corev1.ConditionUnknown {
		t.Errorf("Expected pending cancelled TaskRun to have condition status Unknown, but had %v", condition)
	}
	if condition != nil && condition.Reason != v1.TaskRunReasonPending.String() {
		t.Errorf("Expected reason %q but was %q", v1.TaskRunReasonPending, condition.Reason)
	}
	if updatedCancelledTR.Status.StartTime != nil {
		t.Errorf("Start time should be nil for pending TaskRun, not: %s", updatedCancelledTR.Status.StartTime)
	}
	if updatedCancelledTR.Status.PodName != "" {
		t.Errorf("Pod should not be created for pending TaskRun, but PodName was %q", updatedCancelledTR.Status.PodName)
	}

	// Pending -> Running: clearing spec.status should start execution.
	updatedTR.Spec.Status = ""
	if _, err := clients.Pipeline.TektonV1().TaskRuns(updatedTR.Namespace).Update(testAssets.Ctx, updatedTR, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("Failed to update pending TaskRun to clear spec.status: %v", err)
	}

	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(updatedTR)); err != nil {
		if ok, _ := controller.IsRequeueKey(err); !ok {
			t.Errorf("expected a requeue error reconciling pending->running TaskRun but got %v", err)
		}
	}

	runningTR, err := clients.Pipeline.TektonV1().TaskRuns(updatedTR.Namespace).Get(testAssets.Ctx, updatedTR.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected TaskRun %s to exist but instead got error when getting it: %v", updatedTR.Name, err)
	}
	condition = runningTR.Status.GetCondition(apis.ConditionSucceeded)
	if condition == nil {
		t.Fatalf("Expected TaskRun %s to have a %s condition", runningTR.Name, apis.ConditionSucceeded)
	}
	if condition.Status != corev1.ConditionUnknown || condition.Reason != v1.TaskRunReasonRunning.String() {
		t.Errorf("Expected pending->running TaskRun to be Unknown/Running but got %v", condition)
	}
	if runningTR.Status.StartTime == nil {
		t.Errorf("Expected StartTime to be set for pending->running TaskRun, but it was nil")
	}
	if runningTR.Status.PodName == "" {
		t.Fatalf("Expected PodName to be set for pending->running TaskRun, but it was empty")
	}

	// Verify the Pod exists.
	if _, err := clients.Kube.CoreV1().Pods(runningTR.Namespace).Get(testAssets.Ctx, runningTR.Status.PodName, metav1.GetOptions{}); err != nil {
		t.Fatalf("Expected Pod %s to exist but got error: %v", runningTR.Status.PodName, err)
	}

	// Reconcile again; ensure we don't create a second Pod.
	podName := runningTR.Status.PodName
	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(runningTR)); err != nil {
		if ok, _ := controller.IsRequeueKey(err); !ok {
			t.Errorf("expected a requeue error reconciling running TaskRun but got %v", err)
		}
	}
	runningTR2, err := clients.Pipeline.TektonV1().TaskRuns(runningTR.Namespace).Get(testAssets.Ctx, runningTR.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected TaskRun %s to exist but instead got error when getting it: %v", runningTR.Name, err)
	}
	if runningTR2.Status.PodName != podName {
		t.Fatalf("Expected TaskRun PodName to stay %q after subsequent reconcile, but got %q", podName, runningTR2.Status.PodName)
	}

	podPrefix := runningTR.Name + "-pod"
	podList, err := clients.Kube.CoreV1().Pods(runningTR.Namespace).List(testAssets.Ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("Expected to list Pods but got error: %v", err)
	}
	var podCount int
	for _, p := range podList.Items {
		if strings.HasPrefix(p.Name, podPrefix) {
			podCount++
		}
	}
	if podCount != 1 {
		t.Fatalf("Expected exactly one Pod for %q, but found %d", podPrefix, podCount)
	}

	// Pending -> Cancelled: setting spec.status to TaskRunCancelled should cancel without creating a Pod.
	updatedCancelledTR.Spec.Status = "TaskRunCancelled"
	if _, err := clients.Pipeline.TektonV1().TaskRuns(updatedCancelledTR.Namespace).Update(testAssets.Ctx, updatedCancelledTR, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("Failed to update pending TaskRun to TaskRunCancelled: %v", err)
	}

	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(updatedCancelledTR)); err != nil {
		if ok, _ := controller.IsRequeueKey(err); !ok {
			t.Errorf("expected a requeue error reconciling pending->cancelled TaskRun but got %v", err)
		}
	}

	cancelledTR, err := clients.Pipeline.TektonV1().TaskRuns(updatedCancelledTR.Namespace).Get(testAssets.Ctx, updatedCancelledTR.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected TaskRun %s to exist but instead got error when getting it: %v", updatedCancelledTR.Name, err)
	}
	condition = cancelledTR.Status.GetCondition(apis.ConditionSucceeded)
	if condition == nil {
		t.Fatalf("Expected TaskRun %s to have a %s condition", cancelledTR.Name, apis.ConditionSucceeded)
	}
	if condition.Status != corev1.ConditionFalse || condition.Reason != v1.TaskRunReasonCancelled.String() {
		t.Errorf("Expected pending->cancelled TaskRun to be False/TaskRunCancelled but got %v", condition)
	}
	if cancelledTR.Status.PodName != "" {
		t.Errorf("Expected no Pod for pending->cancelled TaskRun, but PodName was %q", cancelledTR.Status.PodName)
	}

	cancelledPodPrefix := cancelledTR.Name + "-pod"
	podList, err = clients.Kube.CoreV1().Pods(cancelledTR.Namespace).List(testAssets.Ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("Expected to list Pods but got error: %v", err)
	}
	for _, p := range podList.Items {
		if strings.HasPrefix(p.Name, cancelledPodPrefix) {
			t.Fatalf("Expected no Pod for cancelled TaskRun %q, but found Pod %q", cancelledTR.Name, p.Name)
		}
	}
}

func TestReconcileInvalidTaskRuns(t *testing.T) {
	noTaskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: notaskrun
  namespace: foo
spec:
  taskRef:
    name: notask
`)
	taskRuns := []*v1.TaskRun{noTaskRun}
	tasks := []*v1.Task{simpleTask}

	d := test.Data{
		TaskRuns: taskRuns,
		Tasks:    tasks,
	}

	testcases := []struct {
		name       string
		taskRun    *v1.TaskRun
		reason     string
		wantEvents []string
	}{{
		name:    "task run with no task",
		taskRun: noTaskRun,
		reason:  podconvert.ReasonFailedResolution,
		wantEvents: []string{
			"Normal Started",
			"Warning Failed",
			"Warning InternalError",
		},
	}}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			c := testAssets.Controller
			clients := testAssets.Clients
			reconcileErr := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tc.taskRun))

			// When a TaskRun is invalid and can't run, we return a permanent error because
			// a regular error will tell the Reconciler to keep trying to reconcile; instead we want to stop
			// and forget about the Run.
			if reconcileErr == nil {
				t.Fatalf("Expected to see error when reconciling invalid TaskRun but none")
			}
			if !controller.IsPermanentError(reconcileErr) {
				t.Fatalf("Expected to see a permanent error when reconciling invalid TaskRun, got %s instead", reconcileErr)
			}

			// Check actions and events
			actions := clients.Kube.Actions()
			if len(actions) != 2 {
				t.Errorf("expected 2 actions, got %d. Actions: %#v", len(actions), actions)
			}

			err := k8sevent.CheckEventsOrdered(t, testAssets.Recorder.Events, tc.name, tc.wantEvents)
			if !(err == nil) {
				t.Error(err.Error())
			}

			newTr, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(tc.taskRun.Namespace).Get(testAssets.Ctx, tc.taskRun.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("Expected TaskRun %s to exist but instead got error when getting it: %v", tc.taskRun.Name, err)
			}
			// Since the TaskRun is invalid, the status should say it has failed
			condition := newTr.Status.GetCondition(apis.ConditionSucceeded)
			if condition == nil || condition.Status != corev1.ConditionFalse {
				t.Errorf("Expected invalid TaskRun to have failed status, but had %v", condition)
			}
			if condition != nil && condition.Reason != tc.reason {
				t.Errorf("Expected failure to be because of reason %q but was %s", tc.reason, condition.Reason)
			}
		})
	}
}

func TestReconcileRetry(t *testing.T) {
	var (
		toBeCanceledTaskRun = parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-retry-canceled
  namespace: foo
spec:
  retries: 1
  status: TaskRunCancelled
  taskRef:
    name: test-task
status:
  startTime: "2021-12-31T23:59:59Z"
  conditions:
  - reason: Running
    status: Unknown
    type: Succeeded
    message: "TaskRun \"test-taskrun-run-retry-canceled\" was cancelled. "
`)
		canceledTaskRun = parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-retry-canceled
  namespace: foo
spec:
  retries: 1
  status: TaskRunCancelled
  taskRef:
    name: test-task
status:
  startTime: "2021-12-31T23:59:59Z"
  completionTime: "2022-01-01T00:00:00Z"
  conditions:
  - reason: TaskRunCancelled
    status: "False"
    type: Succeeded
    message: "TaskRun \"test-taskrun-run-retry-canceled\" was cancelled. "
`)
		toBeTimedOutTaskRun = parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-retry-timedout
  namespace: foo
spec:
  retries: 1
  timeout: "10s"
  taskRef:
    name: test-task
status:
  startTime: "2021-12-31T00:00:00Z"
  conditions:
  - reason: Running
    status: Unknown
    type: Succeeded
    message: TaskRun "test-taskrun-run-retry-timedout" failed to finish within "10s"
`)
		timedOutTaskRun = parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-retry-timedout
  namespace: foo
spec:
  retries: 1
  timeout: "10s"
  taskRef:
    name: test-task
status:
  conditions:
  - reason: ToBeRetried
    status: Unknown
    type: Succeeded
    message: TaskRun "test-taskrun-run-retry-timedout" failed to finish within "10s"
  retriesStatus:
  - conditions:
    - reason: "TaskRunTimeout"
      status: "False"
      type: Succeeded
      message: TaskRun "test-taskrun-run-retry-timedout" failed to finish within "10s"
    startTime: "2021-12-31T00:00:00Z"
    completionTime: "2022-01-01T00:00:00Z"
    `)
		toFailOnPodFailureTaskRun = parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-retry-pod-failure
  namespace: foo
spec:
  retries: 1
  taskRef:
    name: test-task
status:
  startTime: "2021-12-31T23:59:59Z"
  podName: test-taskrun-run-retry-pod-failure-pod
  steps:
  - container: step-unamed-0
    name: unamed-0
    waiting:
      reason: "ImagePullBackOff"
`)
		failedOnPodFailureTaskRun = parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-retry-pod-failure
  namespace: foo
spec:
  retries: 1
  taskRef:
    name: test-task
status:
  conditions:
  - reason: ToBeRetried
    status: Unknown
    type: Succeeded
    message: "the step \"unamed-0\" in TaskRun \"test-taskrun-run-retry-pod-failure\" failed to pull the image \"\". The pod errored with the message: \".\""
  steps:
  - container: step-unamed-0
    name: unamed-0
    terminated:
      exitCode: 1
      finishedAt: "2022-01-01T00:00:00Z"
      reason: "TaskRunImagePullFailed"
  retriesStatus:
  - conditions:
    - reason: "TaskRunImagePullFailed"
      status: "False"
      type: Succeeded
      message: "the step \"unamed-0\" in TaskRun \"test-taskrun-run-retry-pod-failure\" failed to pull the image \"\". The pod errored with the message: \".\""
    startTime: "2021-12-31T23:59:59Z"
    completionTime: "2022-01-01T00:00:00Z"
    podName: test-taskrun-run-retry-pod-failure-pod
    steps:
    - container: step-unamed-0
      name: unamed-0
      terminated:
        exitCode: 1
        finishedAt: "2022-01-01T00:00:00Z"
        reason: "TaskRunImagePullFailed"
`)
		failedPod = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "test-taskrun-run-retry-pod-failure-pod"},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: "False",
				Reason: "PodFailed",
			}}},
		}
		toFailOnPrepareTaskRun = parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-retry-prepare-failure
  namespace: foo
spec:
  retries: 1
  taskRef:
    name: test-task
status:
  startTime: "2021-12-31T23:59:59Z"
  conditions:
  - reason: Running
    status: Unknown
    type: Succeeded
    lastTransitionTime: "2022-01-01T00:00:00Z"
`)
		failedOnPrepareTaskRun = parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-retry-prepare-failure
  namespace: foo
spec:
  retries: 1
  taskRef:
    name: test-task
status:
  conditions:
  - reason: ToBeRetried
    status: Unknown
    type: Succeeded
    message: "error when listing tasks for taskRun test-taskrun-run-retry-prepare-failure: tasks.tekton.dev \"test-task\" not found"
  retriesStatus:
  - conditions:
    - reason: TaskRunResolutionFailed
      status: "False"
      type: "Succeeded"
      message: "error when listing tasks for taskRun test-taskrun-run-retry-prepare-failure: tasks.tekton.dev \"test-task\" not found"
    startTime: "2021-12-31T23:59:59Z"
    completionTime: "2022-01-01T00:00:00Z"
`)
		prepareError                    = errors.New("error when listing tasks for taskRun test-taskrun-run-retry-prepare-failure: tasks.tekton.dev \"test-task\" not found")
		toFailOnReconcileFailureTaskRun = parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-results-type-mismatched
  namespace: foo
spec:
  retries: 1
  taskRef:
    name: test-results-task
status:
  startTime: "2021-12-31T23:59:59Z"
  results:
    - name: aResult
      type: string
      value: aResultValue
`)
		failedOnReconcileFailureTaskRun = parse.MustParseV1TaskRun(t, fmt.Sprintf(`
metadata:
  name: test-taskrun-results-type-mismatched
  namespace: foo
spec:
  retries: 1
  taskRef:
    name: test-results-task
status:
  conditions:
  - reason: ToBeRetried
    status: Unknown
    type: Succeeded
    message: "%sProvided results don't match declared results; may be invalid JSON or missing result declaration:  \"aResult\": task result is expected to be \"array\" type but was initialized to a different type \"string\""
  sideCars:
  retriesStatus:
  - conditions:
    - reason: TaskRunValidationFailed
      status: "False"
      type: "Succeeded"
      message: "%sProvided results don't match declared results; may be invalid JSON or missing result declaration:  \"aResult\": task result is expected to be \"array\" type but was initialized to a different type \"string\""
    startTime: "2021-12-31T23:59:59Z"
    completionTime: "2022-01-01T00:00:00Z"
    podName: "test-taskrun-results-type-mismatched-pod"
    provenance:
      featureFlags:
        runningInEnvWithInjectedSidecars: true
        enforceNonfalsifiability: "none"
        enableAPIFields: "alpha"
        sendCloudEventsForRuns: true
        awaitSidecarReadiness: true
        verificationNoMatchPolicy: "ignore"
        enableProvenanceInStatus: true
        resultExtractionMethod: "termination-message"
        maxResultSize: 4096
        setSecurityContext: true
        coschedule: "workspaces"
        disableInlineSpec: ""
  provenance:
    featureFlags:
      runningInEnvWithInjectedSidecars: true
      enableAPIFields: "alpha"
      sendCloudEventsForRuns: true
      enforceNonfalsifiability: "none"
      awaitSidecarReadiness: true
      verificationNoMatchPolicy: "ignore"
      enableProvenanceInStatus: true
      resultExtractionMethod: "termination-message"
      maxResultSize: 4096
      setSecurityContext: true
      coschedule: "workspaces"
      disableInlineSpec: ""
`, pipelineErrors.UserErrorLabel, pipelineErrors.UserErrorLabel))
		reconciliatonError = errors.New("Provided results don't match declared results; may be invalid JSON or missing result declaration:  \"aResult\": task result is expected to be \"array\" type but was initialized to a different type \"string\"")
		toBeRetriedTaskRun = parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-to-be-retried
  namespace: foo
spec:
  retries: 1
  taskRef:
    name: test-task
status:
  conditions:
  - reason: ToBeRetried
    status: Unknown
    type: Succeeded
  retriesStatus:
  - conditions:
    - reason: TimedOut
      status: "False"
      type: Succeeded
`)
		retriedTaskRun = parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-to-be-retried
  namespace: foo
spec:
  retries: 1
  taskRef:
    name: test-task
status:
  startTime: "2022-01-01T00:00:00Z"
  podName:   "test-taskrun-to-be-retried-pod-retry1"
  conditions:
  - reason: Running
    status: Unknown
    type: Succeeded
    message: Not all Steps in the Task have finished executing
  retriesStatus:
  - conditions:
    - reason: TimedOut
      status: "False"
      type: Succeeded
  provenance:
    featureFlags:
      runningInEnvWithInjectedSidecars: true
      enableAPIFields: "beta"
      sendCloudEventsForRuns: true
      enforceNonfalsifiability: "none"
      awaitSidecarReadiness: true
      verificationNoMatchPolicy: "ignore"
      enableProvenanceInStatus: true
      resultExtractionMethod: "termination-message"
      maxResultSize: 4096
      setSecurityContext: true
      coschedule: "workspaces"
      disableInlineSpec: ""
`)
		toBeRetriedWithResultsTaskRun = parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-with-results-to-be-retried
  namespace: foo
spec:
  retries: 1
  taskRef:
    name: test-results-task
status:
  startTime: "2021-12-31T23:59:59Z"
  results:
    - name: aResult
      type: string
      value: aResultValue
  conditions:
  - reason: Failed
    status: "False"
    type: Succeeded
`)
		retriedWithResultsTaskRun = parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-with-results-to-be-retried
  namespace: foo
spec:
  retries: 1
  taskRef:
    name: test-results-task
status:
  podName:   ""
  conditions:
  - reason: ToBeRetried
    status: Unknown
    type: Succeeded
  retriesStatus:
  - conditions:
    - reason: Failed
      status: "False"
      type: Succeeded
    results:
    - name: aResult
      type: string
      value: aResultValue
    startTime: "2021-12-31T23:59:59Z"
`)
	)

	for _, tc := range []struct {
		name               string
		testData           test.Data
		task               *v1.Task
		tr                 *v1.TaskRun
		pod                *corev1.Pod
		wantTr             *v1.TaskRun
		wantReconcileError error
		wantCompletionTime bool
		wantStartTime      bool
	}{{
		name: "No Retry on Cancellation",
		testData: test.Data{
			TaskRuns: []*v1.TaskRun{toBeCanceledTaskRun},
			Tasks:    []*v1.Task{simpleTask},
		},
		tr:                 toBeCanceledTaskRun,
		wantTr:             canceledTaskRun,
		wantCompletionTime: true,
		wantStartTime:      true,
	}, {
		name: "Retry on TimedOut",
		testData: test.Data{
			TaskRuns: []*v1.TaskRun{toBeTimedOutTaskRun},
			Tasks:    []*v1.Task{simpleTask},
		},
		tr:            toBeTimedOutTaskRun,
		wantTr:        timedOutTaskRun,
		wantStartTime: false,
	}, {
		name: "Retry on TaskRun Pod Failure",
		testData: test.Data{
			TaskRuns: []*v1.TaskRun{toFailOnPodFailureTaskRun},
			Tasks:    []*v1.Task{simpleTask},
			Pods:     []*corev1.Pod{failedPod},
		},
		tr:            toFailOnPodFailureTaskRun,
		wantTr:        failedOnPodFailureTaskRun,
		wantStartTime: false,
	}, {
		name: "Retry on TaskRun Prepare Failure",
		testData: test.Data{
			TaskRuns: []*v1.TaskRun{toFailOnPrepareTaskRun},
		},
		tr:                 toFailOnPrepareTaskRun,
		wantTr:             failedOnPrepareTaskRun,
		wantReconcileError: prepareError,
		wantStartTime:      false,
	}, {
		name: "Retry on TaskRun Reconciliation Failure",
		testData: test.Data{
			TaskRuns: []*v1.TaskRun{toFailOnReconcileFailureTaskRun},
			Tasks:    []*v1.Task{resultsTask},
			ConfigMaps: []*corev1.ConfigMap{{
				ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetFeatureFlagsConfigName()},
				Data: map[string]string{
					"enable-api-fields": config.AlphaAPIFields,
				},
			}},
		},
		tr:                 toFailOnReconcileFailureTaskRun,
		wantTr:             failedOnReconcileFailureTaskRun,
		wantReconcileError: reconciliatonError,
		wantStartTime:      false,
	}, {
		name: "Start a ToBeRetried TaskRun",
		testData: test.Data{
			TaskRuns: []*v1.TaskRun{toBeRetriedTaskRun},
			Tasks:    []*v1.Task{simpleTask},
		},
		tr:            toBeRetriedTaskRun,
		wantTr:        retriedTaskRun,
		wantStartTime: true,
	}, {
		name: "TaskRun retry and clear the results",
		testData: test.Data{
			TaskRuns: []*v1.TaskRun{toBeRetriedWithResultsTaskRun},
			Tasks:    []*v1.Task{resultsTask},
		},
		tr:            toBeRetriedWithResultsTaskRun,
		wantTr:        retriedWithResultsTaskRun,
		wantStartTime: false,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			testAssets, cancel := getTaskRunController(t, tc.testData)
			defer cancel()
			c := testAssets.Controller
			clients := testAssets.Clients
			createServiceAccount(t, testAssets, "default", tc.tr.Namespace)

			err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tc.tr))
			if ok, _ := controller.IsRequeueKey(err); err == nil || !ok {
				// No error; or error equals each other
				if !(err == nil && tc.wantReconcileError == nil) &&
					!(err != nil && tc.wantReconcileError != nil && strings.TrimSuffix(err.Error(), "\n\n") == tc.wantReconcileError.Error()) {
					t.Errorf("Reconcile(): %v, want %v", err, tc.wantReconcileError)
				}
			}

			reconciledTaskRun, err := clients.Pipeline.TektonV1().TaskRuns("foo").Get(testAssets.Ctx, tc.tr.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("got %v; want nil", err)
			}

			ignoreFields := []cmp.Option{
				ignoreLastTransitionTime,
				ignoreStartTime,
				ignoreCompletionTime,
				ignoreObjectMeta,
				ignoreStatusTaskSpec,
				ignoreTaskRunStatusFields,
			}
			if d := cmp.Diff(tc.wantTr, reconciledTaskRun, ignoreFields...); d != "" {
				t.Errorf("Didn't get expected TaskRun: %v", diff.PrintWantGot(d))
			}

			if !tc.wantCompletionTime && reconciledTaskRun.Status.CompletionTime != nil {
				t.Error("Expect completion time to be nil")
			}
			if tc.wantCompletionTime && reconciledTaskRun.Status.CompletionTime == nil {
				t.Error("Didn't expect completion time to be nil")
			}
			if !tc.wantStartTime && reconciledTaskRun.Status.StartTime != nil {
				t.Error("Expect completion time to be nil")
			}
			if tc.wantStartTime && reconciledTaskRun.Status.StartTime == nil {
				t.Error("Didn't expect completion time to be nil")
			}
		})
	}
}

func TestReconcileGetTaskError(t *testing.T) {
	tr := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-success
  namespace: foo
spec:
  taskRef:
    name: test-task
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{tr},
		Tasks:    []*v1.Task{simpleTask},
	}
	for _, v := range []error{
		errors.New("etcdserver: leader changed"),
		context.DeadlineExceeded,
		apierrors.NewConflict(pipeline.TaskRunResource, "", nil),
		apierrors.NewServerTimeout(pipeline.TaskRunResource, "", 0),
		apierrors.NewTimeoutError("", 0),
	} {
		testAssets, cancel := getTaskRunController(t, d)
		defer cancel()
		c := testAssets.Controller
		clients := testAssets.Clients
		createServiceAccount(t, testAssets, "default", tr.Namespace)

		failingReactorActivated := true
		clients.Pipeline.PrependReactor("*", "tasks", func(action ktesting.Action) (handled bool, ret runtime.Object, err error) {
			return failingReactorActivated, &v1.Task{}, v
		})
		err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tr))
		if err == nil {
			t.Error("Wanted a wrapped error, but got nil.")
		}
		if controller.IsPermanentError(err) {
			t.Errorf("Unexpected permanent error %v", err)
		}

		failingReactorActivated = false
		err = c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tr))
		if err != nil {
			if ok, _ := controller.IsRequeueKey(err); !ok {
				t.Errorf("unexpected error in TaskRun reconciliation: %v", err)
			}
		}
		reconciledRun, err := clients.Pipeline.TektonV1().TaskRuns("foo").Get(testAssets.Ctx, tr.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("Somehow had error getting reconciled run out of fake client: %s", err)
		}
		condition := reconciledRun.Status.GetCondition(apis.ConditionSucceeded)
		if !condition.IsUnknown() {
			t.Errorf("Expected TaskRun to still be running but succeeded condition is %v", condition.Status)
		}
	}
}

func TestReconcile_InvalidRemoteTask(t *testing.T) {
	namespace := "foo"
	trName := "test-task-run-success"
	trs := []*v1.TaskRun{parse.MustParseV1TaskRun(t, `
metadata:
  name: test-task-run-success
  namespace: foo
spec:
  taskRef:
    resolver: bar
`)}
	ts := parse.MustParseV1Task(t, `
metadata:
  name: test-task
  namespace: foo
spec:
  steps:
  - image: busybox
    script: echo hello
`)

	taskBytes, err := yaml.Marshal(ts)
	if err != nil {
		t.Fatal("failed to marshal task", err)
	}
	taskReq := getResolvedResolutionRequest(t, "bar", taskBytes, "foo", trName)

	tcs := []struct {
		name             string
		webhookErr       error
		wantPermanentErr bool
		wantFailed       bool
	}{{
		name:             "webhook validation fails: invalid object",
		webhookErr:       apierrors.NewBadRequest("bad request"),
		wantPermanentErr: true,
		wantFailed:       true,
	}, {
		name:             "webhook validation fails with permanent error",
		webhookErr:       apierrors.NewInvalid(schema.GroupKind{Group: "tekton.dev/v1", Kind: "TaskRun"}, "taskrun", field.ErrorList{}),
		wantPermanentErr: true,
		wantFailed:       true,
	}, {
		name:             "webhook validation fails: retryable",
		webhookErr:       apierrors.NewTimeoutError("timeout", 5),
		wantPermanentErr: false,
		wantFailed:       false,
	}}
	for _, tc := range tcs {
		d := test.Data{
			TaskRuns: trs,
			ConfigMaps: []*corev1.ConfigMap{
				{
					ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
					Data: map[string]string{
						"enable-api-fields": "beta",
					},
				},
			},
			ResolutionRequests: []*resolutionv1beta1.ResolutionRequest{&taskReq},
		}
		testAssets, cancel := getTaskRunController(t, d)
		defer cancel()
		c := testAssets.Controller
		clients := testAssets.Clients
		// Create an error when the Pipeline client attempts to create Tasks
		clients.Pipeline.PrependReactor("create", "tasks", func(action ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, tc.webhookErr
		})
		err = c.Reconciler.Reconcile(testAssets.Ctx, fmt.Sprintf("%s/%s", namespace, trName))
		if tc.wantPermanentErr != controller.IsPermanentError(err) {
			t.Errorf("expected permanent error: %t but got %s", tc.wantPermanentErr, err)
		}
		reconciledRun, err := clients.Pipeline.TektonV1().TaskRuns(namespace).Get(testAssets.Ctx, trName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("Somehow had error getting reconciled run out of fake client: %s", err)
		}

		if tc.wantFailed && reconciledRun.Status.GetCondition(apis.ConditionSucceeded).Reason != v1.TaskRunReasonTaskFailedValidation.String() {
			t.Errorf("Expected TaskRun to have reason FailedValidation, but condition reason is %s", reconciledRun.Status.GetCondition(apis.ConditionSucceeded))
		}
		if !tc.wantFailed && reconciledRun.Status.GetCondition(apis.ConditionSucceeded).IsFalse() {
			t.Errorf("Expected TaskRun to not be failed but has condition status false")
		}
	}
}

func TestReconcile_RemoteStepAction_Success(t *testing.T) {
	tr := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-task-run-success
  namespace: foo
spec:
  taskSpec:
    steps:
      - ref:
          resolver: bar
`)

	stepAction := parse.MustParseV1beta1StepAction(t, `
metadata:
  name: stepAction
  namespace: foo
spec:
  image: myImage
  command: ["ls"]
`)

	stepActionBytes, err := yaml.Marshal(stepAction)
	if err != nil {
		t.Fatal("failed to marshal StepAction", err)
	}
	stepActionReq := getResolvedResolutionRequest(t, "bar", stepActionBytes, tr.Namespace, tr.Name)

	d := test.Data{
		TaskRuns: []*v1.TaskRun{tr},
		ConfigMaps: []*corev1.ConfigMap{
			{
				ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
			},
		},
		ResolutionRequests: []*resolutionv1beta1.ResolutionRequest{&stepActionReq},
	}

	testAssets, cancel := getTaskRunController(t, d)
	createServiceAccount(t, testAssets, "default", tr.Namespace)
	defer cancel()
	c := testAssets.Controller
	clients := testAssets.Clients
	err = c.Reconciler.Reconcile(testAssets.Ctx, fmt.Sprintf("%s/%s", tr.Namespace, tr.Name))
	if controller.IsPermanentError(err) {
		t.Errorf("Not expected permanent error but got %v", err)
	}
	reconciledRun, err := clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).Get(testAssets.Ctx, tr.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Somehow had error getting reconciled run out of fake client: %s", err)
	}
	if reconciledRun.Status.GetCondition(apis.ConditionSucceeded).IsFalse() {
		t.Errorf("Expected TaskRun to not be failed but has condition status false")
	}
}

func TestReconcile_ClusterResolvedTaskUsesTaskNamespaceForLocalStepAction(t *testing.T) {
	const (
		taskRunNamespace = "taskrun-ns"
		taskNamespace    = "task-ns"
	)
	tr := parse.MustParseV1TaskRun(t, `
metadata:
  name: cross-namespace-task
  namespace: taskrun-ns
spec:
  taskRef:
    resolver: cluster
`)
	task := parse.MustParseV1Task(t, `
metadata:
  name: resolved-task
  namespace: task-ns
spec:
  steps:
  - name: referenced-step
    ref:
      name: local-action
`)
	stepAction := parse.MustParseV1beta1StepAction(t, `
metadata:
  name: local-action
  namespace: task-ns
spec:
  image: busybox
  command: ["echo", "resolved"]
`)
	taskBytes, err := yaml.Marshal(task)
	if err != nil {
		t.Fatal(err)
	}
	taskRequest := getResolvedResolutionRequest(t, "cluster", taskBytes, taskRunNamespace, tr.Name)
	d := test.Data{
		TaskRuns:           []*v1.TaskRun{tr},
		StepActions:        []*v1beta1.StepAction{stepAction},
		ResolutionRequests: []*resolutionv1beta1.ResolutionRequest{&taskRequest},
		ConfigMaps: []*corev1.ConfigMap{{
			ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
		}},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, "default", taskRunNamespace)

	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(tr)); controller.IsPermanentError(err) {
		t.Fatalf("reconcile returned a permanent error: %v", err)
	}
	got, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(taskRunNamespace).Get(testAssets.Ctx, tr.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status.ResolvedTaskNamespace != taskNamespace {
		t.Fatalf("resolved task namespace = %q, want %q", got.Status.ResolvedTaskNamespace, taskNamespace)
	}
	if got.Status.TaskSpec == nil || len(got.Status.TaskSpec.Steps) != 1 {
		t.Fatalf("resolved TaskSpec steps = %#v, want one step", got.Status.TaskSpec)
	}
	if got.Status.TaskSpec.Steps[0].Image != "busybox" {
		t.Fatalf("resolved StepAction image = %q, want %q", got.Status.TaskSpec.Steps[0].Image, "busybox")
	}
}

func TestReconcile_RemoteStepAction_Error(t *testing.T) {
	namespace := "foo"
	trName := "test-task-run-success"
	trs := []*v1.TaskRun{parse.MustParseV1TaskRun(t, `
metadata:
  name: test-task-run-success
  namespace: foo
spec:
  taskSpec:
    steps:
      - ref:
          resolver: bar
`)}

	stepAction := parse.MustParseV1beta1StepAction(t, `
metadata:
  name: stepAction
  namespace: foo
spec:
  image: myImage
  command: ["ls"]
`)

	stepActionBytes, err := yaml.Marshal(stepAction)
	if err != nil {
		t.Fatal("failed to marshal StepAction", err)
	}
	stepActionReq := getResolvedResolutionRequest(t, "bar", stepActionBytes, namespace, trName)

	task := parse.MustParseV1Task(t, `
metadata:
  name: test-task
  namespace: foo
spec:
  steps:
  - image: busybox
    script: echo hello
`)
	taskBytes, err := yaml.Marshal(task)
	if err != nil {
		t.Fatal("failed to marshal task", err)
	}
	taskReq := getResolvedResolutionRequest(t, "bar", taskBytes, namespace, trName)

	tcs := []struct {
		name              string
		webhookErr        error
		resolutionRequest *resolutionv1beta1.ResolutionRequest
		wantPermanentErr  bool
		wantFailed        bool
	}{{
		name:              "resource not a StepAction",
		resolutionRequest: &taskReq,
		wantPermanentErr:  true,
		wantFailed:        true,
	}, {
		name:             "resolution in progress",
		wantPermanentErr: false,
		wantFailed:       false,
	}, {
		name:              "webhook validation fails: invalid object",
		webhookErr:        apierrors.NewBadRequest("bad request"),
		resolutionRequest: &stepActionReq,
		wantPermanentErr:  true,
		wantFailed:        true,
	}, {
		name:              "webhook validation fails with permanent error",
		webhookErr:        apierrors.NewInvalid(schema.GroupKind{Group: "tekton.dev/v1", Kind: "TaskRun"}, "taskrun", field.ErrorList{}),
		resolutionRequest: &stepActionReq,
		wantPermanentErr:  true,
		wantFailed:        true,
	}, {
		name:              "webhook validation fails: retryable",
		webhookErr:        apierrors.NewTimeoutError("timeout", 5),
		resolutionRequest: &stepActionReq,
		wantPermanentErr:  false,
		wantFailed:        false,
	}, {
		name:              "resolution in progress",
		resolutionRequest: nil,
		wantPermanentErr:  false,
		wantFailed:        false,
	}}
	for _, tc := range tcs {
		d := test.Data{
			TaskRuns: trs,
			ConfigMaps: []*corev1.ConfigMap{
				{
					ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
				},
			},
		}
		if tc.resolutionRequest != nil {
			d.ResolutionRequests = append(d.ResolutionRequests, tc.resolutionRequest)
		}
		testAssets, cancel := getTaskRunController(t, d)
		defer cancel()
		c := testAssets.Controller
		clients := testAssets.Clients
		// Create an error when the Pipeline client attempts to create StepActions
		clients.Pipeline.PrependReactor("create", "stepactions", func(action ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, tc.webhookErr
		})
		err = c.Reconciler.Reconcile(testAssets.Ctx, fmt.Sprintf("%s/%s", namespace, trName))
		if tc.wantPermanentErr != controller.IsPermanentError(err) {
			t.Errorf("expected permanent error: %t but got %s", tc.wantPermanentErr, err)
		}
		reconciledRun, err := clients.Pipeline.TektonV1().TaskRuns(namespace).Get(testAssets.Ctx, trName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("Somehow had error getting reconciled run out of fake client: %s", err)
		}
		if !tc.wantFailed && reconciledRun.Status.GetCondition(apis.ConditionSucceeded).IsFalse() {
			t.Errorf("Expected TaskRun to not be failed but has condition status false")
		}
	}
}

func TestReconcileTaskRunWithPermanentError(t *testing.T) {
	noTaskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: notaskrun
  namespace: foo
spec:
  taskRef:
    name: notask
status:
  conditions:
  - message: 'error when listing tasks for taskRun taskrun-failure: tasks.tekton.dev
      "notask" not found'
    reason: TaskRunResolutionFailed
    status: "False"
    type: Succeeded
  startTime: "2022-01-01T00:00:00Z"
`)

	taskRuns := []*v1.TaskRun{noTaskRun}
	d := test.Data{
		TaskRuns: taskRuns,
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	c := testAssets.Controller
	clients := testAssets.Clients
	reconcileErr := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(noTaskRun))

	// When a TaskRun was rejected with a permanent error, reconciler must stop and forget about the run
	// Such TaskRun enters Reconciler and from within the isDone block, marks the run success so that
	// reconciler does not keep trying to reconcile
	if reconcileErr != nil {
		t.Fatalf("Expected to see no error when reconciling TaskRun with Permanent Error but was not none")
	}

	// Check actions
	actions := clients.Kube.Actions()
	if len(actions) != 2 || !actions[0].Matches("list", "configmaps") || !actions[1].Matches("watch", "configmaps") {
		t.Errorf("expected 3 actions (list configmaps, and watch configmaps) created by the reconciler,"+
			" got %d. Actions: %#v", len(actions), actions)
	}

	newTr, err := clients.Pipeline.TektonV1().TaskRuns(noTaskRun.Namespace).Get(t.Context(), noTaskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected TaskRun %s to exist but instead got error when getting it: %v", noTaskRun.Name, err)
	}

	// Since the TaskRun is invalid, the status should say it has failed
	condition := newTr.Status.GetCondition(apis.ConditionSucceeded)
	if condition == nil || condition.Status != corev1.ConditionFalse {
		t.Errorf("Expected invalid TaskRun to have failed status, but had %v", condition)
	}
	if condition != nil && condition.Reason != podconvert.ReasonFailedResolution {
		t.Errorf("Expected failure to be because of reason %q but was %s", podconvert.ReasonFailedResolution, condition.Reason)
	}
}

func TestReconcilePodFetchError(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-success
  namespace: foo
spec:
  taskRef:
    name: test-task
status:
  podName: will-not-be-found
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	c := testAssets.Controller
	clients := testAssets.Clients

	clients.Kube.PrependReactor("get", "pods", func(action ktesting.Action) (handled bool, ret runtime.Object, err error) {
		return true, nil, errors.New("induce failure fetching pods")
	})

	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Fatal("expected error when reconciling a Task for which we couldn't get the corresponding Pod but got nil")
	}
}

func makePod(taskRun *v1.TaskRun, task *v1.Task) (*corev1.Pod, error) {
	// TODO(jasonhall): This avoids a circular dependency where
	// getTaskRunController takes a test.Data which must be populated with
	// a pod created from MakePod which requires a (fake) Kube client. When
	// we remove Build entirely from this controller, we should simply
	// specify the Pod we want to exist directly, and not call MakePod from
	// the build. This will break the cycle and allow us to simply use
	// clients normally.
	kubeclient := fakekubeclientset.NewSimpleClientset(&corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default",
			Namespace: taskRun.Namespace,
		},
	})

	entrypointCache, err := podconvert.NewEntrypointCache(kubeclient)
	if err != nil {
		return nil, err
	}

	builder := podconvert.Builder{
		Images:          images,
		KubeClient:      kubeclient,
		EntrypointCache: entrypointCache,
	}
	return builder.Build(context.Background(), taskRun, task.Spec)
}

func TestReconcilePodUpdateStatus(t *testing.T) {
	const taskLabel = "test-task"
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-success
  namespace: foo
spec:
  taskRef:
    name: test-task
status:
  podName: test-taskrun-run-success-pod
`)

	pod, err := makePod(taskRun, simpleTask)
	if err != nil {
		t.Fatalf("MakePod: %v", err)
	}
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
		Pods:     []*corev1.Pod{pod},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	c := testAssets.Controller
	clients := testAssets.Clients

	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Error("Wanted a wrapped requeue error, but got nil.")
	} else if ok, _ := controller.IsRequeueKey(err); !ok {
		t.Fatalf("Unexpected error when Reconcile() : %v", err)
	}
	newTr, err := clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected TaskRun %s to exist but instead got error when getting it: %v", taskRun.Name, err)
	}
	if d := cmp.Diff(&apis.Condition{
		Type:    apis.ConditionSucceeded,
		Status:  corev1.ConditionUnknown,
		Reason:  v1.TaskRunReasonRunning.String(),
		Message: "Not all Steps in the Task have finished executing",
	}, newTr.Status.GetCondition(apis.ConditionSucceeded), ignoreLastTransitionTime); d != "" {
		t.Fatalf("Did not get expected condition %s", diff.PrintWantGot(d))
	}

	trLabel, ok := newTr.ObjectMeta.Labels[pipeline.TaskLabelKey]
	if !ok {
		t.Errorf("Labels were not added to task run")
	}
	if ld := cmp.Diff(taskLabel, trLabel); ld != "" {
		t.Errorf("Did not get expected label %s", diff.PrintWantGot(ld))
	}

	// update pod status and trigger reconcile : build is completed
	pod.Status = corev1.PodStatus{
		Phase: corev1.PodSucceeded,
	}
	if _, err := clients.Kube.CoreV1().Pods(taskRun.Namespace).UpdateStatus(testAssets.Ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Errorf("Unexpected error while updating build: %v", err)
	}

	// Before calling Reconcile again, we need to ensure that the informer's
	// lister cache is update to reflect the result of the previous Reconcile.
	testAssets.Informers.TaskRun.Informer().GetIndexer().Add(newTr)

	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Error("Wanted a wrapped requeue error, but got nil.")
	} else if ok, _ := controller.IsRequeueKey(err); !ok {
		t.Fatalf("Unexpected error when Reconcile(): %v", err)
	}

	newTr, err = clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Unexpected error fetching taskrun: %v", err)
	}
	if d := cmp.Diff(&apis.Condition{
		Type:    apis.ConditionSucceeded,
		Status:  corev1.ConditionTrue,
		Reason:  v1.TaskRunReasonSuccessful.String(),
		Message: "All Steps have completed executing",
	}, newTr.Status.GetCondition(apis.ConditionSucceeded), ignoreLastTransitionTime); d != "" {
		t.Errorf("Did not get expected condition %s", diff.PrintWantGot(d))
	}

	wantEvents := []string{
		"Normal Started ",
		"Normal Running Not all Steps",
		"Normal Succeeded",
	}
	err = k8sevent.CheckEventsOrdered(t, testAssets.Recorder.Events, "test-reconcile-pod-updateStatus", wantEvents)
	if !(err == nil) {
		t.Error(err.Error())
	}
}

func TestReconcileOnCompletedTaskRun(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-success
  namespace: foo
spec:
  taskRef:
    name: test-task
status:
  conditions:
  - message: Build succeeded
    reason: Build succeeded
    status: "True"
    type: Succeeded
  startTime: "2021-12-31T23:59:45Z"
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{
			taskRun,
		},
		Tasks: []*v1.Task{simpleTask},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	c := testAssets.Controller
	clients := testAssets.Clients

	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err != nil {
		t.Fatalf("Unexpected error when reconciling completed TaskRun : %v", err)
	}
	newTr, err := clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected completed TaskRun %s to exist but instead got error when getting it: %v", taskRun.Name, err)
	}
	if d := cmp.Diff(taskRun.Status.GetCondition(apis.ConditionSucceeded), newTr.Status.GetCondition(apis.ConditionSucceeded), ignoreLastTransitionTime); d != "" {
		t.Fatalf("Did not get expected condition %s", diff.PrintWantGot(d))
	}
}

func TestReconcileOnCancelledTaskRun(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-cancelled
  namespace: foo
spec:
  status: TaskRunCancelled
  statusMessage: "Test cancellation message."
  taskRef:
    name: test-task
status:
  conditions:
  - status: Unknown
    type: Succeeded
  podName: test-taskrun-run-cancelled-pod
`)
	pod, err := makePod(taskRun, simpleTask)
	if err != nil {
		t.Fatalf("MakePod: %v", err)
	}
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
		Pods:     []*corev1.Pod{pod},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	c := testAssets.Controller
	clients := testAssets.Clients

	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err != nil {
		t.Fatalf("Unexpected error when reconciling completed TaskRun : %v", err)
	}
	newTr, err := clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected completed TaskRun %s to exist but instead got error when getting it: %v", taskRun.Name, err)
	}

	expectedStatus := &apis.Condition{
		Type:    apis.ConditionSucceeded,
		Status:  corev1.ConditionFalse,
		Reason:  "TaskRunCancelled",
		Message: `TaskRun "test-taskrun-run-cancelled" was cancelled. Test cancellation message.`,
	}
	if d := cmp.Diff(expectedStatus, newTr.Status.GetCondition(apis.ConditionSucceeded), ignoreLastTransitionTime); d != "" {
		t.Fatalf("Did not get expected condition %s", diff.PrintWantGot(d))
	}

	wantEvents := []string{
		"Normal Started",
		"Warning Failed TaskRun \"test-taskrun-run-cancelled\" was cancelled",
	}
	err = k8sevent.CheckEventsOrdered(t, testAssets.Recorder.Events, "test-reconcile-on-cancelled-taskrun", wantEvents)
	if !(err == nil) {
		t.Error(err.Error())
	}

	// reconcile the completed TaskRun again without the pod as that was deleted
	d = test.Data{
		TaskRuns: []*v1.TaskRun{newTr},
		Tasks:    []*v1.Task{simpleTask},
	}

	testAssets, cancel = getTaskRunController(t, d)
	defer cancel()
	c = testAssets.Controller

	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(newTr)); err != nil {
		t.Fatalf("Unexpected error when reconciling completed TaskRun : %v", err)
	}
}

func TestReconcileOnCancelledTaskRunPreservesPreviousCondition(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-quota-then-cancelled
  namespace: foo
spec:
  status: TaskRunCancelled
  statusMessage: "TaskRun cancelled as the PipelineRun it belongs to has timed out."
  taskRef:
    name: test-task
status:
  conditions:
  - status: Unknown
    type: Succeeded
    reason: ExceededResourceQuota
    message: 'TaskRun Pod exceeded available resources: pods "test-pod" is forbidden: exceeded quota'
  podName: test-taskrun-quota-then-cancelled-pod
`)
	pod, err := makePod(taskRun, simpleTask)
	if err != nil {
		t.Fatalf("MakePod: %v", err)
	}
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
		Pods:     []*corev1.Pod{pod},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	c := testAssets.Controller
	clients := testAssets.Clients

	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err != nil {
		t.Fatalf("Unexpected error when reconciling completed TaskRun : %v", err)
	}
	newTr, err := clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected completed TaskRun %s to exist but instead got error when getting it: %v", taskRun.Name, err)
	}

	cond := newTr.Status.GetCondition(apis.ConditionSucceeded)
	if cond == nil {
		t.Fatal("Expected Succeeded condition to be set")
	}
	if cond.Status != corev1.ConditionFalse {
		t.Errorf("Expected condition status False, got %s", cond.Status)
	}
	if cond.Reason != v1.TaskRunReasonCancelled.String() {
		t.Errorf("Expected reason %s, got %s", v1.TaskRunReasonCancelled.String(), cond.Reason)
	}
	if !strings.Contains(cond.Message, "ExceededResourceQuota") {
		t.Errorf("Expected condition message to contain previous reason ExceededResourceQuota, got: %s", cond.Message)
	}
	if !strings.Contains(cond.Message, "exceeded quota") {
		t.Errorf("Expected condition message to contain previous message about exceeded quota, got: %s", cond.Message)
	}
	if !strings.Contains(cond.Message, "TaskRun cancelled as the PipelineRun it belongs to has timed out.") {
		t.Errorf("Expected condition message to contain the cancellation reason, got: %s", cond.Message)
	}
}

func TestReconcileOnTimedOutTaskRunPreservesPreviousCondition(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-quota-then-timedout
  namespace: foo
spec:
  taskRef:
    name: test-task
  timeout: 10s
status:
  conditions:
  - status: Unknown
    type: Succeeded
    reason: ExceededResourceQuota
    message: 'TaskRun Pod exceeded available resources: pods "test-pod" is forbidden: exceeded quota'
  startTime: "2021-12-31T23:59:45Z"
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	c := testAssets.Controller
	clients := testAssets.Clients

	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err != nil {
		t.Fatalf("Unexpected error when reconciling timed out TaskRun : %v", err)
	}
	newTr, err := clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected timed out TaskRun %s to exist but instead got error when getting it: %v", taskRun.Name, err)
	}

	cond := newTr.Status.GetCondition(apis.ConditionSucceeded)
	if cond == nil {
		t.Fatal("Expected Succeeded condition to be set")
	}
	if cond.Status != corev1.ConditionFalse {
		t.Errorf("Expected condition status False, got %s", cond.Status)
	}
	if cond.Reason != v1.TaskRunReasonTimedOut.String() {
		t.Errorf("Expected reason %s, got %s", v1.TaskRunReasonTimedOut.String(), cond.Reason)
	}
	if !strings.Contains(cond.Message, "failed to finish within") {
		t.Errorf("Expected condition message to contain timeout message, got: %s", cond.Message)
	}
	if !strings.Contains(cond.Message, "ExceededResourceQuota") {
		t.Errorf("Expected condition message to contain previous reason ExceededResourceQuota, got: %s", cond.Message)
	}
	if !strings.Contains(cond.Message, "exceeded quota") {
		t.Errorf("Expected condition message to contain previous message about exceeded quota, got: %s", cond.Message)
	}
}

func TestReconcileOnTimedOutTaskRun(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-timedout
  namespace: foo
spec:
  status: TaskRunCancelled
  statusMessage: TaskRun cancelled as pipeline has been cancelled.
  taskRef:
    name: test-task
status:
  conditions:
  - status: Unknown
    type: Succeeded
  podName: test-taskrun-run-timedout-pod
`)
	pod, err := makePod(taskRun, simpleTask)
	if err != nil {
		t.Fatalf("MakePod: %v", err)
	}
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
		Pods:     []*corev1.Pod{pod},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	c := testAssets.Controller
	clients := testAssets.Clients

	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err != nil {
		t.Fatalf("Unexpected error when reconciling completed TaskRun : %v", err)
	}
	newTr, err := clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected completed TaskRun %s to exist but instead got error when getting it: %v", taskRun.Name, err)
	}

	expectedStatus := &apis.Condition{
		Type:    apis.ConditionSucceeded,
		Status:  corev1.ConditionFalse,
		Reason:  v1.TaskRunReasonCancelled.String(),
		Message: `TaskRun "test-taskrun-run-timedout" was cancelled. TaskRun cancelled as pipeline has been cancelled.`,
	}
	if d := cmp.Diff(expectedStatus, newTr.Status.GetCondition(apis.ConditionSucceeded), ignoreLastTransitionTime); d != "" {
		t.Fatalf("Did not get expected condition %s", diff.PrintWantGot(d))
	}

	wantEvents := []string{
		"Normal Started",
		"Warning Failed TaskRun \"test-taskrun-run-timedout\" was cancelled. TaskRun cancelled as pipeline has been cancelled.",
	}
	err = k8sevent.CheckEventsOrdered(t, testAssets.Recorder.Events, "test-reconcile-on-timedout-taskrun", wantEvents)
	if !(err == nil) {
		t.Error(err.Error())
	}

	// reconcile the completed TaskRun again without the pod as that was deleted
	d = test.Data{
		TaskRuns: []*v1.TaskRun{newTr},
		Tasks:    []*v1.Task{simpleTask},
	}

	testAssets, cancel = getTaskRunController(t, d)
	defer cancel()
	c = testAssets.Controller

	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(newTr)); err != nil {
		t.Fatalf("Unexpected error when reconciling completed TaskRun : %v", err)
	}
}

func TestReconcilePodFailures(t *testing.T) {
	var stepNumber int8
	for _, tc := range []struct {
		desc                    string
		reason                  string
		message                 string
		failure                 string // "step" or "sidecar"
		imagePullBackOffTimeout string
		podNotFound             bool
		usePodRTSCondition      bool // use "PodReadyToStartContainers"(1.29) or corev1.PodInitialized to start timeout
	}{{
		desc:    "image pull failed sidecar",
		reason:  "ImagePullBackOff",
		message: "Back-off pulling image \"whatever\"",
		failure: "sidecar",
	}, {
		desc:    "invalid image sidecar",
		reason:  "InvalidImageName",
		message: "Invalid image \"whatever\"",
		failure: "sidecar",
	}, {
		desc:    "image pull failed step",
		reason:  "ImagePullBackOff",
		message: "Back-off pulling image \"whatever\"",
		failure: "step",
	}, {
		desc:    "invalid image step",
		reason:  "InvalidImageName",
		message: "Invalid image \"whatever\"",
		failure: "step",
	}, {
		desc:                    "image pull failure for the sidecar with non-zero imagePullBackOff timeout",
		reason:                  "ImagePullBackOff",
		message:                 "Back-off pulling image \"whatever\"",
		failure:                 "sidecar",
		imagePullBackOffTimeout: "5s",
	}, {
		desc:                    "image pull failure for the sidecar with non-zero imagePullBackOff timeout and no pod - using PodInitialized",
		reason:                  "ImagePullBackOff",
		message:                 "pods \"pod-1\" not found",
		failure:                 "sidecar",
		imagePullBackOffTimeout: "5m",
		podNotFound:             true,
		usePodRTSCondition:      false,
	}, {
		desc:                    "image pull failure for the sidecar with non-zero imagePullBackOff timeout and no pod - using PodReadyToStartContainer",
		reason:                  "ImagePullBackOff",
		message:                 "pods \"pod-1\" not found",
		failure:                 "sidecar",
		imagePullBackOffTimeout: "5m",
		podNotFound:             true,
		usePodRTSCondition:      true,
	}, {
		desc:                    "invalid image sidecar with non-zero imagePullBackOff timeout",
		reason:                  "InvalidImageName",
		message:                 "Invalid image \"whatever\"",
		failure:                 "sidecar",
		imagePullBackOffTimeout: "5h",
	}, {
		desc:                    "image pull failure for the step with non-zero imagePullBackOff timeout",
		reason:                  "ImagePullBackOff",
		message:                 "Back-off pulling image \"whatever\"",
		failure:                 "step",
		imagePullBackOffTimeout: "5s",
	}, {
		desc:                    "image pull failure for the step with non-zero imagePullBackOff timeout and no pod",
		reason:                  "ImagePullBackOff",
		message:                 "pods \"pod-1\" not found",
		failure:                 "step",
		imagePullBackOffTimeout: "5m",
		podNotFound:             true,
	}, {
		desc:                    "invalid image step with non-zero imagePullBackOff timeout",
		reason:                  "InvalidImageName",
		message:                 "Invalid image \"whatever\"",
		failure:                 "step",
		imagePullBackOffTimeout: "5h",
	}} {
		t.Run(tc.desc, func(t *testing.T) {
			taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-imagepull-fail
  namespace: foo
spec:
  taskSpec:
    sidecars:
    - image: docker.io/library/ubuntu:24.04
    - image: whatever
    steps:
    - image: alpine
status:
  podName: "pod-1"
  sidecars:
  - container: step-unnamed-0
    name: unnamed-0
    running:
      startedAt: "2022-06-09T10:13:41Z"
  - container: step-unnamed-1
    name: unnamed-1
    imageID: whatever
  steps:
  - container: step-unnamed-2
    name: unnamed-2
    imageID: whatever
  taskSpec:
    sidecars:
    - image: ubuntu
    - image: whatever
    steps:
    - image: alpine
`)
			startTime, _ := time.Parse(time.RFC3339, "2022-06-09T10:13:41Z")
			if tc.failure == "step" {
				taskRun.Status.Steps[0].Waiting = &corev1.ContainerStateWaiting{
					Message: tc.message,
					Reason:  tc.reason,
				}
				taskRun.Status.Sidecars[1].Running = &corev1.ContainerStateRunning{
					StartedAt: metav1.NewTime(startTime),
				}
				stepNumber = 2
			} else {
				taskRun.Status.Sidecars[1].Waiting = &corev1.ContainerStateWaiting{
					Message: tc.message,
					Reason:  tc.reason,
				}
				taskRun.Status.Steps[0].Running = &corev1.ContainerStateRunning{
					StartedAt: metav1.NewTime(startTime),
				}
				stepNumber = 1
			}

			expectedStatus := &apis.Condition{
				Type:    apis.ConditionSucceeded,
				Status:  corev1.ConditionFalse,
				Reason:  "TaskRunImagePullFailed",
				Message: fmt.Sprintf(`the %s "unnamed-%d" in TaskRun "test-imagepull-fail" failed to pull the image "whatever". The pod errored with the message: "%s."`, tc.failure, stepNumber, tc.message),
			}

			wantEvents := []string{
				"Normal Started ",
				fmt.Sprintf(`Warning Failed the %s "unnamed-%d" in TaskRun "test-imagepull-fail" failed to pull the image "whatever". The pod errored with the message: "%s.`, tc.failure, stepNumber, tc.message),
			}

			d := test.Data{
				TaskRuns: []*v1.TaskRun{taskRun},
			}
			var timeout time.Duration
			if tc.imagePullBackOffTimeout != "" {
				timeout, _ = time.ParseDuration(tc.imagePullBackOffTimeout)
				if timeout.Seconds() != 0 {
					d.ConfigMaps = []*corev1.ConfigMap{
						{
							ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
							Data: map[string]string{
								"default-imagepullbackoff-timeout": tc.imagePullBackOffTimeout,
							},
						},
					}
				}
			}
			if !tc.podNotFound {
				timeoutCondition := corev1.PodConditionType("PodReadyToStartContainers")
				if !tc.usePodRTSCondition {
					timeoutCondition = corev1.PodInitialized
				}
				d.Pods = []*corev1.Pod{{
					ObjectMeta: metav1.ObjectMeta{Name: "pod-1", Namespace: "foo"},
					Status: corev1.PodStatus{
						Conditions: []corev1.PodCondition{{
							Type:               timeoutCondition,
							LastTransitionTime: metav1.Time{Time: time.Now()},
						}},
					},
				}}
			}
			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			c := testAssets.Controller
			clients := testAssets.Clients

			// for a step or a sidecar, controller must continue and retry podCreation with non-zero imagePullBackOff timeout
			if tc.reason == "ImagePullBackOff" && timeout.Seconds() != 0 && !tc.podNotFound {
				err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun))
				if err == nil {
					t.Errorf("expected error when reconciling completed TaskRun : %v", err)
				}
				if isRequeueError, requeueDuration := controller.IsRequeueKey(err); !isRequeueError {
					t.Errorf("Expected requeue error, but got: %s", err.Error())
				} else if requeueDuration < 0 {
					t.Errorf("Expected a positive requeue duration but got %s", requeueDuration.String())
				}
				_, err = clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
				if err != nil {
					t.Errorf("Expected completed TaskRun %s to exist but instead got error when getting it: %v", taskRun.Name, err)
				}
			} else {
				if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err != nil {
					t.Fatalf("Unexpected error when reconciling completed TaskRun : %v", err)
				}
				newTr, err := clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("Expected completed TaskRun %s to exist but instead got error when getting it: %v", taskRun.Name, err)
				}
				// the error message includes the error if the pod is not found
				if tc.podNotFound {
					expectedStatus.Message = fmt.Sprintf(`the %s "unnamed-%d" in TaskRun "test-imagepull-fail" failed to pull the image "whatever". Failed to get pod with error: "%s."`, tc.failure, stepNumber, tc.message)
					wantEvents[1] = fmt.Sprintf(`Warning Failed the %s "unnamed-%d" in TaskRun "test-imagepull-fail" failed to pull the image "whatever". Failed to get pod with error: "%s.`, tc.failure, stepNumber, tc.message)
				}
				condition := newTr.Status.GetCondition(apis.ConditionSucceeded)
				if d := cmp.Diff(expectedStatus, condition, ignoreLastTransitionTime); d != "" {
					t.Fatalf("Did not get expected condition %s", diff.PrintWantGot(d))
				}
				err = k8sevent.CheckEventsOrdered(t, testAssets.Recorder.Events, taskRun.Name, wantEvents)
				if err != nil {
					t.Error(err.Error())
				}
			}
		})
	}
}

func TestReconcileContainerFailures(t *testing.T) {
	testCases := []struct {
		name           string
		reason         string
		message        string
		containerType  string
		expectedReason v1.TaskRunReason
	}{{
		name:           "CreateContainerConfigError for step - missing configmap",
		reason:         "CreateContainerConfigError",
		message:        "configmap \"config-for-testing\" not found",
		containerType:  "step",
		expectedReason: "CreateContainerConfigError",
	}, {
		name:           "CreateContainerConfigError for sidecar - missing secret",
		reason:         "CreateContainerConfigError",
		message:        "secret \"secret-for-testing\" not found",
		containerType:  "sidecar",
		expectedReason: "CreateContainerConfigError",
	}, {
		name:           "CreateContainerError for step",
		reason:         "CreateContainerError",
		message:        "failed to create container",
		containerType:  "step",
		expectedReason: "PodCreationFailed",
	}, {
		name:           "CreateContainerError for sidecar",
		reason:         "CreateContainerError",
		message:        "failed to create container",
		containerType:  "sidecar",
		expectedReason: "PodCreationFailed",
	}, {
		name:           "InvalidImageName for step",
		reason:         "InvalidImageName",
		message:        "invalid image reference",
		containerType:  "step",
		expectedReason: "TaskRunImagePullFailed",
	}, {
		name:           "InvalidImageName for sidecar",
		reason:         "InvalidImageName",
		message:        "invalid image reference",
		containerType:  "sidecar",
		expectedReason: "TaskRunImagePullFailed",
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-container-failure
  namespace: foo
spec:
  taskSpec:
    sidecars:
    - image: busybox
    steps:
    - image: alpine
status:
  podName: "test-pod"
  sidecars:
  - container: sidecar-busybox
    name: busybox
    imageID: docker.io/library/busybox:latest
  steps:
  - container: step-alpine
    name: alpine
    imageID: docker.io/library/alpine:latest
`)

			// Set the waiting state based on container type
			if tc.containerType == "step" {
				taskRun.Status.Steps[0].Waiting = &corev1.ContainerStateWaiting{
					Reason:  tc.reason,
					Message: tc.message,
				}
			} else {
				taskRun.Status.Sidecars[0].Waiting = &corev1.ContainerStateWaiting{
					Reason:  tc.reason,
					Message: tc.message,
				}
			}

			d := test.Data{
				TaskRuns: []*v1.TaskRun{taskRun},
			}

			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()

			// Reconcile the TaskRun
			if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err != nil {
				t.Fatalf("Unexpected error reconciling TaskRun: %v", err)
			}

			// Verify the TaskRun failed with the expected reason
			reconciledTr, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(
				testAssets.Ctx, taskRun.Name, metav1.GetOptions{},
			)
			if err != nil {
				t.Fatalf("Failed to get reconciled TaskRun: %v", err)
			}

			condition := reconciledTr.Status.GetCondition(apis.ConditionSucceeded)
			if condition == nil {
				t.Fatal("TaskRun should have a Succeeded condition")
			}

			if condition.Status != corev1.ConditionFalse {
				t.Errorf("Expected TaskRun to fail, but status is: %v", condition.Status)
			}

			if condition.Reason != string(tc.expectedReason) {
				t.Errorf("Expected reason %q, got %q", tc.expectedReason, condition.Reason)
			}

			if !strings.Contains(condition.Message, tc.message) {
				t.Errorf("Expected message to contain %q, got: %q", tc.message, condition.Message)
			}

			if !strings.Contains(condition.Message, tc.containerType) {
				t.Errorf("Expected message to mention container type %q, got: %q", tc.containerType, condition.Message)
			}
		})
	}
}

func TestReconcileCreateContainerErrorTimeout(t *testing.T) {
	testCases := []struct {
		name           string
		reason         string
		message        string
		timeout        string
		podAge         time.Duration
		expectFailure  bool
		expectedReason v1.TaskRunReason
	}{{
		name:          "CreateContainerConfigError context deadline exceeded within timeout",
		reason:        "CreateContainerConfigError",
		message:       "context deadline exceeded",
		timeout:       "5m",
		podAge:        1 * time.Minute,
		expectFailure: false,
	}, {
		name:           "CreateContainerConfigError context deadline exceeded timeout exceeded",
		reason:         "CreateContainerConfigError",
		message:        "context deadline exceeded",
		timeout:        "5m",
		podAge:         10 * time.Minute,
		expectFailure:  true,
		expectedReason: "CreateContainerConfigError",
	}, {
		name:          "CreateContainerError context deadline exceeded within timeout",
		reason:        "CreateContainerError",
		message:       "context deadline exceeded",
		timeout:       "5m",
		podAge:        1 * time.Minute,
		expectFailure: false,
	}, {
		name:           "CreateContainerError context deadline exceeded timeout exceeded",
		reason:         "CreateContainerError",
		message:        "context deadline exceeded",
		timeout:        "5m",
		podAge:         10 * time.Minute,
		expectFailure:  true,
		expectedReason: "PodCreationFailed",
	}, {
		name:           "CreateContainerConfigError context deadline exceeded timeout disabled",
		reason:         "CreateContainerConfigError",
		message:        "context deadline exceeded",
		timeout:        "",
		expectFailure:  true,
		expectedReason: "CreateContainerConfigError",
	}, {
		name:           "CreateContainerConfigError non-timeout message with timeout configured",
		reason:         "CreateContainerConfigError",
		message:        "configmap \"config-for-testing\" not found",
		timeout:        "5m",
		podAge:         1 * time.Minute,
		expectFailure:  true,
		expectedReason: "CreateContainerConfigError",
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-create-container-error
  namespace: foo
spec:
  taskSpec:
    steps:
    - image: alpine
status:
  podName: "test-pod"
  steps:
  - container: step-alpine
    name: alpine
    imageID: docker.io/library/alpine:latest
`)
			taskRun.Status.Steps[0].Waiting = &corev1.ContainerStateWaiting{
				Reason:  tc.reason,
				Message: tc.message,
			}

			d := test.Data{
				TaskRuns: []*v1.TaskRun{taskRun},
			}

			if tc.timeout != "" {
				d.ConfigMaps = []*corev1.ConfigMap{
					{
						ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
						Data: map[string]string{
							"default-create-container-error-timeout": tc.timeout,
						},
					},
				}
			}

			d.Pods = []*corev1.Pod{{
				ObjectMeta: metav1.ObjectMeta{Name: "test-pod", Namespace: "foo"},
				Status: corev1.PodStatus{
					Conditions: []corev1.PodCondition{{
						Type:               corev1.PodInitialized,
						LastTransitionTime: metav1.Time{Time: now.Add(-tc.podAge)},
					}},
				},
			}}

			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()

			if tc.expectFailure {
				if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err != nil {
					t.Fatalf("Unexpected error reconciling TaskRun: %v", err)
				}

				reconciledTr, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(
					testAssets.Ctx, taskRun.Name, metav1.GetOptions{},
				)
				if err != nil {
					t.Fatalf("Failed to get reconciled TaskRun: %v", err)
				}

				condition := reconciledTr.Status.GetCondition(apis.ConditionSucceeded)
				if condition == nil {
					t.Fatal("TaskRun should have a Succeeded condition")
				}
				if condition.Status != corev1.ConditionFalse {
					t.Errorf("Expected TaskRun to fail, but status is: %v", condition.Status)
				}
				if condition.Reason != string(tc.expectedReason) {
					t.Errorf("Expected reason %q, got %q", tc.expectedReason, condition.Reason)
				}
			} else {
				err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun))
				if err == nil {
					t.Errorf("expected requeue error when reconciling TaskRun with transient container error")
				} else if isRequeueError, requeueDuration := controller.IsRequeueKey(err); !isRequeueError {
					t.Errorf("Expected requeue error, but got: %s", err.Error())
				} else if requeueDuration < 0 {
					t.Errorf("Expected a positive requeue duration but got %s", requeueDuration.String())
				}
				reconciledTr, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(
					testAssets.Ctx, taskRun.Name, metav1.GetOptions{},
				)
				if err != nil {
					t.Fatalf("Failed to get reconciled TaskRun: %v", err)
				}
				condition := reconciledTr.Status.GetCondition(apis.ConditionSucceeded)
				if condition != nil && condition.Status == corev1.ConditionFalse {
					t.Errorf("Expected TaskRun to NOT be failed during grace period, but got: %v (reason: %s)", condition.Status, condition.Reason)
				}
			}
		})
	}
}

func TestReconcileWithTimeoutDisabled(t *testing.T) {
	type testCase struct {
		name    string
		taskRun *v1.TaskRun
	}

	testcases := []testCase{
		{
			name: "taskrun with timeout",
			taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-timeout
  namespace: foo
spec:
  taskRef:
    name: test-task
  timeout: 10m
status:
  conditions:
  - status: Unknown
    type: Succeeded
`),
		}, {
			name: "taskrun with default timeout",
			taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-default-timeout-60-minutes
  namespace: foo
spec:
  taskRef:
    name: test-task
status:
  conditions:
  - status: Unknown
    type: Succeeded
`),
		}, {
			name: "task run with timeout set to 0 to disable",
			taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-timeout-disabled
  namespace: foo
spec:
  taskRef:
    name: test-task
  timeout: 0s
status:
  conditions:
  - status: Unknown
    type: Succeeded
`),
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			start := metav1.NewTime(time.Now())
			tc.taskRun.Status.StartTime = &start
			pod, err := makePod(tc.taskRun, simpleTask)
			d := test.Data{
				TaskRuns: []*v1.TaskRun{tc.taskRun},
				Tasks:    []*v1.Task{simpleTask},
				Pods:     []*corev1.Pod{pod},
			}
			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			c := testAssets.Controller
			clients := testAssets.Clients

			err = c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tc.taskRun))

			// When timeout is explicitly disabled (set to 0), we should NOT requeue
			// This prevents excessive reconciliation (issue #8495)
			taskTimeout := tc.taskRun.GetTimeout(testAssets.Ctx)
			if taskTimeout == config.NoTimeoutDuration {
				// Timeout is disabled - should not requeue
				if err != nil {
					t.Errorf("expected no error when timeout is disabled, but got: %v", err)
				}
			} else {
				// Timeout is enabled - should requeue
				if err == nil {
					t.Errorf("expected error when timeout is enabled, but got nil")
				}
				if isRequeueError, requeueDuration := controller.IsRequeueKey(err); !isRequeueError {
					t.Errorf("Expected requeue error, but got: %v", err)
				} else if requeueDuration < 0 {
					t.Errorf("Expected a positive requeue duration but got %s", requeueDuration.String())
				}
			}
			_, err = clients.Pipeline.TektonV1().TaskRuns(tc.taskRun.Namespace).Get(testAssets.Ctx, tc.taskRun.Name, metav1.GetOptions{})
			if err != nil {
				t.Errorf("Expected completed TaskRun %s to exist but instead got error when getting it: %v", tc.taskRun.Name, err)
			}
		})
	}
}

func TestReconcileTimeouts(t *testing.T) {
	type testCase struct {
		name           string
		taskRun        *v1.TaskRun
		expectedStatus *apis.Condition
		wantEvents     []string
	}

	testcases := []testCase{
		{
			name: "taskrun with timeout",
			taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-timeout
  namespace: foo
spec:
  taskRef:
    name: test-task
  timeout: 10s
status:
  conditions:
  - status: Unknown
    type: Succeeded
  startTime: "2021-12-31T23:59:45Z"
`),

			expectedStatus: &apis.Condition{
				Type:    apis.ConditionSucceeded,
				Status:  corev1.ConditionFalse,
				Reason:  "TaskRunTimeout",
				Message: `TaskRun "test-taskrun-timeout" failed to finish within "10s"`,
			},
			wantEvents: []string{
				"Warning Failed ",
			},
		}, {
			name: "taskrun with default timeout",
			taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-default-timeout-60-minutes
  namespace: foo
spec:
  taskRef:
    name: test-task
status:
  conditions:
  - status: Unknown
    type: Succeeded
  startTime: "2021-12-31T22:59:00Z"
`),
			expectedStatus: &apis.Condition{
				Type:    apis.ConditionSucceeded,
				Status:  corev1.ConditionFalse,
				Reason:  "TaskRunTimeout",
				Message: `TaskRun "test-taskrun-default-timeout-60-minutes" failed to finish within "1h0m0s"`,
			},
			wantEvents: []string{
				"Warning Failed ",
			},
		}, {
			name: "task run with nil timeout uses default",
			taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-nil-timeout-default-60-minutes
  namespace: foo
spec:
  taskRef:
    name: test-task
  timeout: null
status:
  conditions:
  - status: Unknown
    type: Succeeded
  startTime: "2021-12-31T22:59:00Z"
`),

			expectedStatus: &apis.Condition{
				Type:    apis.ConditionSucceeded,
				Status:  corev1.ConditionFalse,
				Reason:  "TaskRunTimeout",
				Message: `TaskRun "test-taskrun-nil-timeout-default-60-minutes" failed to finish within "1h0m0s"`,
			},
			wantEvents: []string{
				"Warning Failed ",
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			d := test.Data{
				TaskRuns: []*v1.TaskRun{tc.taskRun},
				Tasks:    []*v1.Task{simpleTask},
			}
			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			c := testAssets.Controller
			clients := testAssets.Clients

			if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tc.taskRun)); err != nil {
				t.Fatalf("Unexpected error when reconciling completed TaskRun : %v", err)
			}
			newTr, err := clients.Pipeline.TektonV1().TaskRuns(tc.taskRun.Namespace).Get(testAssets.Ctx, tc.taskRun.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("Expected completed TaskRun %s to exist but instead got error when getting it: %v", tc.taskRun.Name, err)
			}
			condition := newTr.Status.GetCondition(apis.ConditionSucceeded)
			if d := cmp.Diff(tc.expectedStatus, condition, ignoreLastTransitionTime); d != "" {
				t.Fatalf("Did not get expected condition %s", diff.PrintWantGot(d))
			}
			err = k8sevent.CheckEventsOrdered(t, testAssets.Recorder.Events, tc.taskRun.Name, tc.wantEvents)
			if !(err == nil) {
				t.Error(err.Error())
			}
		})
	}
}

func TestPropagatedWorkspaces(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-propagating-workspaces
  namespace: foo
spec:
  taskSpec:
    steps:
    - args:
      - replacedArgs - $(workspaces.tr-workspace.path)
      command:
      - echo
      image: foo
      name: simple-step
  workspaces:
  - emptyDir: {}
    name: tr-workspace
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, "default", taskRun.Namespace)
	c := testAssets.Controller
	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Fatalf("Could not reconcile the taskrun: %v", err)
	}
	getTaskRun, _ := testAssets.Clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})

	want := []v1.WorkspaceDeclaration{{
		Name: "tr-workspace",
	}}
	if c := cmp.Diff(want, getTaskRun.Status.TaskSpec.Workspaces); c != "" {
		t.Errorf("TestPropagatedWorkspaces errored with: %s", diff.PrintWantGot(c))
	}
}

func TestPopulateParamsToWorkspaceBindingsClaimName(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-propagating-params-to-workspace-bindings
  namespace: foo
spec:
  params:
    - name: myClaim
      value: pvc-1
  taskSpec:
    steps:
      - args:
        - ""
        command:
          - echo
        image: foo
        name: simple-step
  workspaces:
    - name: ws-1
      persistentVolumeClaim:
        claimName: $(params.myClaim)
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, "default", taskRun.Namespace)
	c := testAssets.Controller
	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Fatalf("Could not reconcile the taskrun: %v", err)
	}

	pod, _ := testAssets.Clients.Kube.CoreV1().Pods(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name+"-pod", metav1.GetOptions{})

	want := "pvc-1"
	got := ""
	for _, v := range pod.Spec.Volumes {
		if v.PersistentVolumeClaim != nil {
			got = v.PersistentVolumeClaim.ClaimName
			break
		}
	}
	if c := cmp.Diff(want, got); c != "" {
		t.Errorf("TestPopulateParamsToWorkspaceBindings errored with: %s", diff.PrintWantGot(c))
	}
}

func TestPopulateParamsToWorkspaceBindingsSubPath(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-propagating-params-to-workspace-bindings
  namespace: foo
spec:
  params:
    - name: myClaim
      value: pvc-1
    - name: mySubPath
      value: sub-1
  taskSpec:
    steps:
      - args:
        - "$(workspaces.ws-1.volume)/foo"
        command:
          - echo
        image: foo
        name: simple-step
  workspaces:
    - name: ws-1
      persistentVolumeClaim:
        claimName: $(params.myClaim)
      subPath: $(params.mySubPath)
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, "default", taskRun.Namespace)
	c := testAssets.Controller
	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Fatalf("Could not reconcile the taskrun: %v", err)
	}

	pod, _ := testAssets.Clients.Kube.CoreV1().Pods(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name+"-pod", metav1.GetOptions{})

	want := "sub-1"
	got := ""
	for _, container := range pod.Spec.Containers {
		for _, mount := range container.VolumeMounts {
			if mount.SubPath != "" {
				got = mount.SubPath
				break
			}
		}
	}

	if c := cmp.Diff(want, got); c != "" {
		t.Errorf("TestPopulateParamsToWorkspaceBindingsSubPath errored with: %s", diff.PrintWantGot(c))
	}
}

func TestPopulateParamsToWorkspaceBindingsConfigMapName(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-propagating-params-to-workspace-bindings
  namespace: foo
spec:
  params:
    - name: myConfig
      value: config-1
  taskSpec:
    steps:
      - args:
        - ""
        command:
          - echo
        image: foo
        name: simple-step
  workspaces:
    - name: ws-1
      configMap:
        name: $(params.myConfig)
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, "default", taskRun.Namespace)
	c := testAssets.Controller
	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Fatalf("Could not reconcile the taskrun: %v", err)
	}

	pod, _ := testAssets.Clients.Kube.CoreV1().Pods(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name+"-pod", metav1.GetOptions{})

	want := "config-1"
	got := ""

	for _, v := range pod.Spec.Volumes {
		if v.ConfigMap != nil {
			got = v.ConfigMap.Name
			break
		}
	}

	if c := cmp.Diff(want, got); c != "" {
		t.Errorf("TestPopulateParamsToWorkspaceBindingsConfigMapName errored with: %s", diff.PrintWantGot(c))
	}
}

func TestPopulateParamsToWorkspaceBindingsSecretName(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-propagating-params-to-workspace-bindings
  namespace: foo
spec:
  params:
    - name: mySecret
      value: secret-1
  taskSpec:
    steps:
      - args:
        - ""
        command:
          - echo
        image: foo
        name: simple-step
  workspaces:
    - name: ws-1
      secret:
        secretName: $(params.mySecret)
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, "default", taskRun.Namespace)
	c := testAssets.Controller
	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Fatalf("Could not reconcile the taskrun: %v", err)
	}

	pod, _ := testAssets.Clients.Kube.CoreV1().Pods(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name+"-pod", metav1.GetOptions{})

	want := "secret-1"
	got := ""

	for _, v := range pod.Spec.Volumes {
		if v.Secret != nil {
			got = v.Secret.SecretName
			break
		}
	}

	if c := cmp.Diff(want, got); c != "" {
		t.Errorf("TestPopulateParamsToWorkspaceBindingsSecretName errored with: %s", diff.PrintWantGot(c))
	}
}

func TestPopulateParamsToWorkspaceBindingsCSIDriver(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-propagating-params-to-workspace-bindings
  namespace: foo
spec:
  params:
    - name: myDriver
      value: driver-1
  taskSpec:
    steps:
      - args:
        - ""
        command:
          - echo
        image: foo
        name: simple-step
  workspaces:
    - name: ws-1
      csi:
        driver: $(params.myDriver)
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, "default", taskRun.Namespace)
	c := testAssets.Controller
	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Fatalf("Could not reconcile the taskrun: %v", err)
	}

	pod, _ := testAssets.Clients.Kube.CoreV1().Pods(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name+"-pod", metav1.GetOptions{})

	want := "driver-1"
	got := ""

	for _, v := range pod.Spec.Volumes {
		if v.CSI != nil {
			got = v.CSI.Driver
			break
		}
	}

	if c := cmp.Diff(want, got); c != "" {
		t.Errorf("TestPopulateParamsToWorkspaceBindingsCSIDriver errored with: %s", diff.PrintWantGot(c))
	}
}

func TestPopulateParamsToWorkspaceBindingsCSINodePublishSecretRefName(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-propagating-params-to-workspace-bindings
  namespace: foo
spec:
  params:
    - name: myRefName
      value: ref-1
  taskSpec:
    steps:
      - args:
        - ""
        command:
          - echo
        image: foo
        name: simple-step
  workspaces:
    - name: ws-1
      csi:
        driver: driver-1
        nodePublishSecretRef:
          name: $(params.myRefName)
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, "default", taskRun.Namespace)
	c := testAssets.Controller
	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Fatalf("Could not reconcile the taskrun: %v", err)
	}

	pod, _ := testAssets.Clients.Kube.CoreV1().Pods(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name+"-pod", metav1.GetOptions{})

	want := "ref-1"
	got := ""

	for _, v := range pod.Spec.Volumes {
		if v.CSI != nil {
			got = v.CSI.NodePublishSecretRef.Name
			break
		}
	}

	if c := cmp.Diff(want, got); c != "" {
		t.Errorf("TestPopulateParamsToWorkspaceBindingsCSINodePublishSecretRefName errored with: %s", diff.PrintWantGot(c))
	}
}

func TestPopulateParamsToWorkspaceBindingsProjectedSources(t *testing.T) {
	tests := []struct {
		description string
		taskRun     *v1.TaskRun
		want        []corev1.VolumeProjection
	}{
		{
			description: "taskrun propagating params to workspace bindings projected secret",
			taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-propagating-params-to-workspace-bindings-projected-secret
  namespace: foo
spec:
  params:
    - name: mySecret
      value: secret-1
  taskSpec:
    steps:
      - args:
        - ""
        command:
          - echo
        image: foo
        name: simple-step
  workspaces:
    - name: ws-1
      projected:
        sources:
          - secret:
              name: $(params.mySecret)
`),
			want: []corev1.VolumeProjection{
				{Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "secret-1"}}},
			},
		},
		{
			description: "taskrun propagating params to workspace bindings projected configMap",
			taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-propagating-params-to-workspace-bindings-projected-configMap
  namespace: foo
spec:
  params:
    - name: myConfig
      value: config-1
  taskSpec:
    steps:
      - args:
        - ""
        command:
          - echo
        image: foo
        name: simple-step
  workspaces:
    - name: ws-1
      projected:
        sources:
          - configMap:
              name: $(params.myConfig)
`),
			want: []corev1.VolumeProjection{
				{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{
					Name: "config-1",
				}}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.description, func(t *testing.T) {
			d := test.Data{
				TaskRuns: []*v1.TaskRun{tt.taskRun},
			}
			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			createServiceAccount(t, testAssets, "default", tt.taskRun.Namespace)
			c := testAssets.Controller
			if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tt.taskRun)); err == nil {
				t.Fatalf("Could not reconcile the taskrun: %v", err)
			}

			list, _ := testAssets.Clients.Kube.CoreV1().Pods(tt.taskRun.Namespace).List(testAssets.Ctx, metav1.ListOptions{})
			if len(list.Items) != 1 {
				t.Fatalf("the result of list query shoud only contain 1 item.")
			}

			var got []corev1.VolumeProjection

			for _, v := range list.Items[0].Spec.Volumes {
				if v.Projected != nil {
					got = v.Projected.Sources
					break
				}
			}

			if c := cmp.Diff(tt.want, got); c != "" {
				t.Errorf("TestPopulateParamsToWorkspaceBindingsProjectedSources errored with: %s", diff.PrintWantGot(c))
			}
		})
	}
}

func TestStepActionRef(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-referencing-step-action
  namespace: foo
spec:
  taskSpec:
    steps:
      - ref:
          name: stepAction
        name: step1
      - ref:
          name: stepAction2
        name: step2
      - name: inlined-step
        image: "inlined-image"
`)
	stepAction := parse.MustParseV1beta1StepAction(t, `
metadata:
  name: stepAction
  namespace: foo
spec:
  image: myImage
  command: ["ls"]
  securityContext:
    privileged: true
`)
	stepAction2 := parse.MustParseV1beta1StepAction(t, `
metadata:
  name: stepAction2
  namespace: foo
spec:
  image: myImage
  script: "echo hi"
`)
	d := test.Data{
		TaskRuns:    []*v1.TaskRun{taskRun},
		StepActions: []*v1beta1.StepAction{stepAction, stepAction2},
		ConfigMaps: []*corev1.ConfigMap{
			{
				ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
			},
		},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, "default", taskRun.Namespace)
	c := testAssets.Controller
	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Fatalf("Could not reconcile the taskrun: %v", err)
	}
	getTaskRun, _ := testAssets.Clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	got := getTaskRun.Status.TaskSpec.Steps
	securityContextPrivileged := true
	want := []v1.Step{{
		Image:           "myImage",
		Command:         []string{"ls"},
		Name:            "step1",
		SecurityContext: &corev1.SecurityContext{Privileged: &securityContextPrivileged},
	}, {
		Image:  "myImage",
		Script: "echo hi",
		Name:   "step2",
	}, {
		Image: "inlined-image",
		Name:  "inlined-step",
	}}
	if c := cmp.Diff(want, got); c != "" {
		t.Errorf("TestStepActionRef errored with: %s", diff.PrintWantGot(c))
	}
}

func TestStepActionRef_Error(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-referencing-step-action
  namespace: foo
spec:
  taskSpec:
    steps:
      - name: missing-step-action
        ref:
          name: noStepAction
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		ConfigMaps: []*corev1.ConfigMap{
			{
				ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
			},
		},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, "default", taskRun.Namespace)
	c := testAssets.Controller
	err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun))
	if err == nil {
		t.Fatalf("expected error reconciling invalid TaskRun but got none")
	}
	if !controller.IsPermanentError(err) {
		t.Fatalf("Expected to see a permanent error when reconciling invalid TaskRun, got %s instead", err)
	}
	getTaskRun, _ := testAssets.Clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	got := getTaskRun.Status.Conditions
	want := duckv1.Conditions{{
		Type:    "Succeeded",
		Status:  "False",
		Reason:  "TaskRunResolutionFailed",
		Message: `failed to resolve step ref for step "missing-step-action" (index 0): stepactions.tekton.dev "noStepAction" not found`,
	}}
	ignore := cmpopts.IgnoreFields(apis.Condition{}, "LastTransitionTime")
	if c := cmp.Diff(want, got, ignore); c != "" {
		t.Errorf("TestStepActionRef_Error Conditions did not match: %s", diff.PrintWantGot(c))
	}
}

func TestStepActionRefParams(t *testing.T) {
	tests := []struct {
		name       string
		taskRun    *v1.TaskRun
		stepAction *v1beta1.StepAction
		want       []v1.Step
	}{{
		name: "params propagated from taskrun",
		taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: taskrun-with-string-params
  namespace: foo
spec:
  params:
    - name: stringparam
      value: "taskrun string param"
    - name: arrayparam
      value: ["taskrun", "array", "param"]
    - name: objectparam
      value:
        key: taskrun object param	
  taskSpec:
    steps:
      - ref:
          name: stepAction
        name: step1
        params:
          - name: string-param
            value: $(params.stringparam)
          - name: array-param
            value: $(params.arrayparam[*])
          - name: object-param
            value: $(params.objectparam[*])
`),
		stepAction: parse.MustParseV1beta1StepAction(t, `
metadata:
  name: stepAction
  namespace: foo
spec:
  params:
    - name: string-param
    - name: array-param
      type: array
    - name: object-param
      type: object
      properties:
        key:
          type: string
  image: myImage
  command: ["echo"]
  args: ["$(params.string-param)", "$(params.array-param[0])", "$(params.array-param[1])", "$(params.array-param[*])", "$(params.object-param.key)"]
`),
		want: []v1.Step{{
			Image:   "myImage",
			Command: []string{"echo"},
			Args:    []string{"taskrun string param", "taskrun", "array", "taskrun", "array", "param", "taskrun object param"},
			Name:    "step1",
		}},
	}, {
		name: "params with the same name propagated from taskrun and step",
		taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: taskrun-with-string-params
  namespace: foo
spec:
  params:
    - name: stringparam
      value: "taskrun string param"
  taskSpec:
    steps:
      - ref:
          name: stepAction
        name: step1
        stdoutConfig: 
          path: $(params.stringparam)
        params:
          - name: stringparam
            value: "step string param"
`),
		stepAction: parse.MustParseV1beta1StepAction(t, `
metadata:
  name: stepAction
  namespace: foo
spec:
  params:
    - name: stringparam
  image: myImage
  command: ["echo"]
  args: ["$(params.stringparam)"]
`),
		want: []v1.Step{{
			Image:   "myImage",
			Command: []string{"echo"},
			Args:    []string{"step string param"},
			Name:    "step1",
			StdoutConfig: &v1.StepOutputConfig{
				Path: "taskrun string param",
			},
		}},
	}, {
		name: "step results",
		taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: taskrun-with-step-results
  namespace: foo
spec:
  taskSpec:
    steps:
      - ref:
          name: stepAction
        name: step1
`),
		stepAction: parse.MustParseV1beta1StepAction(t, `
metadata:
  name: stepAction
  namespace: foo
spec:
  results:
    - name: result
  image: myImage
  command: ["echo"]
  args: ["hi", ">>", "$(step.results.result.path)"]
`),
		want: []v1.Step{{
			Image:   "myImage",
			Command: []string{"echo"},
			Args:    []string{"hi", ">>", "/tekton/steps/step-step1/results/result"},
			Name:    "step1",
			Results: []v1.StepResult{{Name: "result", Type: "string"}},
		}},
	}, {
		name: "step artifacts",
		taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: taskrun-with-step-artifacts
  namespace: foo
spec:
  taskSpec:
    steps:
      - ref:
          name: stepAction
        name: step1
`),
		stepAction: parse.MustParseV1beta1StepAction(t, `
metadata:
  name: stepAction
  namespace: foo
spec:
  image: myImage
  command: ["echo"]
  args: ["hi", ">>", "$(step.artifacts.path)"]
`),
		want: []v1.Step{{
			Image:   "myImage",
			Command: []string{"echo"},
			Args:    []string{"hi", ">>", "/tekton/steps/step-step1/artifacts/provenance.json"},
			Name:    "step1",
		}},
	}, {
		name: "params from taskspec",
		taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: taskrun-with-string-params
  namespace: foo
spec:
  taskSpec:
    params:
      - name: stringparam
        default: "taskspec string param"
      - name: arrayparam
        default: ["taskspec", "array", "param"]
      - name: objectparam
        properties:
          key:
            type: string
        default:
          key: taskspec object param	
    steps:
      - ref:
          name: stepAction
        name: step1
        params:
          - name: string-param
            value: $(params.stringparam)
          - name: array-param
            value: $(params.arrayparam[*])
          - name: object-param
            value: $(params.objectparam[*])
`),
		stepAction: parse.MustParseV1beta1StepAction(t, `
metadata:
  name: stepAction
  namespace: foo
spec:
  params:
    - name: string-param
    - name: array-param
      type: array
    - name: object-param
      type: object
      properties:
        key:
          type: string
  image: myImage
  command: ["echo"]
  args: ["$(params.string-param)", "$(params.array-param[0])", "$(params.array-param[1])", "$(params.array-param[*])", "$(params.object-param.key)"]
`),
		want: []v1.Step{{
			Image:   "myImage",
			Command: []string{"echo"},
			Args:    []string{"taskspec string param", "taskspec", "array", "taskspec", "array", "param", "taskspec object param"},
			Name:    "step1",
		}},
	}, {
		name: "params from step action defaults",
		taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: taskrun-with-string-params
  namespace: foo
spec:
  taskSpec:
    steps:
      - ref:
          name: stepAction
        name: step1
`),
		stepAction: parse.MustParseV1beta1StepAction(t, `
metadata:
  name: stepAction
  namespace: foo
spec:
  params:
    - name: string-param
      type: string
      default: "stepaction string param" 
    - name: array-param
      type: array
      default:
        - stepaction
        - array
        - param
    - name: object-param
      type: object
      properties:
        key:
          type: string
      default:
        key: "stepaction object param"
  image: myImage
  command: ["echo"]
  args: ["$(params.string-param)", "$(params.array-param[0])", "$(params.array-param[1])", "$(params.array-param[*])", "$(params.object-param.key)"]
`),
		want: []v1.Step{{
			Image:   "myImage",
			Command: []string{"echo"},
			Args:    []string{"stepaction string param", "stepaction", "array", "stepaction", "array", "param", "stepaction object param"},
			Name:    "step1",
		}},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := test.Data{
				TaskRuns:    []*v1.TaskRun{tt.taskRun},
				StepActions: []*v1beta1.StepAction{tt.stepAction},
			}
			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			createServiceAccount(t, testAssets, "default", tt.taskRun.Namespace)
			c := testAssets.Controller
			if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tt.taskRun)); err == nil {
				t.Fatalf("Could not reconcile the taskrun: %v", err)
			}
			getTaskRun, _ := testAssets.Clients.Pipeline.TektonV1().TaskRuns(tt.taskRun.Namespace).Get(testAssets.Ctx, tt.taskRun.Name, metav1.GetOptions{})
			got := getTaskRun.Status.TaskSpec.Steps
			if c := cmp.Diff(tt.want, got); c != "" {
				t.Errorf("TestStepActionRefParams errored with: %s", diff.PrintWantGot(c))
			}
		})
	}
}

func TestExpandMountPath(t *testing.T) {
	expectedMountPath := "/temppath/replaced"
	expectedReplacedArgs := "replacedArgs - " + expectedMountPath
	// The task's Workspace has a parameter variable
	simpleTask := parse.MustParseV1Task(t, `
metadata:
  name: test-task
  namespace: foo
spec:
  params:
  - name: source-path
    type: string
  - name: source-path-two
    type: string
  steps:
  - args:
    - replacedArgs - $(workspaces.tr-workspace.path)
    command:
    - echo
    image: foo
    name: simple-step
  workspaces:
  - description: a test task workspace
    mountPath: /temppath/$(params.source-path)
    name: tr-workspace
    readOnly: true
`)

	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-not-started
  namespace: foo
spec:
  params:
  - name: source-path
    value: replaced
  taskRef:
    name: test-task
  workspaces:
  - emptyDir: {}
    name: tr-workspace
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
	}
	d.ConfigMaps = []*corev1.ConfigMap{
		{
			ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
			Data: map[string]string{
				"default-cloud-events-sink": "http://synk:8080",
			},
		},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, "default", taskRun.Namespace)

	// Use the test assets to create a *Reconciler directly for focused testing.
	r := &Reconciler{
		KubeClientSet:     testAssets.Clients.Kube,
		PipelineClientSet: testAssets.Clients.Pipeline,
		Clock:             testClock,
		taskRunLister:     testAssets.Informers.TaskRun.Lister(),
		limitrangeLister:  testAssets.Informers.LimitRange.Lister(),
		metrics:           nil, // Not used
		entrypointCache:   nil, // Not used
		pvcHandler:        volumeclaim.NewPVCHandler(testAssets.Clients.Kube, testAssets.Logger),
		tracerProvider:    trace.NewNoopTracerProvider(),
	}

	rtr := &resources.ResolvedTask{
		TaskName: "test-task",
		Kind:     "Task",
		TaskSpec: &v1.TaskSpec{Steps: simpleTask.Spec.Steps, Workspaces: simpleTask.Spec.Workspaces},
	}
	ctx := cfgtesting.EnableAlphaAPIFields(t.Context())
	workspaceVolumes := workspace.CreateVolumes(taskRun.Spec.Workspaces)
	taskSpec, err := applyParamsContextsResultsAndWorkspaces(ctx, r.tracerProvider.Tracer(TracerName), taskRun, rtr, workspaceVolumes)
	if err != nil {
		t.Fatalf("update task spec threw error %v", err)
	}

	pod, err := r.createPod(testAssets.Ctx, taskSpec, taskRun, rtr, workspaceVolumes)
	if err != nil {
		t.Fatalf("create pod threw error %v", err)
	}

	if vm := pod.Spec.Containers[0].VolumeMounts[0]; !strings.HasPrefix(vm.Name, "ws-f888c") || vm.MountPath != expectedMountPath {
		t.Fatalf("failed to find expanded Workspace mountpath %v for %v", expectedMountPath, vm.Name)
	}

	if a := pod.Spec.Containers[0].Args; a[len(a)-1] != expectedReplacedArgs {
		t.Fatalf("failed to replace Workspace mountpath variable, expected %s, actual: %s", expectedReplacedArgs, a)
	}
}

func TestExpandMountPath_DuplicatePaths(t *testing.T) {
	expectedError := "workspace mount path \"/temppath/duplicate\" must be unique: workspaces[1].mountpath"
	// The task has two workspaces, with different mount path strings.
	simpleTask := parse.MustParseV1Task(t, `
metadata:
  name: test-task
  namespace: foo
spec:
  params:
  - name: source-path
    type: string
  - name: source-path-two
    type: string
  steps:
  - command:
    - /mycmd
    env:
    - name: foo
      value: bar
    image: foo
    name: simple-step
  workspaces:
  - description: a test task workspace
    mountPath: /temppath/$(params.source-path)
    name: tr-workspace
    readOnly: true
  - description: a second task workspace
    mountPath: /temppath/$(params.source-path-two)
    name: tr-workspace-two
    readOnly: true
`)

	// The parameter values will cause the two Workspaces to have duplicate mount path values after the parameters are expanded.
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-not-started
  namespace: foo
spec:
  params:
  - name: source-path
    value: duplicate
  - name: source-path-two
    value: duplicate
  taskRef:
    name: test-task
  workspaces:
  - emptyDir: {}
    name: tr-workspace
  - emptyDir: {}
    name: tr-workspace-two
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
	}

	d.ConfigMaps = []*corev1.ConfigMap{
		{
			ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
			Data: map[string]string{
				"default-cloud-events-sink": "http://synk:8080",
			},
		},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, "default", taskRun.Namespace)

	r := &Reconciler{
		KubeClientSet:     testAssets.Clients.Kube,
		PipelineClientSet: testAssets.Clients.Pipeline,
		Clock:             testClock,
		taskRunLister:     testAssets.Informers.TaskRun.Lister(),
		limitrangeLister:  testAssets.Informers.LimitRange.Lister(),
		metrics:           nil, // Not used
		entrypointCache:   nil, // Not used
		pvcHandler:        volumeclaim.NewPVCHandler(testAssets.Clients.Kube, testAssets.Logger),
		tracerProvider:    trace.NewNoopTracerProvider(),
	}

	rtr := &resources.ResolvedTask{
		TaskName: "test-task",
		Kind:     "Task",
		TaskSpec: &v1.TaskSpec{Steps: simpleTask.Spec.Steps, Workspaces: simpleTask.Spec.Workspaces},
	}

	workspaceVolumes := workspace.CreateVolumes(taskRun.Spec.Workspaces)
	ctx := cfgtesting.EnableAlphaAPIFields(t.Context())
	taskSpec, err := applyParamsContextsResultsAndWorkspaces(ctx, r.tracerProvider.Tracer(TracerName), taskRun, rtr, workspaceVolumes)
	if err != nil {
		t.Errorf("update task spec threw an error: %v", err)
	}
	_, err = r.createPod(testAssets.Ctx, taskSpec, taskRun, rtr, workspaceVolumes)

	if err == nil || err.Error() != expectedError {
		t.Errorf("Expected to fail validation for duplicate Workspace mount paths, error was %v", err)
	}
}

func TestHandlePodCreationError(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-pod-creation-failed
spec:
  taskRef:
    name: test-task
status:
  conditions:
  - status: Unknown
    type: Succeeded
  startTime: "2022-01-01T00:00:00Z"
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()

	// Use the test assets to create a *Reconciler directly for focused testing.
	c := &Reconciler{
		KubeClientSet:     testAssets.Clients.Kube,
		PipelineClientSet: testAssets.Clients.Pipeline,
		Clock:             testClock,
		taskRunLister:     testAssets.Informers.TaskRun.Lister(),
		limitrangeLister:  testAssets.Informers.LimitRange.Lister(),
		metrics:           nil, // Not used
		entrypointCache:   nil, // Not used
		pvcHandler:        volumeclaim.NewPVCHandler(testAssets.Clients.Kube, testAssets.Logger),
		tracerProvider:    trace.NewNoopTracerProvider(),
	}

	testcases := []struct {
		description    string
		err            error
		expectedType   apis.ConditionType
		expectedStatus corev1.ConditionStatus
		expectedReason string
	}{
		{
			description:    "ResourceQuotaConflictError does not fail taskrun",
			err:            k8sapierrors.NewConflict(k8sruntimeschema.GroupResource{Group: "v1", Resource: "resourcequotas"}, "sample", errors.New("operation cannot be fulfilled on resourcequotas sample the object has been modified please apply your changes to the latest version and try again")),
			expectedType:   apis.ConditionSucceeded,
			expectedStatus: corev1.ConditionUnknown,
			expectedReason: podconvert.ReasonPodPending,
		}, {
			description:    "exceeded quota errors are surfaced in taskrun condition but do not fail taskrun",
			err:            k8sapierrors.NewForbidden(k8sruntimeschema.GroupResource{Group: "foo", Resource: "bar"}, "baz", errors.New("exceeded quota")),
			expectedType:   apis.ConditionSucceeded,
			expectedStatus: corev1.ConditionUnknown,
			expectedReason: podconvert.ReasonExceededResourceQuota,
		}, {
			description:    "taskrun validation failed",
			err:            errors.New("TaskRun validation failed"),
			expectedType:   apis.ConditionSucceeded,
			expectedStatus: corev1.ConditionFalse,
			expectedReason: v1.TaskRunReasonFailedValidation.String(),
		}, {
			description:    "errors other than exceeded quota fail the taskrun",
			err:            errors.New("this is a fatal error"),
			expectedType:   apis.ConditionSucceeded,
			expectedStatus: corev1.ConditionFalse,
			expectedReason: podconvert.ReasonPodCreationFailed,
		}, {
			description: "errors violating PodSecurity fail the taskrun",
			err: k8sapierrors.NewForbidden(k8sruntimeschema.GroupResource{Group: "foo", Resource: "bar"}, "baz",
				errors.New("violates PodSecurity \"restricted:latest\": allowPrivilegeEscalation != false ("+
					"containers \"prepare\", \"place-scripts\", \"test-task\", \"test-task\" must set securityContext."+
					"allowPrivilegeEscalation=false)")),
			expectedType:   apis.ConditionSucceeded,
			expectedStatus: corev1.ConditionFalse,
			expectedReason: podconvert.ReasonPodAdmissionFailed,
		}, {
			description: "errors validating security context constraint (Openshift) fail the taskrun",
			err: k8sapierrors.NewForbidden(k8sruntimeschema.GroupResource{Group: "foo", Resource: "bar"}, "baz",
				errors.New("unable to validate against any security context constraint: [provider restricted: .spec.securityContext.hostNetwork: Invalid value: true: Host network is not allowed to be used provider restricted: .spec.securityContext.hostPID: Invalid value: true: Host PID is not allowed to be used")),
			expectedType:   apis.ConditionSucceeded,
			expectedStatus: corev1.ConditionFalse,
			expectedReason: podconvert.ReasonPodAdmissionFailed,
		},
	}
	for _, tc := range testcases {
		t.Run(tc.description, func(t *testing.T) {
			c.handlePodCreationError(taskRun, tc.err)
			foundCondition := false
			reason := ""
			var status corev1.ConditionStatus
			for _, cond := range taskRun.Status.Conditions {
				if cond.Type == tc.expectedType {
					reason = cond.Reason
					status = cond.Status
					if status == tc.expectedStatus && reason == tc.expectedReason {
						foundCondition = true
						break
					}
				}
			}
			if !foundCondition {
				t.Errorf("expected to find condition type %q, status %q and reason %q [Found reason: %q ] [Found status: %q]", tc.expectedType, tc.expectedStatus, tc.expectedReason, reason, status)
			}
		})
	}
}

// TestCreatePod_Backoff_WebhookTimeout validates the exponential backoff and retry logic in the createPod function.
// It simulates scenarios where the creation of a Pod initially fails due to webhook timeouts (which should be retried)
// and where it fails due to a non-retryable error (which should not be retried). The test ensures that the number of
// creation attempts and the final outcome match expectations, confirming that the backoff strategy for Pod resources works as intended.
func TestCreatePod_Backoff_WebhookTimeout(t *testing.T) {
	trName := "test-tr"
	namespace := "default"
	tr := parse.MustParseV1TaskRun(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  taskRef:
    name: test-task
`, trName, namespace))

	simpleTask := parse.MustParseV1Task(t, `
metadata:
  name: test-task
  namespace: default
spec:
  steps:
  - command:
    - /mycmd
    env:
    - name: foo
      value: bar
    image: foo
    name: simple-step
`)

	// Create feature flags config with exponential backoff enabled
	featureFlagsConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetFeatureFlagsConfigName()},
		Data: map[string]string{
			"enable-wait-exponential-backoff": "true",
		},
	}

	// Create wait exponential backoff config
	waitExponentialBackoffConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetWaitExponentialBackoffConfigName()},
		Data: map[string]string{
			"duration": "1s",
			"factor":   "2.0",
			"jitter":   "0.0",
			"steps":    "10",
			"cap":      "30s",
		},
	}

	defaultsConfig := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetDefaultsConfigName()},
		Data: map[string]string{
			"default-timeout-minutes":        "60",
			"default-managed-by-label-value": "tekton-pipeline",
			"default-forbidden-env":          "TEKTON_POWER_MODE",
		},
	}

	type testCase struct {
		name        string
		errorSeq    []error
		expectErr   bool
		expectCalls int
	}

	testCases := []testCase{
		{
			name: "retries on webhook timeout and succeeds",
			errorSeq: []error{
				&apierrors.StatusError{ErrStatus: metav1.Status{Code: 500, Message: "admission webhook timeout"}},
				&apierrors.StatusError{ErrStatus: metav1.Status{Code: 500, Message: "admission webhook timeout"}},
				nil,
			},
			expectErr:   false,
			expectCalls: 3,
		},
		{
			name:        "fails immediately on non-webhook error",
			errorSeq:    []error{&apierrors.StatusError{ErrStatus: metav1.Status{Code: 400, Message: "bad request"}}},
			expectErr:   true,
			expectCalls: 1,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			d := test.Data{
				TaskRuns:   []*v1.TaskRun{tr},
				Tasks:      []*v1.Task{simpleTask},
				ConfigMaps: []*corev1.ConfigMap{defaultsConfig, featureFlagsConfig, waitExponentialBackoffConfig},
			}
			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			createServiceAccount(t, testAssets, "default", tr.Namespace)

			r := &Reconciler{
				KubeClientSet:     testAssets.Clients.Kube,
				PipelineClientSet: testAssets.Clients.Pipeline,
				Images:            images,
				Clock:             testClock,
				taskRunLister:     testAssets.Informers.TaskRun.Lister(),
				limitrangeLister:  testAssets.Informers.LimitRange.Lister(),
				metrics:           nil,
				entrypointCache:   nil,
				pvcHandler:        volumeclaim.NewPVCHandler(testAssets.Clients.Kube, testAssets.Logger),
				tracerProvider:    trace.NewNoopTracerProvider(),
			}

			callCount := 0
			errSeq := tc.errorSeq
			testAssets.Clients.Kube.PrependReactor("create", "pods", func(action ktesting.Action) (handled bool, ret runtime.Object, err error) {
				callCount++
				idx := callCount - 1
				if idx < len(errSeq) && errSeq[idx] != nil {
					return true, nil, errSeq[idx]
				}
				createAction := action.(ktesting.CreateAction)
				pod := createAction.GetObject().(*corev1.Pod)
				return true, pod, nil
			})

			rtr := &resources.ResolvedTask{
				TaskName: "test-task",
				Kind:     "Task",
				TaskSpec: &v1.TaskSpec{Steps: simpleTask.Spec.Steps},
			}

			workspaceVolumes := workspace.CreateVolumes(tr.Spec.Workspaces)
			taskSpec, err := applyParamsContextsResultsAndWorkspaces(testAssets.Ctx, r.tracerProvider.Tracer(TracerName), tr, rtr, workspaceVolumes)
			if err != nil {
				t.Fatalf("update task spec threw error %v", err)
			}

			// Ensure the context has the proper configuration
			ctx := testAssets.Ctx
			ctx = config.ToContext(ctx, &config.Config{
				Defaults: &config.Defaults{
					DefaultTimeoutMinutes:      60,
					DefaultManagedByLabelValue: "tekton-pipeline",
					DefaultForbiddenEnv:        []string{"TEKTON_POWER_MODE"},
				},
				FeatureFlags: &config.FeatureFlags{
					EnableWaitExponentialBackoff: true,
					Coschedule:                   "workspaces",
				},
				WaitExponentialBackoff: &config.WaitExponentialBackoff{
					Duration: 1 * time.Second,
					Factor:   2.0,
					Jitter:   0.0,
					Steps:    10,
					Cap:      30 * time.Second,
				},
			})

			result, err := r.createPod(ctx, taskSpec, tr, rtr, workspaceVolumes)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				// When an error occurs, result should be nil
				if result != nil {
					t.Errorf("expected no Pod to be created when error occurs, got: %v", result)
				}
			} else {
				if err != nil {
					t.Fatalf("expected no error, got: %v", err)
				}
				if result == nil {
					t.Fatalf("expected Pod to be created, got nil")
				}
			}
			if callCount != tc.expectCalls {
				t.Errorf("expected %d attempts, got %d", tc.expectCalls, callCount)
			}
		})
	}
}

func TestReconcile_Single_SidecarState(t *testing.T) {
	runningState := corev1.ContainerStateRunning{StartedAt: metav1.Time{Time: now}}
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-sidecars
  namespace: foo
spec:
  taskRef:
    name: test-task-sidecar
status:
  podName: test-taskrun-sidecars
  sidecars:
  - container: sidecar-sidecar
    imageID: image-id
    name: sidecar
    running:
      startedAt: "2022-01-01T00:00:00Z"
`)

	pod := &corev1.Pod{
		ObjectMeta: objectMeta("test-taskrun-sidecars", "foo"),
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:    "sidecar-sidecar",
				ImageID: "image-id",
				State: corev1.ContainerState{
					Running: &runningState,
				},
			}},
		},
	}

	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{taskSidecar},
		Pods:     []*corev1.Pod{pod},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	clients := testAssets.Clients

	createServiceAccount(t, testAssets, "default", taskRun.Namespace)

	err := testAssets.Controller.Reconciler.Reconcile(t.Context(), getRunName(taskRun))
	isRequeued, _ := controller.IsRequeueKey(err)
	if err != nil && !isRequeued {
		t.Errorf("expected no error reconciling valid TaskRun but got %v", err)
	}

	getTaskRun, err := clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected completed TaskRun %s to exist but instead got error when getting it: %v", taskRun.Name, err)
	}

	expected := v1.SidecarState{
		Name:      "sidecar",
		ImageID:   "image-id",
		Container: "sidecar-sidecar",
		ContainerState: corev1.ContainerState{
			Running: &runningState,
		},
	}
	t.Logf("status: %v", getTaskRun.Status.Sidecars)

	if c := cmp.Diff(expected, getTaskRun.Status.Sidecars[0]); c != "" {
		t.Errorf("TestReconcile_Single_SidecarState %s", diff.PrintWantGot(c))
	}
}

func TestReconcile_Multiple_SidecarStates(t *testing.T) {
	runningState := corev1.ContainerStateRunning{StartedAt: metav1.Time{Time: now}}
	waitingState := corev1.ContainerStateWaiting{Reason: "PodInitializing"}
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-sidecars
  namespace: foo
spec:
  taskRef:
    name: test-task-sidecar
status:
  podName: test-taskrun-sidecars
  sidecars:
  - container: sidecar-sidecar1
    imageID: image-id
    name: sidecar1
    running:
      startedAt: "2022-01-01T00:00:00Z"
  - container: sidecar-sidecar2
    imageID: image-id
    name: sidecar2
    waiting:
      reason: PodInitializing
`)
	pod := &corev1.Pod{
		ObjectMeta: objectMeta("test-taskrun-sidecars", "foo"),
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:    "sidecar-sidecar1",
				ImageID: "image-id",
				State: corev1.ContainerState{
					Running: &runningState,
				},
			}, {
				Name:    "sidecar-sidecar2",
				ImageID: "image-id",
				State: corev1.ContainerState{
					Waiting: &waitingState,
				},
			}},
		},
	}

	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{taskMultipleSidecars},
		Pods:     []*corev1.Pod{pod},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	clients := testAssets.Clients

	createServiceAccount(t, testAssets, "default", taskRun.Namespace)

	err := testAssets.Controller.Reconciler.Reconcile(t.Context(), getRunName(taskRun))
	isRequeued, _ := controller.IsRequeueKey(err)
	if err != nil && !isRequeued {
		t.Errorf("expected no error reconciling valid TaskRun but got %v", err)
	}

	getTaskRun, err := clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected completed TaskRun %s to exist but instead got error when getting it: %v", taskRun.Name, err)
	}

	expected := []v1.SidecarState{
		{
			Name:      "sidecar1",
			ImageID:   "image-id",
			Container: "sidecar-sidecar1",
			ContainerState: corev1.ContainerState{
				Running: &runningState,
			},
		},
		{
			Name:      "sidecar2",
			ImageID:   "image-id",
			Container: "sidecar-sidecar2",
			ContainerState: corev1.ContainerState{
				Waiting: &waitingState,
			},
		},
	}

	t.Logf("status: %v", getTaskRun.Status.Sidecars)
	for i, sc := range getTaskRun.Status.Sidecars {
		if c := cmp.Diff(expected[i], sc); c != "" {
			t.Errorf("TestReconcile_Multiple_SidecarStates sidecar%d %s", i+1, diff.PrintWantGot(c))
		}
	}
}

// TestReconcileWorkspaceMissing tests a reconcile of a TaskRun that does
// not include a Workspace that the Task is expecting.
func TestReconcileWorkspaceMissing(t *testing.T) {
	taskWithWorkspace := parse.MustParseV1Task(t, `
metadata:
  name: test-task-with-workspace
  namespace: foo
spec:
  workspaces:
  - description: a test task workspace
    name: ws1
    readOnly: true
`)
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-missing-workspace
  namespace: foo
spec:
  taskRef:
    apiVersion: v1
    name: test-task-with-workspace
`)
	d := test.Data{
		Tasks:    []*v1.Task{taskWithWorkspace},
		TaskRuns: []*v1.TaskRun{taskRun},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	clients := testAssets.Clients

	err := testAssets.Controller.Reconciler.Reconcile(t.Context(), getRunName(taskRun))
	if err == nil {
		t.Fatalf("expected error reconciling invalid TaskRun but got none")
	}
	if !controller.IsPermanentError(err) {
		t.Fatalf("Expected to see a permanent error when reconciling invalid TaskRun, got %s instead", err)
	}

	tr, err := clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected TaskRun %s to exist but instead got error when getting it: %v", taskRun.Name, err)
	}

	failedCorrectly := false
	for _, c := range tr.Status.Conditions {
		if c.Type == apis.ConditionSucceeded && c.Status == corev1.ConditionFalse && c.Reason == v1.TaskRunReasonFailedValidation.String() {
			failedCorrectly = true
		}
	}
	if !failedCorrectly {
		t.Fatalf("Expected TaskRun to fail validation but it did not. Final conditions were:\n%#v", tr.Status.Conditions)
	}
}

// TestReconcileValidDefaultWorkspace tests a reconcile of a TaskRun that does
// not include a Workspace that the Task is expecting and it uses the default Workspace instead.
func TestReconcileValidDefaultWorkspace(t *testing.T) {
	taskWithWorkspace := parse.MustParseV1Task(t, `
metadata:
  name: test-task-with-workspace
  namespace: foo
spec:
  steps:
  - command:
    - /mycmd
    image: foo
    name: simple-step
  workspaces:
  - description: a test task workspace
    name: ws1
    readOnly: true
`)
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-default-workspace
  namespace: foo
spec:
  taskRef:
    apiVersion: v1
    name: test-task-with-workspace
`)
	d := test.Data{
		Tasks:    []*v1.Task{taskWithWorkspace},
		TaskRuns: []*v1.TaskRun{taskRun},
	}

	d.ConfigMaps = append(d.ConfigMaps, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
		Data: map[string]string{
			"default-task-run-workspace-binding": "emptyDir: {}",
		},
	})
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	clients := testAssets.Clients

	createServiceAccount(t, testAssets, "default", "foo")

	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		// No error is ok.
	} else if ok, _ := controller.IsRequeueKey(err); !ok {
		t.Errorf("Expected no error reconciling valid TaskRun but got %v", err)
	}

	tr, err := clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Expected TaskRun %s to exist but instead got error when getting it: %v", taskRun.Name, err)
	}

	for _, c := range tr.Status.Conditions {
		if c.Type == apis.ConditionSucceeded && c.Status == corev1.ConditionFalse && c.Reason == v1.TaskRunReasonFailedValidation.String() {
			t.Errorf("Expected TaskRun to pass Validation by using the default workspace but it did not. Final conditions were:\n%#v", tr.Status.Conditions)
		}
	}
}

// TestReconcileInvalidDefaultWorkspace tests a reconcile of a TaskRun that does
// not include a Workspace that the Task is expecting, and gets an error updating
// the TaskRun with an invalid default workspace.
func TestReconcileInvalidDefaultWorkspace(t *testing.T) {
	taskWithWorkspace := parse.MustParseV1Task(t, `
metadata:
  name: test-task-with-workspace
  namespace: foo
spec:
  steps:
  - command:
    - /mycmd
    image: foo
    name: simple-step
  workspaces:
  - description: a test task workspace
    name: ws1
    readOnly: true
`)
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-default-workspace
  namespace: foo
spec:
  taskRef:
    apiVersion: v1
    name: test-task-with-workspace
`)
	d := test.Data{
		Tasks:    []*v1.Task{taskWithWorkspace},
		TaskRuns: []*v1.TaskRun{taskRun},
	}

	d.ConfigMaps = append(d.ConfigMaps, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
		Data: map[string]string{
			"default-task-run-workspace-binding": "emptyDir == {}",
		},
	})
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	clients := testAssets.Clients

	t.Logf("Creating SA %s in %s", "default", "foo")
	if _, err := clients.Kube.CoreV1().ServiceAccounts("foo").Create(testAssets.Ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default",
			Namespace: "foo",
		},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := testAssets.Controller.Reconciler.Reconcile(t.Context(), getRunName(taskRun)); err == nil {
		t.Errorf("Expected error reconciling invalid TaskRun due to invalid workspace but got %v", err)
	}
}

// TestReconcileValidDefaultWorkspaceOmittedOptionalWorkspace tests a reconcile
// of a TaskRun that has omitted a Workspace that the Task has marked as optional
// with a Default TaskRun workspace defined. The default workspace should not be
// injected in place of the omitted optional workspace.
func TestReconcileValidDefaultWorkspaceOmittedOptionalWorkspace(t *testing.T) {
	optionalWorkspaceMountPath := "/foo/bar/baz"
	taskWithOptionalWorkspace := parse.MustParseV1Task(t, `
metadata:
  name: test-task-with-optional-workspace
  namespace: default
spec:
  steps:
  - command:
    - /mycmd
    image: foo
    name: simple-step
  workspaces:
  - mountPath: /foo/bar/baz
    name: optional-ws
    optional: true
`)
	taskRunOmittingWorkspace := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun
  namespace: default
spec:
  taskRef:
    name: test-task-with-optional-workspace
`)

	d := test.Data{
		Tasks:    []*v1.Task{taskWithOptionalWorkspace},
		TaskRuns: []*v1.TaskRun{taskRunOmittingWorkspace},
	}

	d.ConfigMaps = append(d.ConfigMaps, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
		Data: map[string]string{
			"default-task-run-workspace-binding": "emptyDir: {}",
		},
	})
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	clients := testAssets.Clients

	createServiceAccount(t, testAssets, "default", "default")

	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRunOmittingWorkspace)); err == nil {
		t.Error("Wanted a wrapped requeue error, but got nil.")
	} else if ok, _ := controller.IsRequeueKey(err); !ok {
		t.Errorf("Unexpected reconcile error for TaskRun %q: %v", taskRunOmittingWorkspace.Name, err)
	}

	tr, err := clients.Pipeline.TektonV1().TaskRuns(taskRunOmittingWorkspace.Namespace).Get(testAssets.Ctx, taskRunOmittingWorkspace.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Error getting TaskRun %q: %v", taskRunOmittingWorkspace.Name, err)
	}

	pod, err := clients.Kube.CoreV1().Pods(taskRunOmittingWorkspace.Namespace).Get(testAssets.Ctx, tr.Status.PodName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Error getting Pod for TaskRun %q: %v", taskRunOmittingWorkspace.Name, err)
	}
	for _, c := range pod.Spec.Containers {
		for _, vm := range c.VolumeMounts {
			if vm.MountPath == optionalWorkspaceMountPath {
				t.Errorf("Workspace with VolumeMount at %s should not have been found for Optional Workspace but was injected by Default TaskRun Workspace", optionalWorkspaceMountPath)
			}
		}
	}

	for _, c := range tr.Status.Conditions {
		if c.Type == apis.ConditionSucceeded && c.Status == corev1.ConditionFalse {
			t.Errorf("Unexpected unsuccessful condition for TaskRun %q:\n%#v", taskRunOmittingWorkspace.Name, tr.Status.Conditions)
		}
	}
}

// TestReconcileWithMultiplePVCWorkspaceWithAffinityAssistant tests the execution of a TaskRun binding two VolumeClaimTemplate
// as Workspace in AffinityAssistantPerWorkspaces mode and AffinityAssistantPerPipelineruns mode.
func TestReconcileWithMultiplePVCWorkspaceWithAffinityAssistant(t *testing.T) {
	taskWithTwoWorkspaces := parse.MustParseV1Task(t, `
metadata:
  name: test-task-two-workspaces
  namespace: foo
spec:
  workspaces:
  - description: task workspace
    name: ws1
    readOnly: true
  - description: another workspace
    name: ws2
  steps:
  - command:
    - /mycmd
    image: foo
    name: simple-step
`)
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  annotations:
    pipeline.tekton.dev/affinity-assistant: sample-affinity-assistant
  name: taskrun-with-two-workspaces
  namespace: foo
spec:
  taskRef:
    apiVersion: v1
    name: test-task-two-workspaces
  workspaces:
  - name: ws1
    persistentVolumeClaim:
      claimName: pvc1
  - name: ws2
    volumeClaimTemplate:
      metadata:
        name: pvc2
`)

	tcs := []struct {
		name                string
		cfgMap              map[string]string
		expectFailureReason string
	}{{
		name: "multiple PVC based Workspaces in per workspace coschedule mode - failure",
		cfgMap: map[string]string{
			"coschedule": "workspaces",
		},
		expectFailureReason: v1.TaskRunReasonFailedValidation.String(),
	}, {
		name: "multiple PVC based Workspaces in per pipelinerun coschedule mode - success",
		cfgMap: map[string]string{
			"coschedule": "pipelineruns",
		},
	}}

	for _, tc := range tcs {
		d := test.Data{
			Tasks:    []*v1.Task{taskWithTwoWorkspaces},
			TaskRuns: []*v1.TaskRun{taskRun},
			ConfigMaps: []*corev1.ConfigMap{{
				ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetFeatureFlagsConfigName()},
				Data:       tc.cfgMap,
			}},
		}
		testAssets, cancel := getTaskRunController(t, d)
		defer cancel()
		clients := testAssets.Clients
		createServiceAccount(t, testAssets, "default", "foo")
		_ = testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun))

		_, err := clients.Pipeline.TektonV1().Tasks(taskRun.Namespace).Get(testAssets.Ctx, taskWithTwoWorkspaces.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("failed to get task: %v", err)
		}

		ttt, err := clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("expected TaskRun %s to exist but instead got error when getting it: %v", taskRun.Name, err)
		}

		if len(ttt.Status.Conditions) != 1 {
			t.Errorf("unexpected number of Conditions, expected 1 Condition")
		}

		if tc.expectFailureReason != "" {
			for _, cond := range ttt.Status.Conditions {
				if cond.Reason != tc.expectFailureReason {
					t.Errorf("unexpected Reason on the Condition, expected: %s, got: %s", tc.expectFailureReason, cond.Reason)
				}
			}
		} else if ttt.IsFailure() {
			t.Errorf("Unexpected unsuccessful condition for TaskRun %q:\n%#v", taskRun.Name, ttt.Status.Conditions)
		}
	}
}

// TestReconcileWorkspaceWithVolumeClaimTemplate tests a reconcile of a TaskRun that has
// a Workspace with VolumeClaimTemplate and check that it is translated to a created PersistentVolumeClaim.
func TestReconcileWorkspaceWithVolumeClaimTemplate(t *testing.T) {
	taskWithWorkspace := parse.MustParseV1Task(t, `
metadata:
  name: test-task-with-workspace
  namespace: foo
spec:
  steps:
  - command:
    - /mycmd
    image: foo
    name: simple-step
  workspaces:
  - description: a test task workspace
    name: ws1
    readOnly: true
`)
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-missing-workspace
  namespace: foo
spec:
  taskRef:
    apiVersion: v1
    name: test-task-with-workspace
  workspaces:
  - name: ws1
    volumeClaimTemplate:
      metadata:
        creationTimestamp: null
        name: mypvc
`)
	d := test.Data{
		Tasks:    []*v1.Task{taskWithWorkspace},
		TaskRuns: []*v1.TaskRun{taskRun},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	clients := testAssets.Clients
	createServiceAccount(t, testAssets, "default", "foo")

	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Error("Wanted a wrapped requeue error, but got nil.")
	} else if ok, _ := controller.IsRequeueKey(err); !ok {
		t.Errorf("expected no error reconciling valid TaskRun but got %v", err)
	}

	ttt, err := clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected TaskRun %s to exist but instead got error when getting it: %v", taskRun.Name, err)
	}

	for _, w := range ttt.Spec.Workspaces {
		if w.PersistentVolumeClaim != nil {
			t.Fatalf("expected workspace from volumeClaimTemplate to be translated to PVC")
		}
		expectedPVCName := volumeclaim.GeneratePVCNameFromWorkspaceBinding(w.VolumeClaimTemplate.Name, w, *kmeta.NewControllerRef(ttt))
		_, err = clients.Kube.CoreV1().PersistentVolumeClaims(taskRun.Namespace).Get(testAssets.Ctx, expectedPVCName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("expected PVC %s to exist but instead got error when getting it: %v", expectedPVCName, err)
		}
	}
}

func TestFailTaskRun(t *testing.T) {
	testCases := []struct {
		name               string
		taskRun            *v1.TaskRun
		pod                *corev1.Pod
		reason             v1.TaskRunReason
		message            string
		featureFlags       map[string]string
		expectedStatus     apis.Condition
		expectedStepStates []v1.StepState
	}{{
		name: "no-pod-scheduled",
		taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-failed
  namespace: foo
spec:
  status: TaskRunCancelled
  statusMessage: "Test cancellation message."
  taskRef:
    name: test-task
status:
  conditions:
  - status: Unknown
    type: Succeeded
`),
		reason:  "some reason",
		message: "some message",
		expectedStatus: apis.Condition{
			Type:    apis.ConditionSucceeded,
			Status:  corev1.ConditionFalse,
			Reason:  "some reason",
			Message: "some message",
		},
	}, {
		name: "pod-scheduled",
		taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-failed
  namespace: foo
spec:
  status: TaskRunCancelled
  taskRef:
    name: test-task
status:
  conditions:
  - status: Unknown
    type: Succeeded
  podName: foo-is-bar
`),
		pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Namespace: "foo",
			Name:      "foo-is-bar",
		}},
		reason:  "some reason",
		message: "some message",
		expectedStatus: apis.Condition{
			Type:    apis.ConditionSucceeded,
			Status:  corev1.ConditionFalse,
			Reason:  "some reason",
			Message: "some message",
		},
	}, {
		name: "step-status-update-cancel",
		taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-cancel
  namespace: foo
spec:
  status: TaskRunCancelled
  statusMessage: "Test cancellation message."
  taskRef:
    name: test-task
status:
  conditions:
  - status: Unknown
    type: Succeeded
  podName: foo-is-bar
  steps:
  - running:
      startedAt: "2022-01-01T00:00:00Z"
`),
		pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Namespace: "foo",
			Name:      "foo-is-bar",
		}},
		reason:  v1.TaskRunReasonCancelled,
		message: "TaskRun test-taskrun-run-cancel was cancelled. Test cancellation message.",
		expectedStatus: apis.Condition{
			Type:    apis.ConditionSucceeded,
			Status:  corev1.ConditionFalse,
			Reason:  v1.TaskRunReasonCancelled.String(),
			Message: "TaskRun test-taskrun-run-cancel was cancelled. Test cancellation message.",
		},
		expectedStepStates: []v1.StepState{
			{
				TerminationReason: v1.TaskRunReasonCancelled.String(),
				ContainerState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1,
						Reason:   v1.TaskRunReasonCancelled.String(),
						Message:  "Step  terminated as pod foo-is-bar is terminated",
					},
				},
			},
		},
	}, {
		name: "step-status-update-cancel-with-keep-pod-on-cancel",
		taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-cancel
  namespace: foo
spec:
  status: TaskRunCancelled
  statusMessage: "Test cancellation message."
  taskRef:
    name: test-task
status:
  conditions:
  - status: Unknown
    type: Succeeded
  podName: foo-is-bar
  steps:
  - running:
      startedAt: "2022-01-01T00:00:00Z"
`),
		pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Namespace: "foo",
			Name:      "foo-is-bar",
		}},
		reason:  v1.TaskRunReasonCancelled,
		message: "TaskRun test-taskrun-run-cancel was cancelled. Test cancellation message.",
		featureFlags: map[string]string{
			"keep-pod-on-cancel": "true",
		},
		expectedStatus: apis.Condition{
			Type:    apis.ConditionSucceeded,
			Status:  corev1.ConditionFalse,
			Reason:  v1beta1.TaskRunReasonCancelled.String(),
			Message: "TaskRun test-taskrun-run-cancel was cancelled. Test cancellation message.",
		},
		expectedStepStates: []v1.StepState{
			{
				TerminationReason: v1.TaskRunReasonCancelled.String(),
				ContainerState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1,
						Reason:   v1.TaskRunReasonCancelled.String(),
						Message:  "Step  terminated as pod foo-is-bar is terminated",
					},
				},
			},
		},
	}, {
		name: "step-status-update-timeout",
		taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-timeout
  namespace: foo
spec:
  taskRef:
    name: test-task
  timeout: 10s
status:
  conditions:
  - status: Unknown
    type: Succeeded
  podName: foo-is-bar
  steps:
  - running:
      startedAt: "2022-01-01T00:00:00Z"
`),
		pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Namespace: "foo",
			Name:      "foo-is-bar",
		}},
		reason:  v1.TaskRunReasonTimedOut,
		message: "TaskRun test-taskrun-run-timeout failed to finish within 10s",
		expectedStatus: apis.Condition{
			Type:    apis.ConditionSucceeded,
			Status:  corev1.ConditionFalse,
			Reason:  v1.TaskRunReasonTimedOut.String(),
			Message: "TaskRun test-taskrun-run-timeout failed to finish within 10s",
		},
		expectedStepStates: []v1.StepState{
			{
				TerminationReason: v1.TaskRunReasonTimedOut.String(),
				ContainerState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1,
						Reason:   v1.TaskRunReasonTimedOut.String(),
						Message:  "Step  terminated as pod foo-is-bar is terminated",
					},
				},
			},
		},
	}, {
		name: "step-status-update-multiple-steps",
		taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-timeout-multiple-steps
  namespace: foo
spec:
  taskRef:
    name: test-task-multi-steps
  timeout: 10s
status:
  conditions:
  - status: Unknown
    type: Succeeded
  podName: foo-is-bar
  steps:
  - terminated:
      exitCode: 0
      finishedAt: "2022-01-01T00:00:00Z"
      reason: Completed
      startedAt: "2022-01-01T00:00:00Z"
  - running:
      startedAt: "2022-01-01T00:00:00Z"
  - running:
      startedAt: "2022-01-01T00:00:00Z"
`),
		pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Namespace: "foo",
			Name:      "foo-is-bar",
		}},
		reason:  v1.TaskRunReasonTimedOut,
		message: "TaskRun test-taskrun-run-timeout-multiple-steps failed to finish within 10s",
		expectedStatus: apis.Condition{
			Type:    apis.ConditionSucceeded,
			Status:  corev1.ConditionFalse,
			Reason:  v1.TaskRunReasonTimedOut.String(),
			Message: "TaskRun test-taskrun-run-timeout-multiple-steps failed to finish within 10s",
		},
		expectedStepStates: []v1.StepState{
			{
				ContainerState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 0,
						Reason:   "Completed",
					},
				},
			},
			{
				TerminationReason: v1.TaskRunReasonTimedOut.String(),
				ContainerState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1,
						Reason:   v1.TaskRunReasonTimedOut.String(),
						Message:  "Step  terminated as pod foo-is-bar is terminated",
					},
				},
			},
			{
				TerminationReason: v1.TaskRunReasonTimedOut.String(),
				ContainerState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1,
						Reason:   v1.TaskRunReasonTimedOut.String(),
						Message:  "Step  terminated as pod foo-is-bar is terminated",
					},
				},
			},
		},
	}, {
		name: "step-status-update-multiple-steps-waiting-state",
		taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-timeout-multiple-steps-waiting
  namespace: foo
spec:
  taskRef:
    name: test-task-multi-steps
  timeout: 10s
status:
  conditions:
  - status: Unknown
    type: Succeeded
  podName: foo-is-bar
  steps:
  - waiting:
      reason: PodInitializing
  - waiting:
      reason: PodInitializing
  - waiting:
      reason: PodInitializing
`),
		pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Namespace: "foo",
			Name:      "foo-is-bar",
		}},
		reason:  v1.TaskRunReasonTimedOut,
		message: "TaskRun test-taskrun-run-timeout-multiple-steps-waiting failed to finish within 10s",
		expectedStatus: apis.Condition{
			Type:    apis.ConditionSucceeded,
			Status:  corev1.ConditionFalse,
			Reason:  v1.TaskRunReasonTimedOut.String(),
			Message: "TaskRun test-taskrun-run-timeout-multiple-steps-waiting failed to finish within 10s",
		},
		expectedStepStates: []v1.StepState{
			{
				TerminationReason: v1.TaskRunReasonTimedOut.String(),
				ContainerState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1,
						Reason:   v1.TaskRunReasonTimedOut.String(),
						Message:  "Step  terminated as pod foo-is-bar is terminated",
					},
				},
			},
			{
				TerminationReason: v1.TaskRunReasonTimedOut.String(),
				ContainerState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1,
						Reason:   v1.TaskRunReasonTimedOut.String(),
						Message:  "Step  terminated as pod foo-is-bar is terminated",
					},
				},
			},
			{
				TerminationReason: v1.TaskRunReasonTimedOut.String(),
				ContainerState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1,
						Reason:   v1.TaskRunReasonTimedOut.String(),
						Message:  "Step  terminated as pod foo-is-bar is terminated",
					},
				},
			},
		},
	}, {
		name: "step-status-update-with-multiple-steps-and-some-continue-on-error",
		taskRun: parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-run-ignore-step-error
  namespace: foo
spec:
  taskRef:
    name: test-task-multi-steps-with-ignore-error
status:
  conditions:
  - status: "True"
    type: Succeeded
  podName: foo-is-bar
  steps:
  - terminated:
      exitCode: 12
      finishedAt: "2022-01-01T00:00:00Z"
      reason: Completed
      startedAt: "2022-01-01T00:00:00Z"
    terminationReason: Completed
  - running:
      startedAt: "2022-01-01T00:00:00Z"
`),
		pod: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Namespace: "foo",
			Name:      "foo-is-bar",
		}},
		reason:  v1.TaskRunReasonTimedOut,
		message: "TaskRun test-taskrun-run-timeout-multiple-steps failed to finish within 10s",
		expectedStatus: apis.Condition{
			Type:    apis.ConditionSucceeded,
			Status:  corev1.ConditionFalse,
			Reason:  v1.TaskRunReasonTimedOut.String(),
			Message: "TaskRun test-taskrun-run-timeout-multiple-steps failed to finish within 10s",
		},
		expectedStepStates: []v1.StepState{
			{
				TerminationReason: "Completed",
				ContainerState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 12,
						Reason:   "Completed",
					},
				},
			},
			{
				TerminationReason: v1.TaskRunReasonTimedOut.String(),
				ContainerState: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1,
						Reason:   v1.TaskRunReasonTimedOut.String(),
						Message:  "Step  terminated as pod foo-is-bar is terminated",
					},
				},
			},
		},
	}}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			d := test.Data{
				TaskRuns: []*v1.TaskRun{tc.taskRun},
				ConfigMaps: []*corev1.ConfigMap{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      config.GetFeatureFlagsConfigName(),
							Namespace: system.Namespace(),
						},
						Data: tc.featureFlags,
					},
				},
			}
			if tc.pod != nil {
				d.Pods = []*corev1.Pod{tc.pod}
			}

			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()

			// Use the test assets to create a *Reconciler directly for focused testing.
			c := &Reconciler{
				KubeClientSet:     testAssets.Clients.Kube,
				PipelineClientSet: testAssets.Clients.Pipeline,
				Clock:             testClock,
				taskRunLister:     testAssets.Informers.TaskRun.Lister(),
				limitrangeLister:  testAssets.Informers.LimitRange.Lister(),
				metrics:           nil, // Not used
				entrypointCache:   nil, // Not used
				pvcHandler:        volumeclaim.NewPVCHandler(testAssets.Clients.Kube, testAssets.Logger),
				tracerProvider:    trace.NewNoopTracerProvider(),
			}

			err := c.failTaskRun(testAssets.Ctx, tc.taskRun, tc.reason, tc.message)
			if err != nil {
				t.Fatal(err)
			}
			if d := cmp.Diff(&tc.expectedStatus, tc.taskRun.Status.GetCondition(apis.ConditionSucceeded), ignoreLastTransitionTime); d != "" {
				t.Fatal(diff.PrintWantGot(d))
			}

			if tc.expectedStepStates != nil {
				ignoreTerminatedFields := cmpopts.IgnoreFields(corev1.ContainerStateTerminated{}, "StartedAt", "FinishedAt")
				if c := cmp.Diff(tc.expectedStepStates, tc.taskRun.Status.Steps, ignoreTerminatedFields); c != "" {
					t.Errorf("test %s failed: %s", tc.name, diff.PrintWantGot(c))
				}
			}
		})
	}
}

func TestTerminateStepsInPod_CancelledTimestamps(t *testing.T) {
	completionTime := metav1.NewTime(time.Date(2025, 1, 10, 20, 7, 22, 0, time.UTC))

	t.Run("completed then running steps", func(t *testing.T) {
		// Model the real #8479 scenario: step-1 completed, step-2 was actively
		// running user code, step-3's entrypoint was running but waiting on
		// step-2, and step-4 was still waiting to start.
		activeStepStartedAt := metav1.NewTime(time.Date(2025, 1, 10, 20, 7, 15, 0, time.UTC))

		tr := &v1.TaskRun{
			Status: v1.TaskRunStatus{
				TaskRunStatusFields: v1.TaskRunStatusFields{
					PodName:        "test-pod",
					CompletionTime: &completionTime,
					Steps: []v1.StepState{
						{
							Name: "step-1",
							ContainerState: corev1.ContainerState{
								Terminated: &corev1.ContainerStateTerminated{
									ExitCode:   0,
									StartedAt:  metav1.NewTime(time.Date(2025, 1, 10, 20, 7, 17, 0, time.UTC)),
									FinishedAt: metav1.NewTime(time.Date(2025, 1, 10, 20, 7, 18, 0, time.UTC)),
									Reason:     "Completed",
								},
							},
						},
						{
							// Active Running step: all previous steps completed.
							Name: "step-2",
							ContainerState: corev1.ContainerState{
								Running: &corev1.ContainerStateRunning{
									StartedAt: activeStepStartedAt,
								},
							},
						},
						{
							// Entrypoint polling for step-2; never executed.
							Name: "step-3",
							ContainerState: corev1.ContainerState{
								Running: &corev1.ContainerStateRunning{
									StartedAt: metav1.NewTime(time.Date(2025, 1, 10, 20, 7, 15, 0, time.UTC)),
								},
							},
						},
						{
							Name: "step-4",
							ContainerState: corev1.ContainerState{
								Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"},
							},
						},
					},
				},
			},
		}

		terminateStepsInPod(tr, v1.TaskRunReasonCancelled)

		// step-1 (Completed): untouched.
		if tr.Status.Steps[0].Terminated.Reason != "Completed" {
			t.Errorf("step-1 Reason = %q, want Completed", tr.Status.Steps[0].Terminated.Reason)
		}
		// step-2 (active): preserves StartedAt, FinishedAt = CompletionTime.
		s2 := tr.Status.Steps[1]
		if s2.Terminated == nil {
			t.Fatal("step-2: expected Terminated, got nil")
		}
		if !s2.Terminated.StartedAt.Time.Equal(activeStepStartedAt.Time) {
			t.Errorf("step-2 StartedAt = %v, want %v (preserved)", s2.Terminated.StartedAt.Time, activeStepStartedAt.Time)
		}
		if !s2.Terminated.FinishedAt.Time.Equal(completionTime.Time) {
			t.Errorf("step-2 FinishedAt = %v, want %v", s2.Terminated.FinishedAt.Time, completionTime.Time)
		}
		// step-3 (waiting entrypoint): zero duration.
		s3 := tr.Status.Steps[2]
		if s3.Terminated == nil {
			t.Fatal("step-3: expected Terminated, got nil")
		}
		if !s3.Terminated.StartedAt.Time.Equal(completionTime.Time) {
			t.Errorf("step-3 StartedAt = %v, want %v", s3.Terminated.StartedAt.Time, completionTime.Time)
		}
		// step-4 (Waiting): zero duration.
		s4 := tr.Status.Steps[3]
		if s4.Terminated == nil {
			t.Fatal("step-4: expected Terminated, got nil")
		}
		if !s4.Terminated.StartedAt.Time.Equal(completionTime.Time) {
			t.Errorf("step-4 StartedAt = %v, want %v", s4.Terminated.StartedAt.Time, completionTime.Time)
		}
	})

	t.Run("waiting then running", func(t *testing.T) {
		// Step 1 is Waiting (e.g. ImagePullBackOff), step 2's container is
		// Running but its entrypoint is polling for step 1's post file.
		// Because step 1 never completed, step 2 could not have started
		// its user command — both should get zero duration.
		tr := &v1.TaskRun{
			Status: v1.TaskRunStatus{
				TaskRunStatusFields: v1.TaskRunStatusFields{
					PodName:        "test-pod",
					CompletionTime: &completionTime,
					Steps: []v1.StepState{
						{
							Name: "step-1",
							ContainerState: corev1.ContainerState{
								Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"},
							},
						},
						{
							Name: "step-2",
							ContainerState: corev1.ContainerState{
								Running: &corev1.ContainerStateRunning{
									StartedAt: metav1.NewTime(time.Date(2025, 1, 10, 20, 7, 15, 0, time.UTC)),
								},
							},
						},
					},
				},
			},
		}

		terminateStepsInPod(tr, v1.TaskRunReasonCancelled)

		// step-1 (Waiting): zero duration.
		s1 := tr.Status.Steps[0]
		if s1.Terminated == nil {
			t.Fatal("step-1: expected Terminated, got nil")
		}
		if !s1.Terminated.StartedAt.Time.Equal(completionTime.Time) {
			t.Errorf("step-1 StartedAt = %v, want %v", s1.Terminated.StartedAt.Time, completionTime.Time)
		}
		if !s1.Terminated.FinishedAt.Time.Equal(completionTime.Time) {
			t.Errorf("step-1 FinishedAt = %v, want %v", s1.Terminated.FinishedAt.Time, completionTime.Time)
		}
		// step-2 (Running after Waiting): zero duration — step 1 never
		// completed so the entrypoint was still polling.
		s2 := tr.Status.Steps[1]
		if s2.Terminated == nil {
			t.Fatal("step-2: expected Terminated, got nil")
		}
		if !s2.Terminated.StartedAt.Time.Equal(completionTime.Time) {
			t.Errorf("step-2 StartedAt = %v, want %v", s2.Terminated.StartedAt.Time, completionTime.Time)
		}
		if !s2.Terminated.FinishedAt.Time.Equal(completionTime.Time) {
			t.Errorf("step-2 FinishedAt = %v, want %v", s2.Terminated.FinishedAt.Time, completionTime.Time)
		}
	})
}

func Test_storeTaskSpecAndConfigSource(t *testing.T) {
	tr := parse.MustParseV1TaskRun(t, `
metadata:
  annotations:
    io.annotation: value
  labels:
    lbl1: value1
  name: foo
spec:
  taskRef:
    name: foo-task
`)

	refSource := &v1.RefSource{
		URI: "https://abc.com.git",
		Digest: map[string]string{
			"sha1": "xyz",
		},
		EntryPoint: "foo/bar",
	}

	ts := v1.TaskSpec{
		Description: "foo-task",
	}
	ts1 := v1.TaskSpec{
		Description: "bar-task",
	}

	// descriptions are stripped from the status snapshot by default (#10321)
	strippedTS := ts.DeepCopy()
	strippedTS.StripDescriptions()
	want := tr.DeepCopy()
	want.Status = v1.TaskRunStatus{
		TaskRunStatusFields: v1.TaskRunStatusFields{
			TaskSpec: strippedTS,
			Provenance: &v1.Provenance{
				RefSource:    refSource.DeepCopy(),
				FeatureFlags: config.DefaultFeatureFlags.DeepCopy(),
			},
		},
	}
	want.ObjectMeta.Labels["tekton.dev/task"] = tr.ObjectMeta.Name

	type args struct {
		taskSpec           *v1.TaskSpec
		resolvedObjectMeta *resolutionutil.ResolvedObjectMeta
	}

	tests := []struct {
		name           string
		reconcile1Args *args
		reconcile2Args *args
		wantTaskRun    *v1.TaskRun
	}{
		{
			name: "spec and refSource are available in the same reconcile",
			reconcile1Args: &args{
				taskSpec: &ts,
				resolvedObjectMeta: &resolutionutil.ResolvedObjectMeta{
					ObjectMeta: &tr.ObjectMeta,
					RefSource:  refSource.DeepCopy(),
				},
			},
			reconcile2Args: &args{
				taskSpec:           &ts1,
				resolvedObjectMeta: &resolutionutil.ResolvedObjectMeta{},
			},
			wantTaskRun: want,
		},
		{
			name: "spec comes in the first reconcile and refSource comes in next reconcile",
			reconcile1Args: &args{
				taskSpec: &ts,
				resolvedObjectMeta: &resolutionutil.ResolvedObjectMeta{
					ObjectMeta: &tr.ObjectMeta,
				},
			},
			reconcile2Args: &args{
				taskSpec: &ts,
				resolvedObjectMeta: &resolutionutil.ResolvedObjectMeta{
					RefSource: refSource.DeepCopy(),
				},
			},
			wantTaskRun: want,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// mock first reconcile
			if err := storeTaskSpecAndMergeMeta(t.Context(), tr, tc.reconcile1Args.taskSpec, tc.reconcile1Args.resolvedObjectMeta); err != nil {
				t.Errorf("storePipelineSpec() error = %v", err)
			}
			if d := cmp.Diff(tc.wantTaskRun, tr); d != "" {
				t.Fatal(diff.PrintWantGot(d))
			}

			// mock second reconcile
			if err := storeTaskSpecAndMergeMeta(t.Context(), tr, tc.reconcile2Args.taskSpec, tc.reconcile2Args.resolvedObjectMeta); err != nil {
				t.Errorf("storePipelineSpec() error = %v", err)
			}
			if d := cmp.Diff(tc.wantTaskRun, tr); d != "" {
				t.Fatal(diff.PrintWantGot(d))
			}
		})
	}
}

func Test_storeTaskSpec_stripsDescriptions(t *testing.T) {
	ts := &v1.TaskSpec{
		Description: "task desc",
		Params:      v1.ParamSpecs{{Name: "p", Description: "param desc"}},
		Results:     []v1.TaskResult{{Name: "r", Description: "result desc"}},
		Workspaces:  []v1.WorkspaceDeclaration{{Name: "w", Description: "ws desc"}},
	}

	tests := []struct {
		name         string
		keep         bool
		wantStripped bool
	}{
		{name: "default strips descriptions", keep: false, wantStripped: true},
		{name: "opt-out keeps descriptions", keep: true, wantStripped: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := config.ToContext(t.Context(), &config.Config{
				FeatureFlags: &config.FeatureFlags{KeepStatusSpecDescriptions: tc.keep},
			})
			tr := &v1.TaskRun{ObjectMeta: metav1.ObjectMeta{Name: "foo"}}
			if err := storeTaskSpecAndMergeMeta(ctx, tr, ts.DeepCopy(), nil); err != nil {
				t.Fatalf("storeTaskSpecAndMergeMeta error = %v", err)
			}
			got := tr.Status.TaskSpec.Description
			if tc.wantStripped && got != "" {
				t.Errorf("expected description stripped, got %q", got)
			}
			if !tc.wantStripped && got != "task desc" {
				t.Errorf("expected description retained, got %q", got)
			}
		})
	}
}

// Regression test: the stored snapshot is overwritten later in reconcile, so stripping must survive a full cycle.
func TestReconcile_StripsStatusTaskSpecDescriptions(t *testing.T) {
	stepAction := parse.MustParseV1beta1StepAction(t, `
metadata:
  name: stepAction
  namespace: foo
spec:
  image: myImage
  command: ["ls"]
`)
	stepActionBytes, err := yaml.Marshal(stepAction)
	if err != nil {
		t.Fatal("failed to marshal StepAction", err)
	}

	tests := []struct {
		name string
		keep string
	}{
		{name: "default strips descriptions", keep: "false"},
		{name: "opt-out keeps descriptions", keep: "true"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tr := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-task-run-strip-descriptions
  namespace: foo
spec:
  taskSpec:
    description: task desc
    params:
    - name: p
      type: string
      default: v
      description: param desc
    results:
    - name: r
      description: result desc
    workspaces:
    - name: w
      optional: true
      description: ws desc
    steps:
    - name: remote
      ref:
        resolver: bar
`)
			originalSpec := tr.Spec.TaskSpec.DeepCopy()
			stepActionReq := getResolvedResolutionRequest(t, "bar", stepActionBytes, tr.Namespace, tr.Name)
			d := test.Data{
				TaskRuns: []*v1.TaskRun{tr},
				ConfigMaps: []*corev1.ConfigMap{{
					ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
					Data:       map[string]string{"keep-status-spec-descriptions": tc.keep},
				}},
				ResolutionRequests: []*resolutionv1beta1.ResolutionRequest{&stepActionReq},
			}

			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			createServiceAccount(t, testAssets, "default", tr.Namespace)
			if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, fmt.Sprintf("%s/%s", tr.Namespace, tr.Name)); controller.IsPermanentError(err) {
				t.Fatalf("Not expected permanent error but got %v", err)
			}
			reconciledRun, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).Get(testAssets.Ctx, tr.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("getting reconciled run: %v", err)
			}

			if d := cmp.Diff(originalSpec, reconciledRun.Spec.TaskSpec); d != "" {
				t.Errorf("spec.taskSpec changed during reconciliation (-want, +got): %s", d)
			}
			ts := reconciledRun.Status.TaskSpec
			if ts == nil {
				t.Fatal("expected status.taskSpec to be set after reconcile")
			}
			// want returns the original description only when the opt-out flag is set.
			want := func(original string) string {
				if tc.keep == "true" {
					return original
				}
				return ""
			}
			for _, f := range []struct {
				field, got, original string
			}{
				{"description", ts.Description, "task desc"},
				{"params[0].description", ts.Params[0].Description, "param desc"},
				{"results[0].description", ts.Results[0].Description, "result desc"},
				{"workspaces[0].description", ts.Workspaces[0].Description, "ws desc"},
			} {
				if f.got != want(f.original) {
					t.Errorf("status.taskSpec.%s = %q, want %q", f.field, f.got, want(f.original))
				}
			}
			// The overwrite at the end of reconcile must still carry the resolved StepAction.
			if len(ts.Steps) != 1 || ts.Steps[0].Image != "myImage" {
				t.Errorf("expected resolved StepAction image in status.taskSpec.steps, got %+v", ts.Steps)
			}
		})
	}
}

func Test_storeTaskSpec_metadata(t *testing.T) {
	taskrunlabels := map[string]string{"lbl1": "value1", "lbl2": "value2"}
	taskrunannotations := map[string]string{"io.annotation.1": "value1", "io.annotation.2": "value2"}
	tasklabels := map[string]string{"lbl1": "another value", "lbl2": "another value", "lbl3": "value3"}
	taskannotations := map[string]string{"io.annotation.1": "another value", "io.annotation.2": "another value", "io.annotation.3": "value3", "kubectl.kubernetes.io/last-applied-configuration": "foo-is-bar"}
	wantedlabels := map[string]string{"lbl1": "value1", "lbl2": "value2", "lbl3": "value3"}
	wantedannotations := map[string]string{"io.annotation.1": "value1", "io.annotation.2": "value2", "io.annotation.3": "value3"}

	tr := &v1.TaskRun{
		ObjectMeta: metav1.ObjectMeta{Name: "foo", Labels: taskrunlabels, Annotations: taskrunannotations},
	}
	resolvedMeta := resolutionutil.ResolvedObjectMeta{
		ObjectMeta: &metav1.ObjectMeta{Labels: tasklabels, Annotations: taskannotations},
	}

	if err := storeTaskSpecAndMergeMeta(t.Context(), tr, &v1.TaskSpec{}, &resolvedMeta); err != nil {
		t.Errorf("storeTaskSpecAndMergeMeta error = %v", err)
	}
	if d := cmp.Diff(wantedlabels, tr.ObjectMeta.Labels); d != "" {
		t.Fatal(diff.PrintWantGot(d))
	}
	if d := cmp.Diff(wantedannotations, tr.ObjectMeta.Annotations); d != "" {
		t.Fatal(diff.PrintWantGot(d))
	}
}

func TestWillOverwritePodAffinity(t *testing.T) {
	affinity := &corev1.Affinity{
		PodAffinity: &corev1.PodAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
				{
					Namespaces: []string{"tekton-pipelines"},
				},
			},
		},
	}
	affinityAssistantName := "pipeline.tekton.dev/affinity-assistant"

	tcs := []struct {
		name                string
		hasTemplateAffinity bool
		annotations         map[string]string
		expected            bool
	}{
		{
			name:     "no settings",
			expected: false,
		},
		{
			name: "no PodTemplate affinity set",
			annotations: map[string]string{
				affinityAssistantName: "affinity-assistant",
			},
			expected: false,
		},
		{
			name:                "affinity assistant not set",
			hasTemplateAffinity: true,
			expected:            false,
		},
		{
			name:                "PodTemplate affinity will be overwritten with affinity assistant",
			hasTemplateAffinity: true,
			annotations: map[string]string{
				affinityAssistantName: "affinity-assistant",
			},
			expected: true,
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			tr := &v1.TaskRun{
				Spec: v1.TaskRunSpec{
					PodTemplate: &pod.Template{},
				},
				ObjectMeta: metav1.ObjectMeta{
					Annotations: tc.annotations,
				},
			}
			if tc.hasTemplateAffinity {
				tr.Spec.PodTemplate.Affinity = affinity
			}

			if got := willOverwritePodSetAffinity(tr); got != tc.expected {
				t.Errorf("expected: %t got: %t", tc.expected, got)
			}
		})
	}
}

func TestPodAdoption(t *testing.T) {
	tr := parse.MustParseV1TaskRun(t, `
metadata:
  labels:
    mylabel: myvalue
  name: test-taskrun
  namespace: foo
spec:
  taskSpec:
    steps:
    - command:
      - /mycmd
      image: myimage
      name: mycontainer
`)

	d := test.Data{
		TaskRuns: []*v1.TaskRun{tr},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	c := testAssets.Controller
	clients := testAssets.Clients
	createServiceAccount(t, testAssets, "default", tr.Namespace)

	// Reconcile the TaskRun.  This creates a Pod.
	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tr)); err == nil {
		t.Error("Wanted a wrapped requeue error, but got nil.")
	} else if ok, _ := controller.IsRequeueKey(err); !ok {
		t.Errorf("Error reconciling TaskRun. Got error %v", err)
	}

	// Get the updated TaskRun.
	reconciledRun, err := clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).Get(testAssets.Ctx, tr.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Error getting updated TaskRun: %v", err)
	}

	// Save the name of the Pod that was created.
	podName := reconciledRun.Status.PodName
	if podName == "" {
		t.Fatal("Expected a pod to be created but the pod name is not set in the TaskRun")
	}

	// Add a label to the TaskRun.  This tests a scenario in issue 3656 which could prevent the reconciler
	// from finding a Pod when the pod name is missing from the status.
	reconciledRun.ObjectMeta.Labels["bah"] = "humbug"
	reconciledRun, err = clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).Update(testAssets.Ctx, reconciledRun, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("Unexpected error when updating status: %v", err)
	}

	// The label update triggers another reconcile.  Depending on timing, the TaskRun passed to the reconcile may or may not
	// have the updated status with the name of the created pod.  Clear the status because we want to test the case where the
	// status does not have the pod name.
	reconciledRun.Status = v1.TaskRunStatus{}
	if _, err := clients.Pipeline.TektonV1().TaskRuns("foo").UpdateStatus(testAssets.Ctx, reconciledRun, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("Unexpected error when updating status: %v", err)
	}

	// Reconcile the TaskRun again.
	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tr)); err == nil {
		t.Error("Wanted a wrapped requeue error, but got nil.")
	} else if ok, _ := controller.IsRequeueKey(err); !ok {
		t.Errorf("Error reconciling TaskRun again. Got error %v", err)
	}

	// Get the updated TaskRun.
	reconciledRun, err = clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).Get(testAssets.Ctx, tr.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Error getting updated TaskRun after second reconcile: %v", err)
	}

	// Verify that the reconciler found the existing pod instead of creating a new one.
	if reconciledRun.Status.PodName != podName {
		t.Fatalf("First reconcile created pod %s but TaskRun now has another pod name %s", podName, reconciledRun.Status.PodName)
	}
}

func TestStopSidecars_ClientGetPodForTaskSpecWithSidecars(t *testing.T) {
	tr := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun
  namespace: foo
status:
  conditions:
  - status: "True"
    type: Succeeded
  podName: test-taskrun-pod
  sidecars:
  - running:
      startedAt: "2000-01-01T01:01:01Z"
  startTime: "2000-01-01T01:01:01Z"
`)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-taskrun-pod",
			Namespace: "foo",
		},
	}

	d := test.Data{
		Pods:     []*corev1.Pod{pod},
		TaskRuns: []*v1.TaskRun{tr},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	c := testAssets.Controller
	clients := testAssets.Clients
	reconcileErr := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tr))

	// We do not expect an error
	if reconcileErr != nil {
		t.Errorf("Expected no error to be returned by reconciler: %v", reconcileErr)
	}

	// Verify that the pod was retrieved.
	getPodFound := false
	for _, action := range clients.Kube.Actions() {
		if action.Matches("get", "pods") {
			getPodFound = true
			break
		}
	}
	if !getPodFound {
		t.Errorf("expected the pod to be retrieved to check if sidecars need to be stopped")
	}
}

// TestStopSidecars_DeclaredSidecarTerminatedInStatusButInjectedStillRuns covers the case where
// TaskRun.Status.Sidecars only reflects sidecar- prefixed containers; a non-prefixed injected
// sidecar can still be running on the Pod and must be stopped via the live Pod (see #9760 review).
func TestStopSidecars_DeclaredSidecarTerminatedInStatusButInjectedStillRuns(t *testing.T) {
	sidecarTask := &v1.Task{
		ObjectMeta: objectMeta("test-task-injected-terminated-status", "foo"),
		Spec: v1.TaskSpec{
			Steps: []v1.Step{simpleStep},
			Sidecars: []v1.Sidecar{{
				Name:  "sidecar1",
				Image: "image-id",
			}},
		},
	}

	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-injected-terminated-status
  namespace: foo
spec:
  taskRef:
    name: test-task-injected-terminated-status
status:
  podName: test-taskrun-injected-terminated-status-pod
  conditions:
  - message: Build succeeded
    reason: Build succeeded
    status: "True"
    type: Succeeded
  sidecars:
  - name: sidecar1
    container: sidecar-sidecar1
    terminated:
      exitCode: 0
      finishedAt: "2000-01-01T02:00:00Z"
      reason: Completed
      startedAt: "2000-01-01T01:01:01Z"
`)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-taskrun-injected-terminated-status-pod",
			Namespace: "foo",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "step-do-something", Image: "my-step-image"},
				{Name: "sidecar1", Image: "image-id"},
				{Name: "injected-sidecar", Image: "some-image"},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name:  "step-do-something",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
				},
				{
					Name:  "sidecar-sidecar1",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
				},
				{
					Name:  "injected-sidecar",
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				},
			},
		},
	}

	d := test.Data{
		Pods:     []*corev1.Pod{pod},
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{sidecarTask},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	c := testAssets.Controller
	clients := testAssets.Clients

	if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	getPodFound := false
	for _, action := range clients.Kube.Actions() {
		if action.Matches("get", "pods") {
			getPodFound = true
			break
		}
	}
	if !getPodFound {
		t.Fatalf("expected Pods().Get to stop a still-running injected sidecar not listed in TaskRun status")
	}

	retrievedPod, err := clients.Kube.CoreV1().Pods(pod.Namespace).Get(testAssets.Ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get pod: %v", err)
	}
	if d := cmp.Diff(images.NopImage, retrievedPod.Spec.Containers[2].Image); d != "" {
		t.Errorf("expected injected sidecar image replaced with nop %s", diff.PrintWantGot(d))
	}
}

func TestStopSidecars_WithInjectedSidecarsNoTaskSpecSidecars(t *testing.T) {
	sidecarTask := &v1.Task{
		ObjectMeta: objectMeta("test-task-injected-sidecar", "foo"),
		Spec: v1.TaskSpec{
			Steps: []v1.Step{simpleStep},
			Sidecars: []v1.Sidecar{{
				Name:  "sidecar1",
				Image: "image-id",
			}},
		},
	}

	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-injected-sidecars
  namespace: foo
spec:
  taskRef:
    name: test-task-injected-sidecar
status:
  podName: test-taskrun-injected-sidecars-pod
  conditions:
  - message: Build succeeded
    reason: Build succeeded
    status: "True"
    type: Succeeded
  sidecars:
  - name: sidecar1
    container: sidecar-sidecar1
    running:
      startedAt: "2000-01-01T01:01:01Z"
`)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-taskrun-injected-sidecars-pod",
			Namespace: "foo",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "step-do-something",
					Image: "my-step-image",
				},
				{
					Name:  "sidecar1",
					Image: "image-id",
				},
				{
					Name:  "injected-sidecar",
					Image: "some-image",
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name:  "step-do-something",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
				},
				{
					Name:  "sidecar-sidecar1",
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				},
				{
					Name:  "injected-sidecar",
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				},
			},
		},
	}

	d := test.Data{
		Pods:     []*corev1.Pod{pod},
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{sidecarTask},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	c := testAssets.Controller
	clients := testAssets.Clients

	reconcileErr := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun))

	// We do not expect an error
	if reconcileErr != nil {
		t.Errorf("Expected no error to be returned by reconciler: %v", reconcileErr)
	}

	retrievedPod, err := clients.Kube.CoreV1().Pods(pod.Namespace).Get(testAssets.Ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("error retrieving pod: %s", err)
	}

	if len(retrievedPod.Spec.Containers) != 3 {
		t.Fatalf("expected pod with two containers")
	}

	// check that injected sidecar is replaced with nop image
	if d := cmp.Diff(images.NopImage, retrievedPod.Spec.Containers[2].Image); d != "" {
		t.Errorf("expected injected sidecar image to be replaced with nop image %s", diff.PrintWantGot(d))
	}

	// Get the updated TaskRun.
	reconciledRun, err := clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Error getting updated TaskRun after reconcile: %v", err)
	}

	// Verify that the injected sidecar isn't present in the TaskRun's status.
	for _, sc := range reconciledRun.Status.Sidecars {
		if sc.Container == "injected-sidecar" {
			t.Errorf("expected not to find injected-sidecar in TaskRun status, but found %v", sc)
		}
	}
}

func Test_validateTaskSpecRequestResources_ValidResources(t *testing.T) {
	tcs := []struct {
		name     string
		taskSpec *v1.TaskSpec
	}{{
		name: "no requested resources",
		taskSpec: &v1.TaskSpec{
			Steps: []v1.Step{
				{
					Image:   "image",
					Command: []string{"cmd"},
				},
			},
			StepTemplate: &v1.StepTemplate{
				ComputeResources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
					},
				},
			},
		},
	}, {
		name: "no limit configured",
		taskSpec: &v1.TaskSpec{
			Steps: []v1.Step{{
				Image:   "image",
				Command: []string{"cmd"},
				ComputeResources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("4Gi"),
					},
				},
			}},
		},
	}, {
		name: "request less or equal than step limit but larger than steptemplate limit",
		taskSpec: &v1.TaskSpec{
			Steps: []v1.Step{{
				Image:   "image",
				Command: []string{"cmd"},
				ComputeResources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("4Gi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
					},
				},
			}},
			StepTemplate: &v1.StepTemplate{
				ComputeResources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("4"),
						corev1.ResourceMemory: resource.MustParse("4Gi"),
					},
				},
			},
		},
	}, {
		name: "request less or equal than step limit",
		taskSpec: &v1.TaskSpec{
			Steps: []v1.Step{{
				Image:   "image",
				Command: []string{"cmd"},
				ComputeResources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("4Gi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
					},
				},
			}},
		},
	}, {
		name: "request less or equal than steptemplate limit",
		taskSpec: &v1.TaskSpec{
			Steps: []v1.Step{{
				Image:   "image",
				Command: []string{"cmd"},
				ComputeResources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("4Gi"),
					},
				},
			}},
			StepTemplate: &v1.StepTemplate{
				ComputeResources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
					},
				},
			},
		},
	}}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateTaskSpecRequestResources(tc.taskSpec); err != nil {
				t.Fatalf("Expected to see error when validating invalid TaskSpec resources but saw none")
			}
		})
	}
}

func Test_validateTaskSpecRequestResources_InvalidResources(t *testing.T) {
	tcs := []struct {
		name     string
		taskSpec *v1.TaskSpec
	}{{
		name: "step request larger than step limit",
		taskSpec: &v1.TaskSpec{
			Steps: []v1.Step{{
				Image:   "image",
				Command: []string{"cmd"},
				ComputeResources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("4Gi"),
					},
				},
			}},
		},
	}, {
		name: "step request larger than steptemplate limit",
		taskSpec: &v1.TaskSpec{
			Steps: []v1.Step{{
				Image:   "image",
				Command: []string{"cmd"},
				ComputeResources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("8Gi"),
					},
				},
			}},
			StepTemplate: &v1.StepTemplate{
				ComputeResources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("8"),
						corev1.ResourceMemory: resource.MustParse("4Gi"),
					},
				},
			},
		},
	}}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateTaskSpecRequestResources(tc.taskSpec); err == nil {
				t.Fatalf("Expected to see error when validating invalid TaskSpec resources but saw none")
			}
		})
	}
}

func podVolumeMounts(idx, totalSteps int) []corev1.VolumeMount {
	var mnts []corev1.VolumeMount
	mnts = append(mnts, corev1.VolumeMount{
		Name:      "tekton-internal-bin",
		MountPath: "/tekton/bin",
		ReadOnly:  true,
	})
	for i := range totalSteps {
		mnts = append(mnts, corev1.VolumeMount{
			Name:      fmt.Sprintf("tekton-internal-run-%d", i),
			MountPath: filepath.Join("/tekton/run", strconv.Itoa(i)),
			ReadOnly:  i != idx,
		})
	}
	if idx == 0 {
		mnts = append(mnts, corev1.VolumeMount{
			Name:      "tekton-internal-downward",
			MountPath: "/tekton/downward",
			ReadOnly:  true,
		})
	}
	mnts = append(mnts, corev1.VolumeMount{
		Name:      fmt.Sprintf("tekton-creds-init-home-%d", idx),
		MountPath: "/tekton/creds",
	})
	mnts = append(mnts, corev1.VolumeMount{
		Name:      "tekton-internal-workspace",
		MountPath: workspaceDir,
	})
	mnts = append(mnts, corev1.VolumeMount{
		Name:      "tekton-internal-home",
		MountPath: "/tekton/home",
	})
	mnts = append(mnts, corev1.VolumeMount{
		Name:      "tekton-internal-results",
		MountPath: "/tekton/results",
	})
	mnts = append(mnts, corev1.VolumeMount{
		Name:      "tekton-internal-steps",
		MountPath: "/tekton/steps",
		ReadOnly:  true,
	})
	mnts = append(mnts, corev1.VolumeMount{
		Name:      "tekton-internal-artifacts",
		MountPath: "/tekton/artifacts",
	})
	return mnts
}

func podArgs(cmd string, stdoutPath string, stderrPath string, additionalArgs []string, idx int) []string {
	args := []string{
		"-wait_file",
	}
	if idx == 0 {
		args = append(args, "/tekton/downward/ready", "-wait_file_content")
	} else {
		args = append(args, fmt.Sprintf("/tekton/run/%d/out", idx-1))
	}
	args = append(args,
		"-post_file",
		fmt.Sprintf("/tekton/run/%d/out", idx),
		"-termination_path",
		"/tekton/termination",
		"-step_metadata_dir",
		fmt.Sprintf("/tekton/run/%d/status", idx),
	)
	if stdoutPath != "" {
		args = append(args, "-stdout_path", stdoutPath)
	}
	if stderrPath != "" {
		args = append(args, "-stderr_path", stderrPath)
	}
	args = append(args,
		"-entrypoint",
		cmd,
		"--",
	)

	args = append(args, additionalArgs...)

	return args
}

func podObjectMeta(name, taskName, taskRunName, taskRunUID, ns string) metav1.ObjectMeta {
	trueB := true
	om := metav1.ObjectMeta{
		Name:      name,
		Namespace: ns,
		Annotations: map[string]string{
			podconvert.ReleaseAnnotation: fakeVersion,
		},
		Labels: map[string]string{
			pipeline.TaskRunLabelKey:       taskRunName,
			pipeline.TaskRunUIDLabelKey:    taskRunUID,
			"app.kubernetes.io/managed-by": "tekton-pipelines",
		},
		OwnerReferences: []metav1.OwnerReference{{
			Kind:               "TaskRun",
			Name:               taskRunName,
			Controller:         &trueB,
			BlockOwnerDeletion: &trueB,
			APIVersion:         currentAPIVersion,
			UID:                types.UID(taskRunUID),
		}},
	}

	if taskName != "" {
		om.Labels[pipeline.TaskLabelKey] = taskName
	}

	return om
}

type stepForExpectedPod struct {
	name            string
	image           string
	cmd             string
	args            []string
	envVars         map[string]string
	workingDir      string
	securityContext *corev1.SecurityContext
	stdoutPath      string
	stderrPath      string
}

func expectedPod(podName, taskName, taskRunName, taskRunUID, ns, saName string, extraVolumes []corev1.Volume, steps []stepForExpectedPod) *corev1.Pod {
	stepNames := make([]string, 0, len(steps))
	for _, s := range steps {
		stepNames = append(stepNames, "step-"+s.name)
	}
	p := &corev1.Pod{
		ObjectMeta: podObjectMeta(podName, taskName, taskRunName, taskRunUID, ns),
		Spec: corev1.PodSpec{
			Volumes: []corev1.Volume{
				workspaceVolume,
				homeVolume,
				resultsVolume,
				artifactsVolume,
				stepsVolume,
				binVolume,
				downwardVolume,
			},
			InitContainers:        []corev1.Container{placeToolsInitContainer(stepNames)},
			RestartPolicy:         corev1.RestartPolicyNever,
			ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			ServiceAccountName:    saName,
		},
	}

	for idx, s := range steps {
		p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{
			Name:         fmt.Sprintf("tekton-creds-init-home-%d", idx),
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
		})
		p.Spec.Volumes = append(p.Spec.Volumes, runVolume(idx))

		stepContainer := corev1.Container{
			Image:                  s.image,
			Name:                   "step-" + s.name,
			Command:                []string{entrypointLocation},
			VolumeMounts:           podVolumeMounts(idx, len(steps)),
			TerminationMessagePath: "/tekton/termination",
		}
		stepContainer.Args = podArgs(s.cmd, s.stdoutPath, s.stderrPath, s.args, idx)

		for k, v := range s.envVars {
			stepContainer.Env = append(stepContainer.Env, corev1.EnvVar{
				Name:  k,
				Value: v,
			})
		}

		if s.workingDir != "" {
			stepContainer.WorkingDir = s.workingDir
		}

		if s.securityContext != nil {
			stepContainer.SecurityContext = s.securityContext
		}

		p.Spec.Containers = append(p.Spec.Containers, stepContainer)
	}

	p.Spec.Volumes = append(p.Spec.Volumes, extraVolumes...)

	return p
}

func objectMeta(name, ns string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Name:        name,
		Namespace:   ns,
		Labels:      map[string]string{},
		Annotations: map[string]string{},
	}
}

func TestReconcile_validateLargerResultsSidecarLogs_invalid(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-larger-results-sidecar-logs
  namespace: foo
spec:
  taskSpec:
    results:
      - name: result1
    steps:
    - script: echo foo >> $(results.result1.path)
      image: myimage
      name: mycontainer
status:
  taskSpec:
    results:
      - name: result1
    steps:
    - script: echo foo >> $(results.result1.path)
      image: myimage
      name: mycontainer
`)

	taskruns := []*v1.TaskRun{
		taskRun,
	}

	for _, tc := range []struct {
		name          string
		taskRun       *v1.TaskRun
		maxResultSize string
		expectError   bool
		reason        string
	}{{
		name:          "taskrun results too large",
		taskRun:       taskRun,
		maxResultSize: "1",
		expectError:   false,
		reason:        "TaskRunResultLargerThanAllowedLimit",
	}, {
		name:          "taskrun results bad json",
		taskRun:       taskRun,
		maxResultSize: "4096",
		expectError:   true,
		reason:        "Running",
	}} {
		t.Run(tc.name, func(t *testing.T) {
			d := test.Data{
				TaskRuns: taskruns,
				Tasks:    []*v1.Task{},
				ConfigMaps: []*corev1.ConfigMap{{
					ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetFeatureFlagsConfigName()},
					Data: map[string]string{
						"results-from":    config.ResultExtractionMethodSidecarLogs,
						"max-result-size": tc.maxResultSize,
					},
				}},
			}
			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			clientset := fakekubeclientset.NewSimpleClientset()
			pod := &corev1.Pod{
				TypeMeta: metav1.TypeMeta{
					Kind:       "Pod",
					APIVersion: "v1",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-taskrun-larger-results-sidecar-logs-pod",
					Namespace: "foo",
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "sidecar-tekton-log-results",
							Image: "image",
						},
					},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodRunning,
				},
			}
			pod, err := clientset.CoreV1().Pods(pod.Namespace).Create(t.Context(), pod, metav1.CreateOptions{})
			if err != nil {
				t.Errorf("Error occurred while creating pod %s: %s", pod.Name, err.Error())
			}
			createServiceAccount(t, testAssets, tc.taskRun.Spec.ServiceAccountName, tc.taskRun.Namespace)

			// Reconcile the TaskRun.  This creates a Pod.
			err = testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(tc.taskRun))
			if err != nil && tc.expectError == false {
				t.Errorf("did not expect to get an error but got %v", err)
			} else if err == nil && tc.expectError == true {
				t.Error("expected to get an error but did not")
			}

			tr, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(tc.taskRun.Namespace).Get(testAssets.Ctx, tc.taskRun.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("getting updated taskrun: %v", err)
			}
			condition := tr.Status.GetCondition(apis.ConditionSucceeded)
			if condition.Type != apis.ConditionSucceeded || condition.Reason != tc.reason {
				t.Errorf("Expected TaskRun to terminate with %s reason. Final conditions were:\n%#v", tc.reason, tr.Status.Conditions)
			}
		})
	}
}

func TestReconcile_TaskRunWithParam_Enum_valid(t *testing.T) {
	taskRunWithParamValid := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-with-param-enum-valid
  namespace: foo
spec:
  params:
    - name: param1
      value: v1
  taskRef:
    name: test-task-param-enum
`)

	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRunWithParamValid},
		Tasks:    []*v1.Task{simpleTaskWithParamEnum},
		ConfigMaps: []*corev1.ConfigMap{{
			ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetFeatureFlagsConfigName()},
			Data: map[string]string{
				"enable-param-enum": "true",
			},
		}},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, taskRunWithParamValid.Spec.ServiceAccountName, taskRunWithParamValid.Namespace)

	// Reconcile the TaskRun
	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRunWithParamValid)); err == nil {
		t.Error("wanted a wrapped requeue error, but got nil.")
	} else if ok, _ := controller.IsRequeueKey(err); !ok {
		t.Errorf("expected no error. Got error %v", err)
	}

	tr, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(taskRunWithParamValid.Namespace).Get(testAssets.Ctx, taskRunWithParamValid.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting updated taskrun: %v", err)
	}
	condition := tr.Status.GetCondition(apis.ConditionSucceeded)
	if condition.Type != apis.ConditionSucceeded || condition.Reason == string(corev1.ConditionFalse) {
		t.Errorf("Expected TaskRun to succeed but it did not. Final conditions were:\n%#v", tr.Status.Conditions)
	}
}

func TestReconcile_TaskRunWithParam_Enum_invalid(t *testing.T) {
	taskRunWithParamInvalid := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-with-param-enum-invalid
  namespace: foo
spec:
  params:
    - name: param1
      value: invalid
  taskRef:
    name: test-task-param-enum
`)

	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRunWithParamInvalid},
		Tasks:    []*v1.Task{simpleTaskWithParamEnum},
		ConfigMaps: []*corev1.ConfigMap{{
			ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetFeatureFlagsConfigName()},
			Data: map[string]string{
				"enable-param-enum": "true",
			},
		}},
	}

	expectedErr := errors.New("param `param1` value: invalid is not in the enum list")
	expectedFailureReason := "InvalidParamValue"
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, taskRunWithParamInvalid.Spec.ServiceAccountName, taskRunWithParamInvalid.Namespace)

	// Reconcile the TaskRun
	err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRunWithParamInvalid))
	if d := cmp.Diff(expectedErr.Error(), strings.TrimSuffix(err.Error(), "\n\n")); d != "" {
		t.Errorf("Expected: %v, but Got: %v", expectedErr, err)
	}
	tr, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(taskRunWithParamInvalid.Namespace).Get(testAssets.Ctx, taskRunWithParamInvalid.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Error getting updated taskrun: %v", err)
	}
	condition := tr.Status.GetCondition(apis.ConditionSucceeded)
	if condition.Type != apis.ConditionSucceeded || condition.Status != corev1.ConditionFalse || condition.Reason != expectedFailureReason {
		t.Errorf("Expected TaskRun to fail with reason \"%s\" but it did not. Final conditions were:\n%#v", expectedFailureReason, tr.Status.Conditions)
	}
}

func TestReconcile_validateTaskRunResults_valid(t *testing.T) {
	taskRunResultsTypeMatched := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-results-type-valid
  namespace: foo
spec:
  taskRef:
    name: test-results-task
status:
  taskResults:
    - name: aResult
      type: array
      value: aResultValue
`)

	taskRunResultsObjectValid := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-results-object-valid
  namespace: foo
spec:
  taskRef:
    name: test-results-task
status:
  taskResults:
    - name: objectResult
      type: object
      value:
        url: abc
        commit: xyz
`)

	taskruns := []*v1.TaskRun{
		taskRunResultsTypeMatched, taskRunResultsObjectValid,
	}

	d := test.Data{
		TaskRuns: taskruns,
		Tasks:    []*v1.Task{resultsTask},
		ConfigMaps: []*corev1.ConfigMap{{
			ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetFeatureFlagsConfigName()},
			Data: map[string]string{
				"enable-api-fields": config.AlphaAPIFields,
			},
		}},
	}
	for _, tc := range []struct {
		name    string
		taskRun *v1.TaskRun
	}{{
		name:    "taskrun results type valid",
		taskRun: taskRunResultsTypeMatched,
	}, {
		name:    "taskrun results object valid",
		taskRun: taskRunResultsObjectValid,
	}} {
		t.Run(tc.name, func(t *testing.T) {
			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			createServiceAccount(t, testAssets, tc.taskRun.Spec.ServiceAccountName, tc.taskRun.Namespace)

			// Reconcile the TaskRun.  This creates a Pod.
			if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(tc.taskRun)); err == nil {
				t.Error("Wanted a wrapped requeue error, but got nil.")
			} else if ok, _ := controller.IsRequeueKey(err); !ok {
				t.Errorf("Error reconciling TaskRun. Got error %v", err)
			}

			tr, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(tc.taskRun.Namespace).Get(testAssets.Ctx, tc.taskRun.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("getting updated taskrun: %v", err)
			}
			condition := tr.Status.GetCondition(apis.ConditionSucceeded)
			if condition.Type != apis.ConditionSucceeded || condition.Reason != "Running" {
				t.Errorf("Expected TaskRun to succeed but it did not. Final conditions were:\n%#v", tr.Status.Conditions)
			}
		})
	}
}

func TestReconcile_validateTaskRunResults_invalid(t *testing.T) {
	taskRunResultsTypeMismatched := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-results-type-mismatched
  namespace: foo
spec:
  taskRef:
    name: test-results-task
status:
  results:
    - name: aResult
      type: string
      value: aResultValue
    - name: objectResult
      type: string
      value: objectResultValue
`)

	taskRunResultsObjectMissKey := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-results-object-miss-key
  namespace: foo
spec:
  taskRef:
    name: test-results-task
status:
  results:
    - name: aResult
      type: array
      value:
       - "1"
       - "2"
    - name: objectResult
      type: object
      value:
        url: abc
`)

	taskruns := []*v1.TaskRun{
		taskRunResultsTypeMismatched, taskRunResultsObjectMissKey,
	}

	d := test.Data{
		TaskRuns: taskruns,
		Tasks:    []*v1.Task{resultsTask},
		ConfigMaps: []*corev1.ConfigMap{{
			ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetFeatureFlagsConfigName()},
			Data: map[string]string{
				"enable-api-fields": config.AlphaAPIFields,
			},
		}},
	}
	for _, tc := range []struct {
		name             string
		taskRun          *v1.TaskRun
		wantFailedReason string
		expectedError    error
		expectedResults  []v1.TaskRunResult
	}{{
		name:             "taskrun results type mismatched",
		taskRun:          taskRunResultsTypeMismatched,
		wantFailedReason: v1.TaskRunReasonFailedValidation.String(),
		expectedError:    errors.New("Provided results don't match declared results; may be invalid JSON or missing result declaration:  \"aResult\": task result is expected to be \"array\" type but was initialized to a different type \"string\", \"objectResult\": task result is expected to be \"object\" type but was initialized to a different type \"string\""),
		expectedResults:  nil,
	}, {
		name:             "taskrun results object miss key",
		taskRun:          taskRunResultsObjectMissKey,
		wantFailedReason: v1.TaskRunReasonFailedValidation.String(),
		expectedError:    errors.New("missing keys for these results which are required in TaskResult's properties map[objectResult:[commit]]"),
		expectedResults: []v1.TaskRunResult{
			{
				Name:  "aResult",
				Type:  "array",
				Value: *v1.NewStructuredValues("1", "2"),
			}, {
				Name:  "objectResult",
				Type:  "object",
				Value: *v1.NewObject(map[string]string{"url": "abc"}),
			},
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			createServiceAccount(t, testAssets, tc.taskRun.Spec.ServiceAccountName, tc.taskRun.Namespace)

			err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(tc.taskRun))
			if d := cmp.Diff(strings.TrimSuffix(err.Error(), "\n\n"), tc.expectedError.Error()); d != "" {
				t.Errorf("Expected: %v, but Got: %v", tc.expectedError, err)
			}
			tr, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(tc.taskRun.Namespace).Get(testAssets.Ctx, tc.taskRun.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("getting updated taskrun: %v", err)
			}
			if d := cmp.Diff(tc.expectedResults, tr.Status.Results); d != "" {
				t.Errorf("got unexpected results %s", diff.PrintWantGot(d))
			}
			condition := tr.Status.GetCondition(apis.ConditionSucceeded)
			if condition.Type != apis.ConditionSucceeded || condition.Status != corev1.ConditionFalse || condition.Reason != tc.wantFailedReason {
				t.Errorf("Expected TaskRun to fail with reason \"%s\" but it did not. Final conditions were:\n%#v", tc.wantFailedReason, tr.Status.Conditions)
			}
		})
	}
}

func TestReconcile_ReplacementsInStatusTaskSpec(t *testing.T) {
	task := parse.MustParseV1Task(t, `
metadata:
  name: test-task-with-replacements
  namespace: foo
spec:
  params:
  - default: mydefault
    name: myarg
    type: string
  steps:
  - script: echo $(inputs.params.myarg)
    image: myimage
    name: mycontainer
`)
	tr := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-with-replacements
  namespace: foo
spec:
  params:
  - name: myarg
    value: foo
  taskRef:
    name: test-task-with-replacements
status:
  podName: the-pod
`)

	expectedStatusSpec := &v1.TaskSpec{
		Params: []v1.ParamSpec{{
			Name:    "myarg",
			Default: v1.NewStructuredValues("mydefault"),
			Type:    v1.ParamTypeString,
		}},
		Steps: []v1.Step{{
			Script: "echo foo",
			Image:  "myimage",
			Name:   "mycontainer",
		}},
	}

	d := test.Data{
		TaskRuns: []*v1.TaskRun{tr},
		Tasks:    []*v1.Task{task},
		Pods: []*corev1.Pod{{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "foo",
				Name:      "the-pod",
			},
		}},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()

	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(tr)); err == nil {
		t.Error("Wanted a wrapped requeue error, but got nil.")
	} else if ok, _ := controller.IsRequeueKey(err); !ok {
		t.Errorf("expected no error. Got error %v", err)
	}

	updatedTR, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).Get(testAssets.Ctx, tr.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting updated taskrun: %v", err)
	}

	if d := cmp.Diff(expectedStatusSpec, updatedTR.Status.TaskSpec); d != "" {
		t.Errorf("expected Status.TaskSpec to match, but differed: %s", diff.PrintWantGot(d))
	}
}

func TestReconcile_verifyResolved_V1beta1Task_NoError(t *testing.T) {
	resolverName := "foobar"
	ts := parse.MustParseV1beta1Task(t, `
metadata:
  name: test-task
  namespace: foo
spec:
  params:
  - default: mydefault
    name: myarg
    type: string
  steps:
  - script: echo $(inputs.params.myarg)
    image: myimage
    name: mycontainer
`)

	signer, _, vps := test.SetupMatchAllVerificationPolicies(t, ts.Namespace)
	signedTask, err := test.GetSignedV1beta1Task(ts, signer, "test-task")
	if err != nil {
		t.Fatal("fail to sign task", err)
	}
	signedTaskBytes, err := yaml.Marshal(signedTask)
	if err != nil {
		t.Fatal("fail to marshal task", err)
	}

	noMatchPolicy := []*v1alpha1.VerificationPolicy{{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "no-match",
			Namespace: ts.Namespace,
		},
		Spec: v1alpha1.VerificationPolicySpec{
			Resources: []v1alpha1.ResourcePattern{{Pattern: "no-match"}},
		},
	}}
	// warnPolicy doesn't contain keys so it will fail verification but doesn't fail the run
	warnPolicy := []*v1alpha1.VerificationPolicy{{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "warn-policy",
			Namespace: ts.Namespace,
		},
		Spec: v1alpha1.VerificationPolicySpec{
			Resources: []v1alpha1.ResourcePattern{{Pattern: ".*"}},
			Mode:      v1alpha1.ModeWarn,
		},
	}}
	tr := parse.MustParseV1TaskRun(t, fmt.Sprintf(`
metadata:
  name: test-taskrun
  namespace: foo
spec:
  params:
  - name: myarg
    value: foo
  taskRef:
    resolver: %s
  serviceAccountName: default
status:
  podName: the-pod
`, resolverName))

	failNoMatchCondition := &apis.Condition{
		Type:    trustedresources.ConditionTrustedResourcesVerified,
		Status:  corev1.ConditionFalse,
		Message: fmt.Sprintf("failed to get matched policies: %s: no matching policies are found for resource: %s against source: %s", trustedresources.ErrNoMatchedPolicies, ts.Name, ""),
	}
	passCondition := &apis.Condition{
		Type:   trustedresources.ConditionTrustedResourcesVerified,
		Status: corev1.ConditionTrue,
	}
	failNoKeysCondition := &apis.Condition{
		Type:    trustedresources.ConditionTrustedResourcesVerified,
		Status:  corev1.ConditionFalse,
		Message: fmt.Sprintf("failed to get verifiers for resource %s from namespace %s: %s", ts.Name, ts.Namespace, verifier.ErrEmptyPublicKeys),
	}
	testCases := []struct {
		name                          string
		task                          []*v1.Task
		noMatchPolicy                 string
		verificationPolicies          []*v1alpha1.VerificationPolicy
		wantTrustedResourcesCondition *apis.Condition
	}{
		{
			name:                          "ignore no match policy",
			noMatchPolicy:                 config.IgnoreNoMatchPolicy,
			verificationPolicies:          noMatchPolicy,
			wantTrustedResourcesCondition: nil,
		}, {
			name:                          "warn no match policy",
			noMatchPolicy:                 config.WarnNoMatchPolicy,
			verificationPolicies:          noMatchPolicy,
			wantTrustedResourcesCondition: failNoMatchCondition,
		}, {
			name:                          "pass enforce policy",
			noMatchPolicy:                 config.FailNoMatchPolicy,
			verificationPolicies:          vps,
			wantTrustedResourcesCondition: passCondition,
		}, {
			name:                          "only fail warn policy",
			noMatchPolicy:                 config.FailNoMatchPolicy,
			verificationPolicies:          warnPolicy,
			wantTrustedResourcesCondition: failNoKeysCondition,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cms := []*corev1.ConfigMap{
				{
					ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
					Data: map[string]string{
						"trusted-resources-verification-no-match-policy": tc.noMatchPolicy,
					},
				},
			}
			rr := getResolvedResolutionRequest(t, resolverName, signedTaskBytes, tr.Namespace, tr.Name)
			d := test.Data{
				TaskRuns:             []*v1.TaskRun{tr},
				ConfigMaps:           cms,
				VerificationPolicies: tc.verificationPolicies,
				ResolutionRequests:   []*resolutionv1beta1.ResolutionRequest{&rr},
			}

			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			createServiceAccount(t, testAssets, tr.Spec.ServiceAccountName, tr.Namespace)
			err = testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(tr))

			if ok, _ := controller.IsRequeueKey(err); !ok {
				t.Errorf("Error reconciling TaskRun. Got error %v", err)
			}
			reconciledRun, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).Get(testAssets.Ctx, tr.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("getting updated taskrun: %v", err)
			}
			condition := reconciledRun.Status.GetCondition(apis.ConditionSucceeded)
			if condition == nil || condition.Status != corev1.ConditionUnknown {
				t.Errorf("Expected fresh TaskRun to have in progress status, but had %v", condition)
			}
			if condition != nil && condition.Reason != v1beta1.TaskRunReasonRunning.String() {
				t.Errorf("Expected reason %q but was %s", v1beta1.TaskRunReasonRunning.String(), condition.Reason)
			}
			gotVerificationCondition := reconciledRun.Status.GetCondition(trustedresources.ConditionTrustedResourcesVerified)
			if d := cmp.Diff(tc.wantTrustedResourcesCondition, gotVerificationCondition, ignoreLastTransitionTime); d != "" {
				t.Error(diff.PrintWantGot(d))
			}
		})
	}
}

func TestReconcile_verifyResolved_V1beta1Task_Error(t *testing.T) {
	resolverName := "foobar"
	unsignedTask := parse.MustParseV1beta1Task(t, `
metadata:
  name: test-task
  namespace: foo
spec:
  params:
  - default: mydefault
    name: myarg
    type: string
  steps:
  - script: echo $(inputs.params.myarg)
    image: myimage
    name: mycontainer
`)
	unsignedTaskBytes, err := yaml.Marshal(unsignedTask)
	if err != nil {
		t.Fatal("fail to marshal task", err)
	}

	signer, _, vps := test.SetupMatchAllVerificationPolicies(t, unsignedTask.Namespace)
	signedTask, err := test.GetSignedV1beta1Task(unsignedTask, signer, "test-task")
	if err != nil {
		t.Fatal("fail to sign task", err)
	}

	modifiedTask := signedTask.DeepCopy()
	if modifiedTask.Annotations == nil {
		modifiedTask.Annotations = make(map[string]string)
	}
	modifiedTask.Annotations["random"] = "attack"
	modifiedTaskBytes, err := yaml.Marshal(modifiedTask)
	if err != nil {
		t.Fatal("fail to marshal task", err)
	}

	cms := []*corev1.ConfigMap{
		{
			ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
			Data: map[string]string{
				"trusted-resources-verification-no-match-policy": config.FailNoMatchPolicy,
				"enable-tekton-oci-bundles":                      "true",
			},
		},
	}
	tr := parse.MustParseV1TaskRun(t, fmt.Sprintf(`
metadata:
  name: test-taskrun
  namespace: foo
spec:
  params:
  - name: myarg
    value: foo
  taskRef:
    resolver: %s
    name: test-task
status:
  podName: the-pod
`, resolverName))
	testCases := []struct {
		name      string
		taskBytes []byte
	}{
		{
			name:      "unsigned task fails verification",
			taskBytes: unsignedTaskBytes,
		},
		{
			name:      "modified task fails verification",
			taskBytes: modifiedTaskBytes,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			rr := getResolvedResolutionRequest(t, resolverName, tc.taskBytes, tr.Namespace, tr.Name)
			d := test.Data{
				TaskRuns:             []*v1.TaskRun{tr},
				ConfigMaps:           cms,
				VerificationPolicies: vps,
				ResolutionRequests:   []*resolutionv1beta1.ResolutionRequest{&rr},
			}

			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			createServiceAccount(t, testAssets, tr.Spec.ServiceAccountName, tr.Namespace)
			err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(tr))

			if !errors.Is(err, trustedresources.ErrResourceVerificationFailed) {
				t.Errorf("Reconcile got %v but want %v", err, trustedresources.ErrResourceVerificationFailed)
			}
			reconciledRun, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).Get(testAssets.Ctx, tr.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("getting updated taskrun: %v", err)
			}
			condition := reconciledRun.Status.GetCondition(apis.ConditionSucceeded)
			if condition.Type != apis.ConditionSucceeded || condition.Status != corev1.ConditionFalse || condition.Reason != v1.TaskRunReasonResourceVerificationFailed.String() {
				t.Errorf("Expected TaskRun to fail with reason \"%s\" but it did not. Final conditions were:\n%#v", podconvert.ReasonResourceVerificationFailed, tr.Status.Conditions)
			}
			gotVerificationCondition := reconciledRun.Status.GetCondition(trustedresources.ConditionTrustedResourcesVerified)
			if gotVerificationCondition == nil || gotVerificationCondition.Status != corev1.ConditionFalse {
				t.Errorf("Expected to have false condition, but had %v", gotVerificationCondition)
			}
		})
	}
}

func TestReconcile_verifyResolved_V1Task_NoError(t *testing.T) {
	resolverName := "foobar"
	ts := parse.MustParseV1Task(t, `
metadata:
  name: test-task
  namespace: foo
spec:
  params:
  - default: mydefault
    name: myarg
    type: string
  steps:
  - script: echo $(params.myarg)
    image: myimage
    name: mycontainer
`)

	signer, _, vps := test.SetupMatchAllVerificationPolicies(t, ts.Namespace)
	signedTask, err := getSignedV1Task(ts, signer, "test-task")
	if err != nil {
		t.Fatal("fail to sign task", err)
	}
	signedTaskBytes, err := yaml.Marshal(signedTask)
	if err != nil {
		t.Fatal("fail to marshal task", err)
	}

	noMatchPolicy := []*v1alpha1.VerificationPolicy{{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "no-match",
			Namespace: ts.Namespace,
		},
		Spec: v1alpha1.VerificationPolicySpec{
			Resources: []v1alpha1.ResourcePattern{{Pattern: "no-match"}},
		},
	}}
	// warnPolicy doesn't contain keys so it will fail verification but doesn't fail the run
	warnPolicy := []*v1alpha1.VerificationPolicy{{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "warn-policy",
			Namespace: ts.Namespace,
		},
		Spec: v1alpha1.VerificationPolicySpec{
			Resources: []v1alpha1.ResourcePattern{{Pattern: ".*"}},
			Mode:      v1alpha1.ModeWarn,
		},
	}}
	tr := parse.MustParseV1TaskRun(t, fmt.Sprintf(`
metadata:
  name: test-taskrun
  namespace: foo
spec:
  params:
  - name: myarg
    value: foo
  taskRef:
    resolver: %s
  serviceAccountName: default
status:
  podName: the-pod
`, resolverName))

	failNoMatchCondition := &apis.Condition{
		Type:    trustedresources.ConditionTrustedResourcesVerified,
		Status:  corev1.ConditionFalse,
		Message: fmt.Sprintf("failed to get matched policies: %s: no matching policies are found for resource: %s against source: %s", trustedresources.ErrNoMatchedPolicies, ts.Name, ""),
	}
	passCondition := &apis.Condition{
		Type:   trustedresources.ConditionTrustedResourcesVerified,
		Status: corev1.ConditionTrue,
	}
	failNoKeysCondition := &apis.Condition{
		Type:    trustedresources.ConditionTrustedResourcesVerified,
		Status:  corev1.ConditionFalse,
		Message: fmt.Sprintf("failed to get verifiers for resource %s from namespace %s: %s", ts.Name, ts.Namespace, verifier.ErrEmptyPublicKeys),
	}
	testCases := []struct {
		name                          string
		task                          []*v1beta1.Task
		noMatchPolicy                 string
		verificationPolicies          []*v1alpha1.VerificationPolicy
		wantTrustedResourcesCondition *apis.Condition
	}{
		{
			name:                          "ignore no match policy",
			noMatchPolicy:                 config.IgnoreNoMatchPolicy,
			verificationPolicies:          noMatchPolicy,
			wantTrustedResourcesCondition: nil,
		}, {
			name:                          "warn no match policy",
			noMatchPolicy:                 config.WarnNoMatchPolicy,
			verificationPolicies:          noMatchPolicy,
			wantTrustedResourcesCondition: failNoMatchCondition,
		}, {
			name:                          "pass enforce policy",
			noMatchPolicy:                 config.FailNoMatchPolicy,
			verificationPolicies:          vps,
			wantTrustedResourcesCondition: passCondition,
		}, {
			name:                          "only fail warn policy",
			noMatchPolicy:                 config.FailNoMatchPolicy,
			verificationPolicies:          warnPolicy,
			wantTrustedResourcesCondition: failNoKeysCondition,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cms := []*corev1.ConfigMap{
				{
					ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
					Data: map[string]string{
						"trusted-resources-verification-no-match-policy": tc.noMatchPolicy,
					},
				},
			}
			rr := getResolvedResolutionRequest(t, resolverName, signedTaskBytes, tr.Namespace, tr.Name)
			d := test.Data{
				TaskRuns:             []*v1.TaskRun{tr},
				ConfigMaps:           cms,
				VerificationPolicies: tc.verificationPolicies,
				ResolutionRequests:   []*resolutionv1beta1.ResolutionRequest{&rr},
			}

			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			createServiceAccount(t, testAssets, tr.Spec.ServiceAccountName, tr.Namespace)
			err = testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(tr))

			if ok, _ := controller.IsRequeueKey(err); !ok {
				t.Errorf("Error reconciling TaskRun. Got error %v", err)
			}
			reconciledRun, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).Get(testAssets.Ctx, tr.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("getting updated taskrun: %v", err)
			}
			condition := reconciledRun.Status.GetCondition(apis.ConditionSucceeded)
			if condition == nil || condition.Status != corev1.ConditionUnknown {
				t.Errorf("Expected fresh TaskRun to have in progress status, but had %v", condition)
			}
			if condition != nil && condition.Reason != v1beta1.TaskRunReasonRunning.String() {
				t.Errorf("Expected reason %q but was %s", v1beta1.TaskRunReasonRunning.String(), condition.Reason)
			}
			gotVerificationCondition := reconciledRun.Status.GetCondition(trustedresources.ConditionTrustedResourcesVerified)
			if d := cmp.Diff(tc.wantTrustedResourcesCondition, gotVerificationCondition, ignoreLastTransitionTime); d != "" {
				t.Error(diff.PrintWantGot(d))
			}
		})
	}
}

func TestReconcile_verifyResolved_V1Task_Error(t *testing.T) {
	resolverName := "foobar"
	unsignedTask := parse.MustParseV1Task(t, `
metadata:
  name: test-task
  namespace: foo
spec:
  params:
  - default: mydefault
    name: myarg
    type: string
  steps:
  - script: echo $(params.myarg)
    image: myimage
    name: mycontainer
`)
	unsignedTaskBytes, err := yaml.Marshal(unsignedTask)
	if err != nil {
		t.Fatal("fail to marshal task", err)
	}

	signer, _, vps := test.SetupMatchAllVerificationPolicies(t, unsignedTask.Namespace)
	signedTask, err := getSignedV1Task(unsignedTask, signer, "test-task")
	if err != nil {
		t.Fatal("fail to sign task", err)
	}

	modifiedTask := signedTask.DeepCopy()
	if modifiedTask.Annotations == nil {
		modifiedTask.Annotations = make(map[string]string)
	}
	modifiedTask.Annotations["random"] = "attack"
	modifiedTaskBytes, err := yaml.Marshal(modifiedTask)
	if err != nil {
		t.Fatal("fail to marshal task", err)
	}

	cms := []*corev1.ConfigMap{
		{
			ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
			Data: map[string]string{
				"trusted-resources-verification-no-match-policy": config.FailNoMatchPolicy,
				"enable-tekton-oci-bundles":                      "true",
			},
		},
	}
	tr := parse.MustParseV1TaskRun(t, fmt.Sprintf(`
metadata:
  name: test-taskrun
  namespace: foo
spec:
  params:
  - name: myarg
    value: foo
  taskRef:
    resolver: %s
    name: test-task
status:
  podName: the-pod
`, resolverName))
	testCases := []struct {
		name      string
		taskBytes []byte
	}{
		{
			name:      "unsigned task fails verification",
			taskBytes: unsignedTaskBytes,
		},
		{
			name:      "modified task fails verification",
			taskBytes: modifiedTaskBytes,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			rr := getResolvedResolutionRequest(t, resolverName, tc.taskBytes, tr.Namespace, tr.Name)
			d := test.Data{
				TaskRuns:             []*v1.TaskRun{tr},
				ConfigMaps:           cms,
				VerificationPolicies: vps,
				ResolutionRequests:   []*resolutionv1beta1.ResolutionRequest{&rr},
			}

			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			createServiceAccount(t, testAssets, tr.Spec.ServiceAccountName, tr.Namespace)
			err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(tr))

			if !errors.Is(err, trustedresources.ErrResourceVerificationFailed) {
				t.Errorf("Reconcile got %v but want %v", err, trustedresources.ErrResourceVerificationFailed)
			}
			reconciledRun, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).Get(testAssets.Ctx, tr.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("getting updated taskrun: %v", err)
			}
			condition := reconciledRun.Status.GetCondition(apis.ConditionSucceeded)
			if condition.Type != apis.ConditionSucceeded || condition.Status != corev1.ConditionFalse || condition.Reason != v1.TaskRunReasonResourceVerificationFailed.String() {
				t.Errorf("Expected TaskRun to fail with reason \"%s\" but it did not. Final conditions were:\n%#v", podconvert.ReasonResourceVerificationFailed, tr.Status.Conditions)
			}
			gotVerificationCondition := reconciledRun.Status.GetCondition(trustedresources.ConditionTrustedResourcesVerified)
			if gotVerificationCondition == nil || gotVerificationCondition.Status != corev1.ConditionFalse {
				t.Errorf("Expected to have false condition, but had %v", gotVerificationCondition)
			}
		})
	}
}

func TestIsConcurrentModificationError(t *testing.T) {
	tcs := []struct {
		description string
		err         error
		want        bool
	}{{
		description: "conflict error not concurrent modification",
		err:         k8serrors.NewConflict(schema.ParseGroupResource("foo"), "bar", errors.New("not concurrent modification")),
		want:        false,
	}, {
		description: "concurrent modification error",
		err:         k8serrors.NewConflict(schema.ParseGroupResource("foo"), "bar", errors.New(optimisticLockErrorMsg)),
		want:        true,
	}, {
		description: "not conflict error",
		err:         k8serrors.NewNotFound(schema.ParseGroupResource("foo"), "bar"),
		want:        false,
	}}
	for _, tc := range tcs {
		t.Run(tc.description, func(t *testing.T) {
			if isConcurrentModificationError(tc.err) != tc.want {
				t.Errorf("Unexpected concurrent modification error state")
			}
		})
	}
}

// getResolvedResolutionRequest is a helper function to return the ResolutionRequest and the data is filled with resourceBytes,
// the ResolutionRequest's name is generated by resolverName, namespace and runName.
func getResolvedResolutionRequest(t *testing.T, resolverName string, resourceBytes []byte, namespace string, runName string) resolutionv1beta1.ResolutionRequest {
	t.Helper()
	name, err := remoteresource.GenerateDeterministicNameFromSpec(resolverName, namespace+"/"+runName, &resolutionv1beta1.ResolutionRequestSpec{})
	if err != nil {
		t.Errorf("error generating name for %s/%s/%s: %v", resolverName, namespace, runName, err)
	}
	rr := resolutionv1beta1.ResolutionRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			CreationTimestamp: metav1.Time{Time: time.Now()},
		},
	}
	rr.Status.ResolutionRequestStatusFields.Data = base64.StdEncoding.Strict().EncodeToString(resourceBytes)
	rr.Status.MarkSucceeded()
	return rr
}

func getSignedV1Task(unsigned *v1.Task, signer signature.Signer, name string) (*v1.Task, error) {
	signed := unsigned.DeepCopy()
	signed.Name = name
	if signed.Annotations == nil {
		signed.Annotations = map[string]string{}
	}
	signature, err := signInterface(signer, signed)
	if err != nil {
		return nil, err
	}
	signed.Annotations[trustedresources.SignatureAnnotation] = base64.StdEncoding.EncodeToString(signature)
	return signed, nil
}

func signInterface(signer signature.Signer, i interface{}) ([]byte, error) {
	if signer == nil {
		return nil, errors.New("signer is nil")
	}
	b, err := json.Marshal(i)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	h.Write(b)

	sig, err := signer.SignMessage(bytes.NewReader(h.Sum(nil)))
	if err != nil {
		return nil, err
	}

	return sig, nil
}

func TestReconcile_TaskRun_UpdateLabelsAndAnnotations(t *testing.T) {
	taskRunCompleted := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-completed
  namespace: foo
  annotations:
    pipeline.tekton.dev/release: release-sha
spec:
  taskRef:
    name: test-task
status:
  completionTime: "2024-01-23T09:55:17Z"
  conditions:
  - lastTransitionTime: "2024-01-23T09:55:17Z"
    message: All Steps have completed executing
    reason: Succeeded
    status: "True"
    type: Succeeded
`)
	taskRunCancelled := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-cancelled
  namespace: foo
  annotations:
    pipeline.tekton.dev/release: release-sha
spec:
  status: TaskRunCancelled
  taskRef:
    name: test-task
status:
  conditions:
  - lastTransitionTime: "2024-01-23T11:19:24Z"
    reason: Pending
    status: Unknown
    type: Succeeded
`)
	taskruns := []*v1.TaskRun{taskRunCompleted, taskRunCancelled}
	d := test.Data{
		TaskRuns: taskruns,
		Tasks:    []*v1.Task{simpleTask},
	}
	for _, tc := range []struct {
		name            string
		taskRun         *v1.TaskRun
		wantAnnotations map[string]string
	}{{
		name:    "completed",
		taskRun: taskRunCompleted,
		wantAnnotations: map[string]string{
			// annotation not updated: the run is already terminal on entry, so the
			// release annotation is left frozen at its existing value
			"pipeline.tekton.dev/release": "release-sha",
		},
	}, {
		name:    "cancelled",
		taskRun: taskRunCancelled,
		wantAnnotations: map[string]string{
			// annotation always reflects the controller version that processed the run
			"pipeline.tekton.dev/release": fakeVersion,
		},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			c := testAssets.Controller
			clients := testAssets.Clients

			if err := c.Reconciler.Reconcile(testAssets.Ctx, getRunName(tc.taskRun)); err != nil {
				t.Errorf("expected no error. Got error %v", err)
			}

			tr, err := clients.Pipeline.TektonV1().TaskRuns(tc.taskRun.Namespace).Get(testAssets.Ctx, tc.taskRun.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("getting updated taskrun: %v", err)
			}

			annotations := tr.GetAnnotations()
			if d := cmp.Diff(tc.wantAnnotations, annotations); d != "" {
				t.Errorf("TaskRun annotations doesn't match %s", diff.PrintWantGot(d))
			}
		})
	}
}

// TestReconcile_SyncMetadataFailure verifies that when the deferred syncMetadata
// call fails (metadata Update returns an error), the error is propagated back
// from ReconcileKind and an error event is emitted.
func TestReconcile_SyncMetadataFailure(t *testing.T) {
	// Use a cancelled TaskRun so reconciliation is short but still mutates
	// metadata (release annotation is set for non-done runs).
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun-sync-fail
  namespace: foo
spec:
  status: TaskRunCancelled
  taskRef:
    name: test-task
status:
  conditions:
  - reason: Pending
    status: Unknown
    type: Succeeded
`)
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()

	// Make metadata Update fail.
	updateErr := errors.New("injected metadata update failure")
	testAssets.Clients.Pipeline.PrependReactor("update", "taskruns", func(action ktesting.Action) (bool, runtime.Object, error) {
		ua := action.(ktesting.UpdateAction)
		obj := ua.GetObject()
		// Only fail the metadata update (not status updates).
		if action.GetSubresource() == "" {
			return true, obj, updateErr
		}
		return false, nil, nil
	})

	err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun))
	if err == nil {
		t.Fatal("Expected error from Reconcile when syncMetadata fails, got nil")
	}
	if !strings.Contains(err.Error(), "injected metadata update failure") {
		t.Errorf("Expected error to contain syncMetadata failure, got: %v", err)
	}

	// Verify an error event was emitted by draining the recorder channel.
	foundErrorEvent := false
	for range 10 {
		select {
		case event := <-testAssets.Recorder.Events:
			if strings.Contains(event, "Warning") && strings.Contains(event, "injected metadata update failure") {
				foundErrorEvent = true
			}
		default:
		}
	}
	if !foundErrorEvent {
		t.Error("Expected a Warning error event from syncMetadata failure, but none was found")
	}
}

// TestReconcile_PodTemplateParameterSubstitution tests that PodTemplate parameters
// are properly substituted when a TaskRun is reconciled
func TestReconcile_PodTemplateParameterSubstitution(t *testing.T) {
	task := parse.MustParseV1Task(t, `
metadata:
  name: test-task
  namespace: foo
spec:
  params:
  - name: arch
    type: string
    default: amd64
  - name: region
    type: string
    default: us-west-1
  - name: selinuxuser
    type: string
    default: myuser
  - name: selinuxrole
    type: string
    default: myrole
  - name: gmsacredential
    type: string  
    default: mycredential
  - name: apparmor
    type: string
    default: localhost/myprofile
  - name: hostname
    type: string
    default: example.com
  - name: volumename
    type: string
    default: my-volume
  - name: disktype
    type: string
    default: hdd
  steps:
  - name: echo
    image: busybox
    script: echo hello
`)

	tr := parse.MustParseV1TaskRun(t, `
metadata:
  name: test-taskrun
  namespace: foo
spec:
  params:
  - name: arch
    value: arm64
  - name: region
    value: us-east-1
  - name: selinuxuser
    value: customuser
  - name: selinuxrole
    value: customrole
  - name: gmsacredential
    value: customcredential
  - name: apparmor
    value: localhost/customprofile
  - name: hostname
    value: custom.example.com
  - name: volumename
    value: custom-volume
  - name: disktype
    value: nvme
  taskRef:
    name: test-task
  podTemplate:
    nodeSelector:
      kubernetes.io/arch: $(params.arch)
      region: $(params.region)
    tolerations:
    - key: arch
      operator: Equal
      value: $(params.arch)
      effect: NoSchedule
    runtimeClassName: "gvisor-$(params.arch)"
    schedulerName: "custom-scheduler-$(params.region)"
    priorityClassName: "priority-$(params.arch)"
    imagePullSecrets:
    - name: "secret-$(params.region)"
    env:
    - name: ARCH
      value: $(params.arch)
    - name: REGION
      value: $(params.region)
    affinity:
      nodeAffinity:
        requiredDuringSchedulingIgnoredDuringExecution:
          nodeSelectorTerms:
          - matchExpressions:
            - key: disktype
              operator: In
              values:
              - $(params.disktype)
    dnsPolicy: ClusterFirst
    securityContext:
      seLinuxOptions:
        user: $(params.selinuxuser)
        role: $(params.selinuxrole)
        type: container_t
        level: s0:c123,c456
      windowsOptions:
        gmsaCredentialSpecName: $(params.gmsacredential)
        runAsUserName: $(params.arch)-user
      appArmorProfile:
        type: Localhost
        localhostProfile: $(params.apparmor)
      sysctls:
      - name: kernel.$(params.arch)
        value: $(params.region)
    hostAliases:
    - ip: "192.168.1.1"
      hostnames:
      - "$(params.hostname)"
      - "alias.$(params.hostname)"
    topologySpreadConstraints:
    - maxSkew: 1
      topologyKey: zone-$(params.region)
      whenUnsatisfiable: DoNotSchedule
      labelSelector:
        matchLabels:
          app: myapp-$(params.arch)
    dnsConfig:
      nameservers:
      - "8.8.8.8"
      - "$(params.arch).dns.example.com"
      searches:
      - "$(params.region).local"
      options:
      - name: ndots
        value: "2"
    volumes:
    - name: $(params.volumename)
      configMap:
        name: config-$(params.region)
    - name: secret-volume
      secret:
        secretName: secret-$(params.arch)
        items:
        - key: $(params.region)
          path: secret/$(params.arch)
    - name: projected-volume
      projected:
        sources:
        - configMap:
            name: projected-config-$(params.region)
        - secret:
            name: projected-secret-$(params.arch)
        - serviceAccountToken:
            audience: audience-$(params.region)
    - name: csi-volume
      csi:
        driver: csi.example.com
        nodePublishSecretRef:
          name: csi-secret-$(params.arch)
        volumeAttributes:
          foo: $(params.region)
`)

	d := test.Data{
		TaskRuns: []*v1.TaskRun{tr},
		Tasks:    []*v1.Task{task},
	}
	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()
	createServiceAccount(t, testAssets, "default", tr.Namespace)

	err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(tr))
	if err == nil {
		t.Errorf("Expected reconcile to return a requeue indicating the pod was created, but got nil")
	} else if ok, _ := controller.IsRequeueKey(err); !ok {
		t.Errorf("Expected a requeue error, got: %v", err)
	}

	// Get the created pod and verify parameter substitution
	pods, err := testAssets.Clients.Kube.CoreV1().Pods(tr.Namespace).List(testAssets.Ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("Error listing pods: %v", err)
	}

	if len(pods.Items) != 1 {
		t.Fatalf("Expected 1 pod to be created, got %d", len(pods.Items))
	}

	pod := pods.Items[0]

	// Verify nodeSelector substitution
	expectedNodeSelector := map[string]string{
		"kubernetes.io/arch": "arm64",
		"region":             "us-east-1",
	}
	if d := cmp.Diff(expectedNodeSelector, pod.Spec.NodeSelector); d != "" {
		t.Errorf("NodeSelector mismatch: %s", diff.PrintWantGot(d))
	}

	// Verify tolerations substitution
	expectedTolerations := []corev1.Toleration{{
		Key:      "arch",
		Operator: corev1.TolerationOpEqual,
		Value:    "arm64",
		Effect:   corev1.TaintEffectNoSchedule,
	}}
	if d := cmp.Diff(expectedTolerations, pod.Spec.Tolerations); d != "" {
		t.Errorf("Tolerations mismatch: %s", diff.PrintWantGot(d))
	}

	// Verify runtime class substitution
	expectedRuntimeClassName := "gvisor-arm64"
	if d := cmp.Diff(&expectedRuntimeClassName, pod.Spec.RuntimeClassName); d != "" {
		t.Errorf("RuntimeClassName mismatch: %s", diff.PrintWantGot(d))
	}

	// Verify scheduler name substitution
	expectedSchedulerName := "custom-scheduler-us-east-1"
	if d := cmp.Diff(expectedSchedulerName, pod.Spec.SchedulerName); d != "" {
		t.Errorf("SchedulerName mismatch: %s", diff.PrintWantGot(d))
	}

	// Verify priority class name substitution
	expectedPriorityClassName := "priority-arm64"
	if d := cmp.Diff(expectedPriorityClassName, pod.Spec.PriorityClassName); d != "" {
		t.Errorf("PriorityClassName mismatch: %s", diff.PrintWantGot(d))
	}

	// Verify image pull secrets substitution
	expectedImagePullSecrets := []corev1.LocalObjectReference{{
		Name: "secret-us-east-1",
	}}
	if d := cmp.Diff(expectedImagePullSecrets, pod.Spec.ImagePullSecrets); d != "" {
		t.Errorf("ImagePullSecrets mismatch: %s", diff.PrintWantGot(d))
	}

	// Verify environment variables substitution in all containers
	expectedEnvVars := []corev1.EnvVar{
		{Name: "ARCH", Value: "arm64"},
		{Name: "REGION", Value: "us-east-1"},
	}

	for _, container := range pod.Spec.Containers {
		// Find our added env vars
		var actualEnvVars []corev1.EnvVar
		for _, env := range container.Env {
			if env.Name == "ARCH" || env.Name == "REGION" {
				actualEnvVars = append(actualEnvVars, env)
			}
		}

		if d := cmp.Diff(expectedEnvVars, actualEnvVars); d != "" {
			t.Errorf("Environment variables mismatch in container %s: %s", container.Name, diff.PrintWantGot(d))
		}
	}

	// Verify affinity substitution
	expectedAffinity := &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{
					MatchExpressions: []corev1.NodeSelectorRequirement{{
						Key:      "disktype",
						Operator: corev1.NodeSelectorOpIn,
						Values:   []string{"nvme"},
					}},
				}},
			},
		},
	}
	if d := cmp.Diff(expectedAffinity, pod.Spec.Affinity); d != "" {
		t.Errorf("Affinity mismatch: %s", diff.PrintWantGot(d))
	}

	// Verify dnsPolicy substitution
	expectedDNSPolicy := corev1.DNSClusterFirst
	if d := cmp.Diff(expectedDNSPolicy, pod.Spec.DNSPolicy); d != "" {
		t.Errorf("DNSPolicy mismatch: %s", diff.PrintWantGot(d))
	}

	// Verify securityContext substitution (string fields only, excluding int/bool fields)
	expectedSecurityContext := &corev1.PodSecurityContext{
		SELinuxOptions: &corev1.SELinuxOptions{
			User:  "customuser",
			Role:  "customrole",
			Type:  "container_t",
			Level: "s0:c123,c456",
		},
		WindowsOptions: &corev1.WindowsSecurityContextOptions{
			GMSACredentialSpecName: ptr.String("customcredential"),
			RunAsUserName:          ptr.String("arm64-user"),
		},
		AppArmorProfile: &corev1.AppArmorProfile{
			Type:             corev1.AppArmorProfileTypeLocalhost,
			LocalhostProfile: ptr.String("localhost/customprofile"),
		},
		Sysctls: []corev1.Sysctl{{
			Name:  "kernel.arm64",
			Value: "us-east-1",
		}},
	}
	if d := cmp.Diff(expectedSecurityContext, pod.Spec.SecurityContext); d != "" {
		t.Errorf("SecurityContext mismatch: %s", diff.PrintWantGot(d))
	}

	// Verify hostAliases substitution
	expectedHostAliases := []corev1.HostAlias{{
		IP:        "192.168.1.1",
		Hostnames: []string{"custom.example.com", "alias.custom.example.com"},
	}}
	if d := cmp.Diff(expectedHostAliases, pod.Spec.HostAliases); d != "" {
		t.Errorf("HostAliases mismatch: %s", diff.PrintWantGot(d))
	}

	// Verify topologySpreadConstraints substitution
	expectedTopologySpreadConstraints := []corev1.TopologySpreadConstraint{{
		MaxSkew:           1,
		TopologyKey:       "zone-us-east-1",
		WhenUnsatisfiable: corev1.DoNotSchedule,
		LabelSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{
				"app": "myapp-arm64",
			},
		},
	}}
	if d := cmp.Diff(expectedTopologySpreadConstraints, pod.Spec.TopologySpreadConstraints); d != "" {
		t.Errorf("TopologySpreadConstraints mismatch: %s", diff.PrintWantGot(d))
	}

	// Verify dnsConfig substitution
	expectedDNSConfig := &corev1.PodDNSConfig{
		Nameservers: []string{"8.8.8.8", "arm64.dns.example.com"},
		Searches:    []string{"us-east-1.local"},
		Options: []corev1.PodDNSConfigOption{{
			Name:  "ndots",
			Value: ptr.String("2"),
		}},
	}
	if d := cmp.Diff(expectedDNSConfig, pod.Spec.DNSConfig); d != "" {
		t.Errorf("DNSConfig mismatch: %s", diff.PrintWantGot(d))
	}

	// Verify volumes substitution
	expectedVolumes := []corev1.Volume{{
		Name: "custom-volume",
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: "config-us-east-1",
				},
			},
		},
	}, {
		Name: "secret-volume",
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: "secret-arm64",
				Items: []corev1.KeyToPath{{
					Key:  "us-east-1",
					Path: "secret/arm64",
				}},
			},
		},
	}, {
		Name: "projected-volume",
		VolumeSource: corev1.VolumeSource{
			Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{{
					ConfigMap: &corev1.ConfigMapProjection{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "projected-config-us-east-1",
						},
					},
				}, {
					Secret: &corev1.SecretProjection{
						LocalObjectReference: corev1.LocalObjectReference{
							Name: "projected-secret-arm64",
						},
					},
				}, {
					ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
						Audience: "audience-us-east-1",
					},
				}},
			},
		},
	}, {
		Name: "csi-volume",
		VolumeSource: corev1.VolumeSource{
			CSI: &corev1.CSIVolumeSource{
				Driver: "csi.example.com",
				NodePublishSecretRef: &corev1.LocalObjectReference{
					Name: "csi-secret-arm64",
				},
				VolumeAttributes: map[string]string{
					"foo": "us-east-1",
				},
			},
		},
	}}

	// Filter out system volumes (like tekton volumes) to focus on our custom volumes
	var actualCustomVolumes []corev1.Volume
	customVolumeNames := map[string]bool{
		"custom-volume":    true,
		"secret-volume":    true,
		"projected-volume": true,
		"csi-volume":       true,
	}
	for _, vol := range pod.Spec.Volumes {
		if customVolumeNames[vol.Name] {
			actualCustomVolumes = append(actualCustomVolumes, vol)
		}
	}

	if d := cmp.Diff(expectedVolumes, actualCustomVolumes); d != "" {
		t.Errorf("Custom volumes mismatch: %s", diff.PrintWantGot(d))
	}
}

func TestReconcile_ManagedBy(t *testing.T) {
	namespace := "foo"
	trManagedByTektonName := "test-tr-managed-by-tekton"
	trManagedByOtherName := "test-tr-managed-by-other"

	ts := []*v1.Task{simpleTask}

	trs := []*v1.TaskRun{
		parse.MustParseV1TaskRun(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  taskRef:
    name: test-task
`, trManagedByTektonName, namespace)),
		parse.MustParseV1TaskRun(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  taskRef:
    name: test-task
`, trManagedByOtherName, namespace)),
	}
	trs[0].Spec.ManagedBy = ptr.String("tekton.dev/pipeline")
	trs[1].Spec.ManagedBy = ptr.String("other-controller")

	// This data includes all resources and will be used by the fake client.
	d := test.Data{
		TaskRuns: trs,
		Tasks:    ts,
		ServiceAccounts: []*corev1.ServiceAccount{{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "default",
				Namespace: namespace,
			},
		}},
		ConfigMaps: []*corev1.ConfigMap{
			{
				ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
				Data: map[string]string{
					"default-timeout-minutes":        "60",
					"default-managed-by-label-value": "tekton-pipelines",
				},
			},
		},
	}

	// This data is filtered and simulates what the informer would pass to the reconciler.
	// It only contains the TaskRun that should be reconciled.
	filteredData := test.Data{
		TaskRuns: []*v1.TaskRun{trs[0]}, // Only the one managed by Tekton
		Tasks:    ts,
		ServiceAccounts: []*corev1.ServiceAccount{{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "default",
				Namespace: namespace,
			},
		}},
		ConfigMaps: []*corev1.ConfigMap{
			{
				ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
				Data: map[string]string{
					"default-timeout-minutes":        "60",
					"default-managed-by-label-value": "tekton-pipelines",
				},
			},
		},
	}

	// Initialize controller with filtered data for the listers
	testAssets, cancel := getTaskRunController(t, filteredData)
	defer cancel()

	// Create clients with all the data for verification
	ctx, _ := ttesting.SetupFakeContext(t)
	clients, _ := test.SeedTestData(t, ctx, d)

	// 1. Reconcile the TaskRun managed by "other-controller"
	// We expect nothing to happen because it's not in the lister.
	err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(trs[1]))
	if err != nil {
		t.Errorf("Expected reconcile to return nil for externally managed TaskRun, but got: %v", err)
	}

	// Verify no Pods were created for the externally managed TaskRun
	podsOther, err := testAssets.Clients.Kube.CoreV1().Pods(namespace).List(testAssets.Ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("Error listing pods: %v", err)
	}
	if len(podsOther.Items) != 0 {
		t.Errorf("Expected no Pods for externally managed TaskRun, but found %d", len(podsOther.Items))
	}

	// Verify its status is unchanged
	reconciledOther, err := clients.Pipeline.TektonV1().TaskRuns(namespace).Get(testAssets.Ctx, trManagedByOtherName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get externally managed TaskRun: %v", err)
	}
	if len(reconciledOther.Status.Conditions) != 0 {
		t.Errorf("Expected externally managed TaskRun to have no conditions, but it did")
	}

	// 2. Reconcile the TaskRun managed by "tekton.dev/pipeline"
	// We expect this one to be processed normally.
	err = testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(trs[0]))
	if err == nil {
		t.Errorf("Expected reconcile to return a requeue indicating the pod was created, but got nil")
	} else if ok, _ := controller.IsRequeueKey(err); !ok {
		t.Errorf("Expected a requeue error, got: %v", err)
	}

	// Verify a Pod was created for the Tekton-managed TaskRun
	podsTekton, err := testAssets.Clients.Kube.CoreV1().Pods(namespace).List(testAssets.Ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("Error listing pods: %v", err)
	}
	if len(podsTekton.Items) != 1 {
		t.Errorf("Expected 1 Pod for Tekton-managed TaskRun, but found %d", len(podsTekton.Items))
	}

	// Verify its status was updated
	reconciledTekton, err := clients.Pipeline.TektonV1().TaskRuns(namespace).Get(testAssets.Ctx, trManagedByTektonName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get Tekton-managed TaskRun: %v", err)
	}
	if !reconciledTekton.Status.GetCondition(apis.ConditionSucceeded).IsUnknown() {
		t.Errorf("Expected Tekton-managed TaskRun to be running, but it was not")
	}
}

func TestReconcile_SurfacePodEvents_RetriesEmptyWarningLookupByPodUID(t *testing.T) {
	originalTime := testClock.Now()
	defer testClock.SetTime(originalTime)
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: retry-pod-events
  namespace: foo
  uid: taskrun-uid
spec:
  taskRef:
    name: test-task
status:
  conditions:
  - status: Unknown
    type: Succeeded
  podName: retry-pod-events-pod
`)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      taskRun.Status.PodName,
			Namespace: taskRun.Namespace,
			UID:       types.UID("pod-uid"),
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodPending,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "step-simple-step",
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
					Reason: "ContainerCreating",
				}},
			}},
		},
	}
	d := test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
		Pods:     []*corev1.Pod{pod},
		ConfigMaps: []*corev1.ConfigMap{{
			ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetFeatureFlagsConfigName()},
			Data:       map[string]string{config.SurfacePodEvents: "true"},
		}},
	}

	testAssets, cancel := getTaskRunController(t, d)
	defer cancel()

	var eventLists int
	testAssets.Clients.Kube.PrependReactor("list", "events", func(action ktesting.Action) (bool, runtime.Object, error) {
		eventLists++
		return true, &corev1.EventList{}, nil
	})

	assertRetryAfter := func(want time.Duration) {
		t.Helper()
		err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun))
		ok, got := controller.IsRequeueKey(err)
		if !ok || got != want {
			t.Fatalf("Reconcile() retry = (%t, %v), want (true, %v), err = %v", ok, got, want, err)
		}
	}

	// The initial empty lookup schedules the first retry. A duplicate reconcile
	// before that retry is due must not issue another Event List or timer.
	assertRetryAfter(5 * time.Second)
	assertRetryAfter(5 * time.Second)
	if eventLists != 1 {
		t.Fatalf("Event List calls before first retry = %d, want 1", eventLists)
	}

	// Each delayed retry gets exactly one more lookup. After the third empty
	// result, generic reconciles for this Pod UID must not keep polling Events.
	testClock.SetTime(testClock.Now().Add(5 * time.Second))
	assertRetryAfter(30 * time.Second)
	testClock.SetTime(testClock.Now().Add(30 * time.Second))
	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Fatal("Reconcile() = nil, want its normal TaskRun timeout requeue after retry budget is exhausted")
	}
	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Fatal("Reconcile() = nil, want its normal TaskRun timeout requeue after retry budget is exhausted")
	}
	if eventLists != 3 {
		t.Fatalf("Event List calls after retry budget exhausted = %d, want 3", eventLists)
	}
}

func TestObserveDeletionClearsPodEventState(t *testing.T) {
	tr := &v1.TaskRun{ObjectMeta: metav1.ObjectMeta{
		Namespace: "foo",
		Name:      "deleted-taskrun",
		UID:       types.UID("deleted-taskrun-uid"),
	}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID("deleted-pod-uid")}}
	c := &Reconciler{Clock: testClock}

	if !c.beginPodEventLookup(tr, pod) {
		t.Fatal("first Event lookup was suppressed")
	}
	key := types.NamespacedName{Namespace: tr.Namespace, Name: tr.Name}
	if err := c.ObserveDeletion(t.Context(), key); err != nil {
		t.Fatalf("ObserveDeletion() = %v", err)
	}

	c.podEventStateMu.Lock()
	defer c.podEventStateMu.Unlock()
	if _, ok := c.podEventStates[key]; ok {
		t.Fatal("Pod Event state remained after TaskRun deletion")
	}
}

func TestPodEventStateTaskRunRecreationGetsIndependentBudget(t *testing.T) {
	originalTime := testClock.Now()
	defer testClock.SetTime(originalTime)
	c := &Reconciler{Clock: testClock}
	oldTaskRun := &v1.TaskRun{ObjectMeta: metav1.ObjectMeta{
		Namespace: "foo",
		Name:      "recreated-taskrun",
		UID:       types.UID("old-taskrun-uid"),
	}}
	oldPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID("old-pod-uid")}}
	newTaskRun := &v1.TaskRun{ObjectMeta: metav1.ObjectMeta{
		Namespace: "foo",
		Name:      "recreated-taskrun",
		UID:       types.UID("new-taskrun-uid"),
	}}
	newPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID("new-pod-uid")}}

	if !c.beginPodEventLookup(oldTaskRun, oldPod) {
		t.Fatal("first old TaskRun lookup was suppressed")
	}
	c.schedulePodEventRetry(oldTaskRun, oldPod)
	testClock.SetTime(testClock.Now().Add(podEventInitialRetryAfter))
	if !c.beginPodEventLookup(oldTaskRun, oldPod) {
		t.Fatal("second old TaskRun lookup was suppressed")
	}
	c.schedulePodEventRetry(oldTaskRun, oldPod)
	testClock.SetTime(testClock.Now().Add(podEventFinalRetryAfter))
	if !c.beginPodEventLookup(oldTaskRun, oldPod) {
		t.Fatal("third old TaskRun lookup was suppressed")
	}

	c.observePodEventState(newTaskRun, newPod)
	if !c.beginPodEventLookup(newTaskRun, newPod) {
		t.Fatal("new TaskRun lookup was suppressed after recreation")
	}

	key := types.NamespacedName{Namespace: newTaskRun.Namespace, Name: newTaskRun.Name}
	c.podEventStateMu.Lock()
	defer c.podEventStateMu.Unlock()
	state, ok := c.podEventStates[key]
	if !ok {
		t.Fatal("new TaskRun did not receive Pod Event state")
	}
	if state.taskRunUID != newTaskRun.UID || state.podUID != newPod.UID {
		t.Fatalf("state identity = (%q, %q), want (%q, %q)", state.taskRunUID, state.podUID, newTaskRun.UID, newPod.UID)
	}
	if len(c.podEventStates) != 1 {
		t.Fatalf("Pod Event state count = %d, want 1", len(c.podEventStates))
	}
}

func TestPodEventStateLifecycle(t *testing.T) {
	originalTime := testClock.Now()
	defer testClock.SetTime(originalTime)
	c := &Reconciler{Clock: testClock}
	tr := &v1.TaskRun{ObjectMeta: metav1.ObjectMeta{
		Namespace: "foo",
		Name:      "lifecycle-taskrun",
		UID:       types.UID("taskrun-uid"),
	}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID("pod-uid")}}

	if !c.beginPodEventLookup(tr, pod) {
		t.Fatal("first lookup was suppressed")
	}
	c.schedulePodEventRetry(tr, pod)
	if c.beginPodEventLookup(tr, pod) {
		t.Fatal("lookup was allowed before the scheduled retry")
	}

	// Terminal cleanup removes the old budget, so a replacement Pod UID can start fresh.
	c.clearPodEventStateForTaskRun(tr)
	replacement := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID("replacement-pod-uid")}}
	if !c.beginPodEventLookup(tr, replacement) {
		t.Fatal("lookup was suppressed after terminal cleanup")
	}

	// Time alone cannot renew a Pod UID's exhausted lookup budget.
	c.schedulePodEventRetry(tr, replacement)
	testClock.SetTime(testClock.Now().Add(podEventInitialRetryAfter))
	if !c.beginPodEventLookup(tr, replacement) {
		t.Fatal("second lookup was suppressed")
	}
	c.schedulePodEventRetry(tr, replacement)
	testClock.SetTime(testClock.Now().Add(podEventFinalRetryAfter))
	if !c.beginPodEventLookup(tr, replacement) {
		t.Fatal("third lookup was suppressed")
	}
	testClock.SetTime(testClock.Now().Add(time.Minute))
	if c.beginPodEventLookup(tr, replacement) {
		t.Fatal("lookup was renewed after time elapsed")
	}
}

func TestEarliestPodEventOrTimeoutRequeue(t *testing.T) {
	tests := []struct {
		name       string
		retryAfter time.Duration
		hasRetry   bool
		timeout    time.Duration
		elapsed    time.Duration
		want       time.Duration
		wantOK     bool
	}{
		{name: "TaskRun timeout wins", retryAfter: 30 * time.Second, hasRetry: true, timeout: 10 * time.Second, elapsed: 2 * time.Second, want: 8 * time.Second, wantOK: true},
		{name: "Event retry wins", retryAfter: 5 * time.Second, hasRetry: true, timeout: 10 * time.Second, elapsed: 2 * time.Second, want: 5 * time.Second, wantOK: true},
		{name: "no TaskRun timeout", retryAfter: 5 * time.Second, hasRetry: true, timeout: config.NoTimeoutDuration, want: 5 * time.Second, wantOK: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, gotOK := earliestPodEventOrTimeoutRequeue(tc.retryAfter, tc.hasRetry, tc.timeout, tc.elapsed)
			if got != tc.want || gotOK != tc.wantOK {
				t.Fatalf("earliestPodEventOrTimeoutRequeue() = (%v, %t), want (%v, %t)", got, gotOK, tc.want, tc.wantOK)
			}
		})
	}
}

func TestShouldLookupPodEventsOnlyForPendingPods(t *testing.T) {
	for _, phase := range []corev1.PodPhase{corev1.PodRunning, corev1.PodUnknown, corev1.PodSucceeded, corev1.PodFailed} {
		if shouldLookupPodEvents(&corev1.Pod{Status: corev1.PodStatus{Phase: phase}}) {
			t.Errorf("shouldLookupPodEvents() = true for %s Pod", phase)
		}
	}
	if !shouldLookupPodEvents(&corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending}}) {
		t.Error("shouldLookupPodEvents() = false for generic Pending Pod")
	}
}

func TestReconcile_SurfacePodEvents_PersistsWarningFoundOnDelayedRetry(t *testing.T) {
	originalTime := testClock.Now()
	defer testClock.SetTime(originalTime)
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: delayed-pod-event
  namespace: foo
  uid: delayed-taskrun-uid
spec:
  taskRef:
    name: test-task
status:
  conditions:
  - status: Unknown
    type: Succeeded
  podName: delayed-pod-event-pod
`)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: taskRun.Status.PodName, Namespace: taskRun.Namespace, UID: types.UID("delayed-pod-uid")},
		Status: corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{
			Name: "step-simple-step",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Reason: "ContainerCreating",
			}},
		}}},
	}
	testAssets, cancel := getTaskRunController(t, test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
		Pods:     []*corev1.Pod{pod},
		ConfigMaps: []*corev1.ConfigMap{{
			ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetFeatureFlagsConfigName()},
			Data:       map[string]string{config.SurfacePodEvents: "true"},
		}},
	})
	defer cancel()

	firstList := true
	testAssets.Clients.Kube.PrependReactor("list", "events", func(action ktesting.Action) (bool, runtime.Object, error) {
		if firstList {
			firstList = false
			return true, &corev1.EventList{}, nil
		}
		return false, nil, nil
	})

	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Fatal("initial Reconcile() = nil, want the 5-second Event lookup retry")
	}
	if _, err := testAssets.Clients.Kube.CoreV1().Events(taskRun.Namespace).Create(testAssets.Ctx, &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "failed-mount", Namespace: taskRun.Namespace},
		InvolvedObject: corev1.ObjectReference{UID: pod.UID},
		Type:           corev1.EventTypeWarning,
		Reason:         "FailedMount",
		Message:        "secret missing",
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating Event: %v", err)
	}

	testClock.SetTime(testClock.Now().Add(5 * time.Second))
	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Fatal("delayed Reconcile() = nil, want the normal TaskRun timeout requeue")
	}
	updated, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting TaskRun: %v", err)
	}
	condition := updated.Status.GetCondition(apis.ConditionSucceeded)
	if condition == nil || condition.Message != "Last observed Pod warning: FailedMount: secret missing" {
		t.Fatalf("condition = %#v, want labelled warning from delayed retry", condition)
	}
}

func TestReconcile_SurfacePodEvents_DoesNotPreserveUntrustedWarningInTimeoutStatus(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: timeout-pod-events
  namespace: foo
  uid: timeout-taskrun-uid
spec:
  taskRef:
    name: test-task
  timeout: 10s
status:
  conditions:
  - status: Unknown
    type: Succeeded
    reason: Pending
    message: 'Last observed Pod warning: FailedMount: secret "missing" not found'
  startTime: "2021-12-31T23:59:45Z"
  podName: timeout-pod-events-pod
`)

	testAssets, cancel := getTaskRunController(t, test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
	})
	defer cancel()

	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err != nil {
		t.Fatalf("Reconcile() = %v", err)
	}
	updated, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting TaskRun: %v", err)
	}
	condition := updated.Status.GetCondition(apis.ConditionSucceeded)
	if condition == nil {
		t.Fatal("expected a completion condition")
	}
	want := `TaskRun "timeout-pod-events" failed to finish within "10s"`
	if condition.Message != want {
		t.Fatalf("timeout condition message = %q, want %q", condition.Message, want)
	}
}

func TestReconcile_SurfacePodEvents_ReplacementPodGetsOwnWarning(t *testing.T) {
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: replacement-pod-events
  namespace: foo
  uid: replacement-taskrun-uid
spec:
  taskRef:
    name: test-task
status:
  conditions:
  - status: Unknown
    type: Succeeded
  podName: replacement-pod
`)
	podA := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: taskRun.Status.PodName, Namespace: taskRun.Namespace, UID: types.UID("pod-a")},
		Status: corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{
			Name: "step-simple-step",
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Reason: "ContainerCreating",
			}},
		}}},
	}
	podB := podA.DeepCopy()
	podB.UID = types.UID("pod-b")

	testAssets, cancel := getTaskRunController(t, test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
		Pods:     []*corev1.Pod{podA},
		ConfigMaps: []*corev1.ConfigMap{{
			ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetFeatureFlagsConfigName()},
			Data:       map[string]string{config.SurfacePodEvents: "true"},
		}},
	})
	defer cancel()

	for _, event := range []*corev1.Event{
		{
			ObjectMeta:     metav1.ObjectMeta{Name: "warning-a", Namespace: taskRun.Namespace},
			InvolvedObject: corev1.ObjectReference{UID: podA.UID},
			Type:           corev1.EventTypeWarning,
			Reason:         "FailedMount",
			Message:        "secret-a missing",
		},
		{
			ObjectMeta:     metav1.ObjectMeta{Name: "warning-b", Namespace: taskRun.Namespace},
			InvolvedObject: corev1.ObjectReference{UID: podB.UID},
			Type:           corev1.EventTypeWarning,
			Reason:         "FailedMount",
			Message:        "secret-b missing",
		},
	} {
		if _, err := testAssets.Clients.Kube.CoreV1().Events(taskRun.Namespace).Create(testAssets.Ctx, event, metav1.CreateOptions{}); err != nil {
			t.Fatalf("creating Event %q: %v", event.Name, err)
		}
	}

	var eventLists int
	testAssets.Clients.Kube.PrependReactor("list", "events", func(action ktesting.Action) (bool, runtime.Object, error) {
		eventLists++
		return false, nil, nil
	})
	reconcileAndCache := func() *v1.TaskRun {
		t.Helper()
		if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
			t.Fatal("Reconcile() = nil, want the normal TaskRun timeout requeue")
		}
		updated, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("getting TaskRun: %v", err)
		}
		if err := testAssets.Informers.TaskRun.Informer().GetIndexer().Update(updated); err != nil {
			t.Fatalf("updating TaskRun informer: %v", err)
		}
		return updated
	}

	updated := reconcileAndCache()
	if got := updated.Status.GetCondition(apis.ConditionSucceeded).Message; got != "Last observed Pod warning: FailedMount: secret-a missing" {
		t.Fatalf("Pod A condition message = %q, want its warning", got)
	}

	if err := testAssets.Clients.Kube.CoreV1().Pods(taskRun.Namespace).Delete(testAssets.Ctx, podA.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting Pod A: %v", err)
	}
	if err := testAssets.Informers.Pod.Informer().GetIndexer().Delete(podA); err != nil {
		t.Fatalf("removing Pod A from informer: %v", err)
	}
	if _, err := testAssets.Clients.Kube.CoreV1().Pods(taskRun.Namespace).Create(testAssets.Ctx, podB, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating replacement Pod B: %v", err)
	}

	updated = reconcileAndCache()
	if got := updated.Status.GetCondition(apis.ConditionSucceeded).Message; got != "Last observed Pod warning: FailedMount: secret-b missing" {
		t.Fatalf("Pod B condition message = %q, want its own warning and never Pod A's", got)
	}
	if eventLists != 2 {
		t.Fatalf("Event List calls = %d, want one independent lookup for each Pod UID", eventLists)
	}
}

func TestReconcile_SurfacePodEvents_ReplacementPodDoesNotAppendOldWarningAtTimeout(t *testing.T) {
	originalTime := testClock.Now()
	defer testClock.SetTime(originalTime)
	taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: replacement-timeout-pod-events
  namespace: foo
  uid: replacement-timeout-taskrun-uid
spec:
  taskRef:
    name: test-task
  timeout: 10s
status:
  conditions:
  - status: Unknown
    type: Succeeded
    reason: Pending
  podName: replacement-timeout-pod
`)
	taskRun.Status.StartTime = &metav1.Time{Time: testClock.Now()}
	podA := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: taskRun.Status.PodName, Namespace: taskRun.Namespace, UID: types.UID("timeout-pod-a")}}
	podA.Status = corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{
		Name: "step-simple-step",
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
			Reason: "ContainerCreating",
		}},
	}}}
	podB := podA.DeepCopy()
	podB.UID = types.UID("timeout-pod-b")
	testAssets, cancel := getTaskRunController(t, test.Data{
		TaskRuns: []*v1.TaskRun{taskRun},
		Tasks:    []*v1.Task{simpleTask},
		Pods:     []*corev1.Pod{podA},
		ConfigMaps: []*corev1.ConfigMap{{
			ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetFeatureFlagsConfigName()},
			Data:       map[string]string{config.SurfacePodEvents: "true"},
		}},
	})
	defer cancel()

	if _, err := testAssets.Clients.Kube.CoreV1().Events(taskRun.Namespace).Create(testAssets.Ctx, &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: "warning-a", Namespace: taskRun.Namespace},
		InvolvedObject: corev1.ObjectReference{UID: podA.UID},
		Type:           corev1.EventTypeWarning,
		Reason:         "FailedMount",
		Message:        "secret-a missing",
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating Pod A Event: %v", err)
	}

	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
		t.Fatal("initial Reconcile() = nil, want a normal TaskRun timeout requeue")
	}
	updated, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting TaskRun: %v", err)
	}
	if got := updated.Status.GetCondition(apis.ConditionSucceeded).Message; got != "Last observed Pod warning: FailedMount: secret-a missing" {
		t.Fatalf("Pod A condition message = %q, want its warning", got)
	}
	if err := testAssets.Informers.TaskRun.Informer().GetIndexer().Update(updated); err != nil {
		t.Fatalf("updating TaskRun informer: %v", err)
	}
	if err := testAssets.Clients.Kube.CoreV1().Pods(taskRun.Namespace).Delete(testAssets.Ctx, podA.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting Pod A: %v", err)
	}
	if err := testAssets.Informers.Pod.Informer().GetIndexer().Delete(podA); err != nil {
		t.Fatalf("removing Pod A from informer: %v", err)
	}
	if _, err := testAssets.Clients.Kube.CoreV1().Pods(taskRun.Namespace).Create(testAssets.Ctx, podB, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating replacement Pod B: %v", err)
	}
	testClock.SetTime(testClock.Now().Add(11 * time.Second))

	if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err != nil {
		t.Fatalf("Reconcile() = %v", err)
	}
	updated, err = testAssets.Clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("getting timed out TaskRun: %v", err)
	}
	condition := updated.Status.GetCondition(apis.ConditionSucceeded)
	if condition == nil {
		t.Fatal("expected a timeout condition")
	}
	want := `TaskRun "replacement-timeout-pod-events" failed to finish within "10s"`
	if condition.Message != want {
		t.Fatalf("timeout condition message = %q, want no warning from replacement Pod A", condition.Message)
	}
}

func TestReconcile_SurfacePodEvents_ControllerRestartReestablishesWarningProvenance(t *testing.T) {
	for _, tc := range []struct {
		name        string
		event       *corev1.Event
		wantMessage string
		wantWarning bool
	}{
		{
			name: "matching current Pod warning is re-established",
			event: &corev1.Event{
				ObjectMeta:     metav1.ObjectMeta{Name: "warning", Namespace: "foo"},
				InvolvedObject: corev1.ObjectReference{UID: types.UID("restart-pod")},
				Type:           corev1.EventTypeWarning,
				Reason:         "FailedMount",
				Message:        "secret missing",
			},
			wantMessage: "Last observed Pod warning: FailedMount: secret missing",
			wantWarning: true,
		},
		{
			name:        "old warning is discarded when its provenance cannot be re-established",
			wantMessage: "Pending",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskRun := parse.MustParseV1TaskRun(t, `
metadata:
  name: restart-pod-events
  namespace: foo
  uid: restart-taskrun-uid
spec:
  taskRef:
    name: test-task
status:
  conditions:
  - status: Unknown
    type: Succeeded
    reason: Pending
    message: 'Last observed Pod warning: FailedMount: secret missing'
  podName: restart-pod
`)
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: taskRun.Status.PodName, Namespace: taskRun.Namespace, UID: types.UID("restart-pod")},
				Status: corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "step-simple-step",
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
				}}},
			}
			d := test.Data{
				TaskRuns: []*v1.TaskRun{taskRun},
				Tasks:    []*v1.Task{simpleTask},
				Pods:     []*corev1.Pod{pod},
				ConfigMaps: []*corev1.ConfigMap{{
					ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetFeatureFlagsConfigName()},
					Data:       map[string]string{config.SurfacePodEvents: "true"},
				}},
			}
			testAssets, cancel := getTaskRunController(t, d)
			defer cancel()
			if tc.event != nil {
				if _, err := testAssets.Clients.Kube.CoreV1().Events(taskRun.Namespace).Create(testAssets.Ctx, tc.event, metav1.CreateOptions{}); err != nil {
					t.Fatalf("creating current Pod Event: %v", err)
				}
			}

			var eventLists int
			testAssets.Clients.Kube.PrependReactor("list", "events", func(action ktesting.Action) (bool, runtime.Object, error) {
				eventLists++
				return false, nil, nil
			})
			if err := testAssets.Controller.Reconciler.Reconcile(testAssets.Ctx, getRunName(taskRun)); err == nil {
				t.Fatal("Reconcile() = nil, want the normal TaskRun timeout requeue")
			}
			updated, err := testAssets.Clients.Pipeline.TektonV1().TaskRuns(taskRun.Namespace).Get(testAssets.Ctx, taskRun.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("getting TaskRun: %v", err)
			}
			condition := updated.Status.GetCondition(apis.ConditionSucceeded)
			if condition == nil || condition.Message != tc.wantMessage {
				t.Fatalf("restart condition = %#v, want message %q", condition, tc.wantMessage)
			}
			if got := podconvert.IsLastObservedPodWarning(condition.Message); got != tc.wantWarning {
				t.Fatalf("warning retained after restart = %t, want %t", got, tc.wantWarning)
			}
			if eventLists != 1 {
				t.Fatalf("Event List calls after fresh controller start = %d, want 1 new lookup budget", eventLists)
			}
		})
	}
}

func TestAppendPreviousConditionContext(t *testing.T) {
	tests := []struct {
		name             string
		prevReason       string
		prevMessage      string
		newMessage       string
		expectAppend     bool
		expectedContains []string
	}{
		{
			name:         "no previous condition",
			newMessage:   "TaskRun was cancelled",
			expectAppend: false,
		},
		{
			name:         "previous reason is Started - skip",
			prevReason:   v1.TaskRunReasonStarted.String(),
			prevMessage:  "some message",
			newMessage:   "TaskRun was cancelled",
			expectAppend: false,
		},
		{
			name:         "previous reason is Running - skip",
			prevReason:   v1.TaskRunReasonRunning.String(),
			prevMessage:  "Not all Steps in the Task have finished executing",
			newMessage:   "TaskRun was cancelled",
			expectAppend: false,
		},
		{
			name:         "previous reason is Pending - skip",
			prevReason:   v1.TaskRunReasonPending.String(),
			prevMessage:  "TaskRun is pending",
			newMessage:   "TaskRun was cancelled",
			expectAppend: false,
		},
		{
			name:         "previous reason is ExceededResourceQuota - preserve",
			prevReason:   "ExceededResourceQuota",
			prevMessage:  `TaskRun Pod exceeded available resources: pods "test-pod" is forbidden: exceeded quota`,
			newMessage:   "TaskRun was cancelled. TaskRun cancelled as the PipelineRun it belongs to has timed out.",
			expectAppend: true,
			expectedContains: []string{
				"TaskRun was cancelled",
				"ExceededResourceQuota",
				"exceeded quota",
			},
		},
		{
			name:         "previous reason is ImagePullBackOff - preserve",
			prevReason:   "TaskRunImagePullFailed",
			prevMessage:  "The step image failed to pull",
			newMessage:   "TaskRun was cancelled",
			expectAppend: true,
			expectedContains: []string{
				"TaskRun was cancelled",
				"TaskRunImagePullFailed",
				"failed to pull",
			},
		},
		{
			name:         "previous condition has empty message - skip",
			prevReason:   "SomeReason",
			prevMessage:  "",
			newMessage:   "TaskRun was cancelled",
			expectAppend: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var prevCondition *apis.Condition
			if tc.prevReason != "" {
				prevCondition = &apis.Condition{
					Type:    apis.ConditionSucceeded,
					Status:  corev1.ConditionUnknown,
					Reason:  tc.prevReason,
					Message: tc.prevMessage,
				}
			}

			result := appendPreviousConditionContext(prevCondition, tc.newMessage)

			if tc.expectAppend {
				for _, expected := range tc.expectedContains {
					if !strings.Contains(result, expected) {
						t.Errorf("Expected result to contain %q, got: %s", expected, result)
					}
				}
			} else if result != tc.newMessage {
				t.Errorf("Expected message to be unchanged %q, got: %s", tc.newMessage, result)
			}
		})
	}
}

func TestReconcile_SurfacePodEvents_CancellationPreservesVerifiedWarning(t *testing.T) {
	const warning = "Last observed Pod warning: FailedMount: secret missing"
	tests := []struct {
		name            string
		message         v1.TaskRunSpecStatusMessage
		flagOff         bool
		disableLater    bool
		noEvent         bool
		untrusted       bool
		deletedPod      bool
		replacedPod     bool
		recreatedRun    bool
		observeDeletion bool
		restart         bool
		diagnosis       bool
		keepPod         bool
		timeout         bool
		wantWarning     bool
	}{
		{name: "PipelineRun timeout cancellation", message: v1.TaskRunCancelledByPipelineTimeoutMsg, wantWarning: true},
		{name: "direct cancellation", message: "Cancelled by user.", wantWarning: true},
		{name: "keep Pod on cancellation", message: "Cancelled by user.", keepPod: true, wantWarning: true},
		{name: "flag disabled after observation", message: "Cancelled by user.", disableLater: true, wantWarning: true},
		{name: "flag disabled throughout", message: "Cancelled by user.", flagOff: true},
		{name: "no warning observed", message: "Cancelled by user.", noEvent: true},
		{name: "untrusted warning prefix", message: "Cancelled by user.", untrusted: true},
		{name: "Pod deleted", message: "Cancelled by user.", deletedPod: true},
		{name: "Pod UID replaced", message: "Cancelled by user.", replacedPod: true},
		{name: "TaskRun UID recreated before deletion observed", message: "Cancelled by user.", recreatedRun: true},
		{name: "TaskRun UID recreated after deletion observed", message: "Cancelled by user.", recreatedRun: true, observeDeletion: true},
		{name: "controller restarted", message: "Cancelled by user.", restart: true},
		{name: "useful Pod diagnosis supersedes warning", message: "Cancelled by user.", diagnosis: true},
		{name: "TaskRun timeout", timeout: true, wantWarning: true},
		{name: "TaskRun timeout after disabling flag", timeout: true, disableLater: true, wantWarning: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			originalTime := testClock.Now()
			defer testClock.SetTime(originalTime)
			tr := parse.MustParseV1TaskRun(t, `
metadata:
  name: cancel-pod-warning
  namespace: foo
  uid: taskrun-uid
spec:
  taskRef:
    name: test-task
  timeout: 10m
status:
  conditions:
  - status: Unknown
    type: Succeeded
  podName: cancel-pod-warning-pod
`)
			tr.Status.StartTime = &metav1.Time{Time: testClock.Now()}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: tr.Status.PodName, Namespace: tr.Namespace, UID: types.UID("pod-uid"),
					Annotations: map[string]string{"tekton.dev/cancel": ""},
				},
				Status: corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{
					Name: "step-simple-step", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}},
				}}},
			}
			flags := map[string]string{config.SurfacePodEvents: strconv.FormatBool(!tc.flagOff), config.KeepPodOnCancel: strconv.FormatBool(tc.keepPod)}
			d := test.Data{
				TaskRuns: []*v1.TaskRun{tr}, Tasks: []*v1.Task{simpleTask}, Pods: []*corev1.Pod{pod},
				ConfigMaps: []*corev1.ConfigMap{{ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetFeatureFlagsConfigName()}, Data: flags}},
			}
			assets, cancel, watcher := initializeTaskRunControllerAssetsWithWatcher(t, d, pipeline.Options{Images: images})
			defer cancel()
			var eventLists int
			countLists := func(action ktesting.Action) (bool, runtime.Object, error) {
				eventLists++
				return false, nil, nil
			}
			assets.Clients.Kube.PrependReactor("list", "events", countLists)
			if !tc.noEvent && !tc.untrusted {
				_, err := assets.Clients.Kube.CoreV1().Events(tr.Namespace).Create(assets.Ctx, &corev1.Event{
					ObjectMeta:     metav1.ObjectMeta{Name: "failed-mount", Namespace: tr.Namespace},
					InvolvedObject: corev1.ObjectReference{UID: pod.UID}, Type: corev1.EventTypeWarning,
					Reason: "FailedMount", Message: "secret missing",
				}, metav1.CreateOptions{})
				if err != nil {
					t.Fatalf("creating Pod warning: %v", err)
				}
			}
			getAndCache := func() *v1.TaskRun {
				t.Helper()
				updated, err := assets.Clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).Get(assets.Ctx, tr.Name, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("getting TaskRun: %v", err)
				}
				if err := assets.Informers.TaskRun.Informer().GetIndexer().Update(updated); err != nil {
					t.Fatalf("updating TaskRun informer: %v", err)
				}
				return updated
			}
			updated := getAndCache()
			if tc.untrusted {
				updated.Status.SetCondition(&apis.Condition{Type: apis.ConditionSucceeded, Status: corev1.ConditionUnknown, Reason: "Pending", Message: warning})
			} else {
				if err := assets.Controller.Reconciler.Reconcile(assets.Ctx, getRunName(tr)); err == nil {
					t.Fatal("Pending reconcile unexpectedly returned no timeout requeue")
				}
				updated = getAndCache()
				got := updated.Status.GetCondition(apis.ConditionSucceeded).Message
				if want := !tc.flagOff && !tc.noEvent; (got == warning) != want {
					t.Fatalf("Pending reconcile message = %q; warning expected = %t", got, want)
				}
			}
			if tc.disableLater {
				watcher.OnChange(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: config.GetFeatureFlagsConfigName()}, Data: map[string]string{config.SurfacePodEvents: "false", config.KeepPodOnCancel: strconv.FormatBool(tc.keepPod)}})
			}
			if tc.deletedPod || tc.replacedPod {
				if err := assets.Clients.Kube.CoreV1().Pods(tr.Namespace).Delete(assets.Ctx, pod.Name, metav1.DeleteOptions{}); err != nil {
					t.Fatalf("deleting Pod: %v", err)
				}
				if err := assets.Informers.Pod.Informer().GetIndexer().Delete(pod); err != nil {
					t.Fatalf("removing Pod from informer: %v", err)
				}
				if tc.replacedPod {
					replacement := pod.DeepCopy()
					replacement.UID = types.UID("replacement-pod-uid")
					if _, err := assets.Clients.Kube.CoreV1().Pods(tr.Namespace).Create(assets.Ctx, replacement, metav1.CreateOptions{}); err != nil {
						t.Fatalf("creating replacement Pod: %v", err)
					}
					if err := assets.Informers.Pod.Informer().GetIndexer().Add(replacement); err != nil {
						t.Fatalf("adding replacement Pod to informer: %v", err)
					}
				}
			}
			if tc.recreatedRun {
				if err := assets.Clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).Delete(assets.Ctx, tr.Name, metav1.DeleteOptions{}); err != nil {
					t.Fatalf("deleting old TaskRun: %v", err)
				}
				if err := assets.Informers.TaskRun.Informer().GetIndexer().Delete(updated); err != nil {
					t.Fatalf("removing old TaskRun from informer: %v", err)
				}
				if tc.observeDeletion {
					if err := assets.Controller.Reconciler.Reconcile(assets.Ctx, getRunName(tr)); err != nil {
						t.Fatalf("observing TaskRun deletion: %v", err)
					}
				}
				replacement := tr.DeepCopy()
				replacement.UID = types.UID("replacement-taskrun-uid")
				replacement.ResourceVersion = ""
				replacement.Status = v1.TaskRunStatus{}
				replacement, err := assets.Clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).Create(assets.Ctx, replacement, metav1.CreateOptions{})
				if err != nil {
					t.Fatalf("creating replacement TaskRun: %v", err)
				}
				// A stale or externally supplied status must not inherit the old TaskRun's provenance.
				replacement.Status = *updated.Status.DeepCopy()
				replacement, err = assets.Clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).UpdateStatus(assets.Ctx, replacement, metav1.UpdateOptions{})
				if err != nil {
					t.Fatalf("updating replacement TaskRun status: %v", err)
				}
				if err := assets.Informers.TaskRun.Informer().GetIndexer().Add(replacement); err != nil {
					t.Fatalf("adding replacement TaskRun to informer: %v", err)
				}
				updated = replacement
			}
			if tc.diagnosis {
				diagnosticPod := pod.DeepCopy()
				diagnosticPod.Status.Message = "pod scheduling diagnostic"
				if _, err := assets.Clients.Kube.CoreV1().Pods(tr.Namespace).UpdateStatus(assets.Ctx, diagnosticPod, metav1.UpdateOptions{}); err != nil {
					t.Fatalf("updating Pod diagnosis: %v", err)
				}
				if err := assets.Informers.Pod.Informer().GetIndexer().Update(diagnosticPod); err != nil {
					t.Fatalf("updating Pod informer: %v", err)
				}
				if err := assets.Controller.Reconciler.Reconcile(assets.Ctx, getRunName(tr)); err == nil {
					t.Fatal("diagnosis reconcile unexpectedly returned no timeout requeue")
				}
				updated = getAndCache()
				if got := updated.Status.GetCondition(apis.ConditionSucceeded).Message; got != "pod scheduling diagnostic" {
					t.Fatalf("current diagnosis = %q", got)
				}
			}
			if tc.restart {
				cancel()
				d.TaskRuns = []*v1.TaskRun{updated}
				assets, cancel, watcher = initializeTaskRunControllerAssetsWithWatcher(t, d, pipeline.Options{Images: images})
				defer cancel()
				assets.Clients.Kube.PrependReactor("list", "events", countLists)
				updated = getAndCache()
			}
			if tc.timeout {
				testClock.SetTime(testClock.Now().Add(11 * time.Minute))
			} else {
				updated.Spec.Status = v1.TaskRunSpecStatusCancelled
				updated.Spec.StatusMessage = tc.message
			}
			if _, err := assets.Clients.Pipeline.TektonV1().TaskRuns(tr.Namespace).Update(assets.Ctx, updated, metav1.UpdateOptions{}); err != nil {
				t.Fatalf("updating TaskRun: %v", err)
			}
			if err := assets.Informers.TaskRun.Informer().GetIndexer().Update(updated); err != nil {
				t.Fatalf("updating TaskRun informer: %v", err)
			}
			beforeLists := eventLists
			if err := assets.Controller.Reconciler.Reconcile(assets.Ctx, getRunName(tr)); err != nil {
				t.Fatalf("terminal reconcile: %v", err)
			}
			updated = getAndCache()
			condition := updated.Status.GetCondition(apis.ConditionSucceeded)
			wantReason := v1.TaskRunReasonCancelled.String()
			wantPrimary := fmt.Sprintf("TaskRun %q was cancelled. %s", tr.Name, tc.message)
			if tc.timeout {
				wantReason = v1.TaskRunReasonTimedOut.String()
				wantPrimary = fmt.Sprintf("TaskRun %q failed to finish within %q", tr.Name, 10*time.Minute)
			}
			if condition == nil || condition.Status != corev1.ConditionFalse || condition.Reason != wantReason {
				t.Fatalf("terminal condition = %#v; want False/%s", condition, wantReason)
			}
			if !strings.HasPrefix(condition.Message, wantPrimary) {
				t.Errorf("terminal message = %q; want prefix %q", condition.Message, wantPrimary)
			}
			if tc.diagnosis {
				wantDiagnosisMessage := wantPrimary + "\nPrevious status: [Pending] pod scheduling diagnostic"
				if condition.Message != wantDiagnosisMessage {
					t.Errorf("cancellation after current diagnosis = %q; want %q", condition.Message, wantDiagnosisMessage)
				}
			}
			wantCount := 0
			if tc.wantWarning {
				wantCount = 1
			}
			if got := strings.Count(condition.Message, warning); got != wantCount {
				t.Errorf("terminal message = %q; warning occurrences = %d, want %d", condition.Message, got, wantCount)
			}
			if eventLists != beforeLists {
				t.Errorf("Event List calls during terminal reconcile = %d, want 0", eventLists-beforeLists)
			}
			if !tc.deletedPod {
				remaining, err := assets.Clients.Kube.CoreV1().Pods(tr.Namespace).Get(assets.Ctx, pod.Name, metav1.GetOptions{})
				if tc.keepPod {
					if err != nil || remaining.Annotations["tekton.dev/cancel"] != "CANCEL" {
						t.Errorf("kept Pod = %#v, err = %v; want cancel annotation", remaining, err)
					}
				} else if !apierrors.IsNotFound(err) {
					t.Errorf("Pod after cancellation: err = %v, want NotFound", err)
				}
			}
		})
	}
}
