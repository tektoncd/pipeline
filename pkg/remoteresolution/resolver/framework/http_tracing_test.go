/*
Copyright 2026 The Tekton Authors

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

package framework_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	resolverconfig "github.com/tektoncd/pipeline/pkg/apis/config/resolver"
	pipelinev1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	"github.com/tektoncd/pipeline/pkg/apis/resolution/v1beta1"
	ttesting "github.com/tektoncd/pipeline/pkg/reconciler/testing"
	"github.com/tektoncd/pipeline/pkg/remoteresolution/resolver/framework"
	frtesting "github.com/tektoncd/pipeline/pkg/remoteresolution/resolver/framework/testing"
	httpresolver "github.com/tektoncd/pipeline/pkg/remoteresolution/resolver/http"
	"github.com/tektoncd/pipeline/pkg/remoteresolution/resource"
	resolutioncommon "github.com/tektoncd/pipeline/pkg/resolution/common"
	httpresolution "github.com/tektoncd/pipeline/pkg/resolution/resolver/http"
	"github.com/tektoncd/pipeline/test"
	"go.opentelemetry.io/otel/codes"
	tracesdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"knative.dev/pkg/system"
)

func TestHTTPResolutionTrace(t *testing.T) {
	const token = "signed-http-query-sentinel"
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	url := server.URL + "/task?signature=" + token

	ctx, _ := ttesting.SetupFakeContext(t)
	exporter := tracetest.NewInMemoryExporter()
	provider := tracesdk.NewTracerProvider(tracesdk.WithSyncer(exporter))
	defer func() { _ = provider.Shutdown(ctx) }()
	resolverNamespace := resolverconfig.ResolversNamespace(system.Namespace())
	assets, cancel := frtesting.GetResolverFrameworkController(ctx, t, test.Data{
		ConfigMaps: []*corev1.ConfigMap{{
			ObjectMeta: metav1.ObjectMeta{Name: "http-resolver-config", Namespace: resolverNamespace},
		}, {
			ObjectMeta: metav1.ObjectMeta{Name: resolverconfig.GetFeatureFlagsConfigName(), Namespace: resolverNamespace},
			Data:       map[string]string{"enable-http-resolver": "true"},
		}},
	}, &httpresolver.Resolver{}, framework.WithTestTracerProvider(provider))
	defer cancel()

	taskCtx, taskSpan := provider.Tracer("TaskRunReconciler").Start(ctx, "TaskRun:Reconciler")
	defer taskSpan.End()
	requester := resource.NewCRDRequester(assets.Clients.ResolutionRequests, assets.Informers.ResolutionRequest.Lister())
	req := resource.NewRequest(resource.ResolverPayload{
		Name:      "request",
		Namespace: "test",
		ResolutionSpec: &v1beta1.ResolutionRequestSpec{Params: []pipelinev1.Param{{
			Name:  httpresolution.UrlParam,
			Value: *pipelinev1.NewStructuredValues(url),
		}}},
	})
	if _, err := requester.Submit(taskCtx, httpresolver.LabelValueHttpResolverType, req); !errors.Is(err, resolutioncommon.ErrRequestInProgress) {
		t.Fatalf("submitting ResolutionRequest: %v", err)
	}
	err := assets.Controller.Reconciler.Reconcile(assets.Ctx, "test/request")
	if err == nil || !strings.Contains(err.Error(), "requested URL '"+url+"' is not found") {
		t.Fatalf("expected the original HTTP 404 error, got %v", err)
	}

	failedSpans := map[string]bool{
		"ResolutionRequest:Reconcile": false,
		"ResolutionRequest:Resolve":   false,
		"Resolver:Resolve":            false,
	}
	for _, span := range exporter.GetSpans() {
		data, err := json.Marshal(span)
		if err != nil {
			t.Fatalf("encoding exported span %q: %v", span.Name, err)
		}
		if strings.Contains(string(data), token) {
			t.Errorf("span %q exported the signed URL token", span.Name)
		}
		if _, want := failedSpans[span.Name]; want {
			failedSpans[span.Name] = span.Status.Code == codes.Error
		}
		if span.Name == "ResolutionRequest:Reconcile" {
			parent := taskSpan.SpanContext()
			if span.SpanContext.TraceID() != parent.TraceID() || span.Parent.SpanID() != parent.SpanID() {
				t.Errorf("resolver reconcile trace/parent = %s/%s, want TaskRun trace/span %s/%s",
					span.SpanContext.TraceID(), span.Parent.SpanID(), parent.TraceID(), parent.SpanID())
			}
		}
	}
	for name, failed := range failedSpans {
		if !failed {
			t.Errorf("span %q was not exported with an error status", name)
		}
	}
}
