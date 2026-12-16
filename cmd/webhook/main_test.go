/*
Copyright 2026 The Tekton Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	defaultconfig "github.com/tektoncd/pipeline/pkg/apis/config"
	nsconfig "github.com/tektoncd/pipeline/pkg/apis/config/namespace"
	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	reconciletesting "github.com/tektoncd/pipeline/pkg/reconciler/testing"
	"go.uber.org/zap/zaptest"
	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/informers"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	kubeclient "knative.dev/pkg/client/injection/kube/client"
	mwhinformer "knative.dev/pkg/client/injection/kube/informers/admissionregistration/v1/mutatingwebhookconfiguration"
	vwhinformer "knative.dev/pkg/client/injection/kube/informers/admissionregistration/v1/validatingwebhookconfiguration"
	"knative.dev/pkg/configmap"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/injection"
	secretinformer "knative.dev/pkg/injection/clients/namespacedkube/informers/core/v1/secret"
	"knative.dev/pkg/logging"
	"knative.dev/pkg/network"
	"knative.dev/pkg/system"
	_ "knative.dev/pkg/system/testing"
	"knative.dev/pkg/webhook"
	"sigs.k8s.io/yaml"
)

func admissionTestContext(t *testing.T, client *fakek8s.Clientset) context.Context {
	t.Helper()
	ctx := logging.WithLogger(t.Context(), zaptest.NewLogger(t).Sugar())
	ctx = injection.WithNamespaceScope(ctx, system.Namespace())
	ctx = nsconfig.WithSharedPerNamespaceConfig(ctx)
	ctx = webhook.WithOptions(ctx, webhook.Options{SecretName: "webhook-certs"})
	factory := informers.NewSharedInformerFactory(client, 0)
	ctx = context.WithValue(ctx, kubeclient.Key{}, client)
	ctx = context.WithValue(ctx, mwhinformer.Key{}, factory.Admissionregistration().V1().MutatingWebhookConfigurations())
	ctx = context.WithValue(ctx, vwhinformer.Key{}, factory.Admissionregistration().V1().ValidatingWebhookConfigurations())
	return context.WithValue(ctx, secretinformer.Key{}, factory.Core().V1().Secrets())
}

func TestDisabledAdmissionStartsWithoutNamespaceConfigList(t *testing.T) {
	client := fakek8s.NewSimpleClientset()
	listed := make(chan struct{}, 1)
	client.PrependReactor("list", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		select {
		case listed <- struct{}{}:
		default:
		}
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "configmaps"}, "", errors.New("namespace ConfigMap LIST denied"))
	})
	ctx, cancel := context.WithCancel(admissionTestContext(t, client))
	defer cancel()
	started := make(chan struct{})
	go func() {
		defer close(started)
		watcher := &configmap.ManualWatcher{Namespace: system.Namespace()}
		defaulting := newDefaultingAdmissionController("defaulting")(ctx, watcher)
		defer defaulting.WorkQueue().ShutDown()
		validation := newValidationAdmissionController("validation")(ctx, watcher)
		defer validation.WorkQueue().ShutDown()
	}()

	select {
	case <-started:
	case <-listed:
		t.Error("disabled webhook startup attempted a namespace ConfigMap LIST that was denied")
		cancel()
		<-started
	case <-time.After(5 * time.Second):
		t.Error("webhook constructors did not return with namespace configuration disabled")
	}
}

func TestAdmissionControllersUseDecodedNamespaceConfig(t *testing.T) {
	for name, constructor := range map[string]func(context.Context, configmap.Watcher) *controller.Impl{
		"defaulting": newDefaultingAdmissionController("defaulting"),
		"validation": newValidationAdmissionController("validation"),
	} {
		t.Run(name, func(t *testing.T) {
			client := fakek8s.NewSimpleClientset(
				reconciletesting.NewNamespaceDefaultsConfigMap("team-alpha", map[string]string{"default-timeout-minutes": "120"}),
				reconciletesting.NewNamespaceDefaultsConfigMap("invalid", map[string]string{"default-timeout-minutes": "-1"}),
				reconciletesting.NewNamespaceFeatureFlagsConfigMap("team-alpha", map[string]string{defaultconfig.EnableCELInWhenExpression: "true"}),
			)
			ctx, cancel := context.WithCancel(admissionTestContext(t, client))
			t.Cleanup(cancel)

			watcher := &configmap.ManualWatcher{Namespace: system.Namespace()}
			impl := constructor(ctx, watcher)
			t.Cleanup(impl.WorkQueue().ShutDown)
			if _, ok := impl.Reconciler.(webhook.StatelessAdmissionController); !ok {
				t.Error("webhook would wait for informer sync before serving admission")
			}
			admission := impl.Reconciler.(webhook.AdmissionController)
			if got := injection.GetNamespaceScope(ctx); got != system.Namespace() {
				t.Errorf("webhook informer scope = %q, want %q", got, system.Namespace())
			}

			globalTimeout := time.Duration(defaultconfig.DefaultConfig.DefaultTimeoutMinutes) * time.Minute
			for _, tt := range []struct {
				name, namespace    string
				timeout            time.Duration
				enabled, validates bool
			}{
				{name: "disabled", namespace: "team-alpha", timeout: globalTimeout},
				{name: "enabled after disabled", namespace: "team-alpha", timeout: 2 * time.Hour, enabled: true, validates: true},
				{name: "invalid override falls back", namespace: "invalid", timeout: globalTimeout, enabled: true},
			} {
				t.Run(tt.name, func(t *testing.T) {
					watcher.OnChange(&corev1.ConfigMap{
						ObjectMeta: metav1.ObjectMeta{Name: defaultconfig.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
						Data: map[string]string{
							"per-namespace-configuration":           strconv.FormatBool(tt.enabled),
							defaultconfig.EnableCELInWhenExpression: "false",
						},
					})
					request := &admissionv1.AdmissionRequest{
						Operation: admissionv1.Create,
						Namespace: tt.namespace,
						Kind:      metav1.GroupVersionKind{Group: "tekton.dev", Version: "v1", Kind: taskRunKind},
						Object: runtime.RawExtension{Raw: fmt.Appendf(nil, `{
							"apiVersion":"tekton.dev/v1","kind":"TaskRun","metadata":{"name":"run","namespace":%q},
							"spec":{"taskSpec":{"steps":[{"name":"step","image":"example","when":[{"cel":"true"}]}]}}
						}`, tt.namespace)},
					}
					// Pass only the decoded request, not an HTTP body to read again.
					response := admission.Admit(ctx, request)
					switch {
					case name == "defaulting":
						assertDefaultedTimeout(t, request, response, tt.timeout)
					case response.Allowed != tt.validates:
						t.Errorf("validation allowed = %t, want %t: %v", response.Allowed, tt.validates, response.Result)
					case !response.Allowed && (response.Result == nil ||
						!strings.Contains(response.Result.Message, "feature flag "+defaultconfig.EnableCELInWhenExpression+" should be set to true to use CEL")):
						t.Errorf("expected CEL feature-flag denial, got %v", response.Result)
					}
				})
			}
		})
	}
}

func assertDefaultedTimeout(t *testing.T, request *admissionv1.AdmissionRequest, response *admissionv1.AdmissionResponse, want time.Duration) {
	t.Helper()
	if !response.Allowed || response.PatchType == nil || *response.PatchType != admissionv1.PatchTypeJSONPatch {
		t.Fatalf("expected an allowed response with a JSON patch, got %+v", response)
	}
	patch, err := jsonpatch.DecodePatch(response.Patch)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := patch.Apply(request.Object.Raw)
	if err != nil {
		t.Fatal(err)
	}
	var run v1.TaskRun
	if err := json.Unmarshal(raw, &run); err != nil {
		t.Fatal(err)
	}
	if got := run.Spec.Timeout; got == nil || got.Duration != want {
		t.Errorf("defaulted timeout = %v, want %v", got, want)
	}
}

// TestTerminationGracePeriodOutlastsDrainWindow pins the termination budget the
// Deployment ships against the drain window the webhook actually runs with.
// cmd/webhook/main.go leaves webhook.Options.GracePeriod unset, so knative.dev/pkg
// drains for network.DefaultDrainTimeout. The kubelet SIGKILLs the container once
// terminationGracePeriodSeconds runs out, so a budget that is not strictly larger
// cuts in-flight admission requests and the kube-apiserver reports "EOF" (#11152).
func TestTerminationGracePeriodOutlastsDrainWindow(t *testing.T) {
	manifest, err := os.ReadFile(filepath.Join("..", "..", "config", "webhook.yaml"))
	if err != nil {
		t.Fatalf("reading config/webhook.yaml: %v", err)
	}

	deployment := findWebhookDeployment(t, manifest)
	if deployment.Spec.Template.Spec.TerminationGracePeriodSeconds == nil {
		t.Fatalf("config/webhook.yaml does not set terminationGracePeriodSeconds; the kubelet would "+
			"apply the %v API default and cut the %v drain window short",
			defaultTerminationGracePeriod, network.DefaultDrainTimeout)
	}

	terminationGrace := time.Duration(*deployment.Spec.Template.Spec.TerminationGracePeriodSeconds) * time.Second
	if terminationGrace <= network.DefaultDrainTimeout {
		t.Errorf("terminationGracePeriodSeconds = %v, want greater than the %v drain window; "+
			"the container would be SIGKILLed mid-drain", terminationGrace, network.DefaultDrainTimeout)
	}
}

// defaultTerminationGracePeriod is the value the kubelet applies when a Pod does
// not set terminationGracePeriodSeconds.
const defaultTerminationGracePeriod = 30 * time.Second

func findWebhookDeployment(t *testing.T, manifest []byte) *appsv1.Deployment {
	t.Helper()

	for _, document := range bytes.Split(manifest, []byte("\n---")) {
		if len(bytes.TrimSpace(document)) == 0 {
			continue
		}

		var deployment appsv1.Deployment
		if err := yaml.Unmarshal(document, &deployment); err != nil {
			t.Fatalf("decoding a document from config/webhook.yaml: %v", err)
		}

		if deployment.Kind == "Deployment" && deployment.Name == "tekton-pipelines-webhook" {
			return &deployment
		}
	}

	t.Fatal("config/webhook.yaml does not define the tekton-pipelines-webhook Deployment")
	return nil
}
