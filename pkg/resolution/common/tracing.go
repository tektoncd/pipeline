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

package common

import (
	"context"

	"go.opentelemetry.io/otel/propagation"
)

const traceAnnotationPrefix = "resolution.tekton.dev/"

// TraceContextAnnotations carries W3C trace context, but not baggage, across
// the ResolutionRequest API.
func TraceContextAnnotations(ctx context.Context) map[string]string {
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	if len(carrier) == 0 {
		return nil
	}
	annotations := make(map[string]string, len(carrier))
	for key, value := range carrier {
		annotations[traceAnnotationPrefix+key] = value
	}
	return annotations
}

// ExtractTraceContext restores the parent of resolver reconciliation.
func ExtractTraceContext(ctx context.Context, annotations map[string]string) context.Context {
	return propagation.TraceContext{}.Extract(ctx, propagation.MapCarrier{
		"traceparent": annotations[traceAnnotationPrefix+"traceparent"],
		"tracestate":  annotations[traceAnnotationPrefix+"tracestate"],
	})
}
