/*
Copyright 2025 The Tekton Authors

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

package v1beta1

import (
	"context"
	"encoding/json"
	"fmt"

	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	"github.com/tektoncd/pipeline/pkg/apis/version"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ComputeResourcesAnnotationKey is the annotation key used to preserve v1
// computeResources values that hold unresolved variable references (e.g.
// $(params.MEM)) across a conversion to v1beta1.
//
// v1beta1 stores compute resources as corev1.ResourceRequirements, whose values are
// parsed resource.Quantity and therefore cannot represent a variable reference. Without
// this annotation a v1 Task read and written back through a v1beta1 client would lose
// the reference, leaving the Task with no resource requirements at all.
//
// Like TaskDeprecationsAnnotationKey, the annotation is keyed by Task name so a
// Pipeline or PipelineRun embedding several Task specs round-trips correctly.
const ComputeResourcesAnnotationKey = "tekton.dev/v1ComputeResources"

type computeResourcesScopeKey struct{}

// withComputeResourcesScope returns a context whose TaskSpec conversions store their
// compute resources under a distinct annotation key. A TaskSpec embedded in a status
// (or in a retry status) shares its task name with the one in the spec, so without a
// scope one would consume the other's entry.
func withComputeResourcesScope(ctx context.Context, scope string) context.Context {
	parent, _ := ctx.Value(computeResourcesScopeKey{}).(string)
	return context.WithValue(ctx, computeResourcesScopeKey{}, parent+scope)
}

func computeResourcesKey(ctx context.Context, taskName string) string {
	scope, _ := ctx.Value(computeResourcesScopeKey{}).(string)
	return scope + taskName
}

// rawResources holds only the unresolved (variable reference) values of a
// ComputeResourceRequirements. Parsed quantities are deliberately not stored: they are
// carried by the v1beta1 object itself so edits made through v1beta1 are not reverted.
// +k8s:openapi-gen=false
type rawResources struct {
	Requests map[corev1.ResourceName]string `json:"requests,omitempty"`
	Limits   map[corev1.ResourceName]string `json:"limits,omitempty"`
}

func rawOf(cr v1.ComputeResourceRequirements) rawResources {
	return rawResources{Requests: cr.RawRequests, Limits: cr.RawLimits}
}

// restoreInto adds the raw references back onto cr. A resource that has a parsed value
// in cr (i.e. it was set through v1beta1 after the conversion) keeps that value.
func (r rawResources) restoreInto(cr *v1.ComputeResourceRequirements) {
	for k, v := range r.Requests {
		if _, ok := cr.Requests[k]; ok {
			continue
		}
		if cr.RawRequests == nil {
			cr.RawRequests = map[corev1.ResourceName]string{}
		}
		cr.RawRequests[k] = v
	}
	for k, v := range r.Limits {
		if _, ok := cr.Limits[k]; ok {
			continue
		}
		if cr.RawLimits == nil {
			cr.RawLimits = map[corev1.ResourceName]string{}
		}
		cr.RawLimits[k] = v
	}
}

// rawComputeResources
// +k8s:openapi-gen=false
type rawComputeResources struct {
	Steps        map[int]rawResources `json:"steps,omitempty"`
	StepTemplate *rawResources        `json:"stepTemplate,omitempty"`
	Sidecars     map[int]rawResources `json:"sidecars,omitempty"`
}

func (r rawComputeResources) isEmpty() bool {
	return len(r.Steps) == 0 && r.StepTemplate == nil && len(r.Sidecars) == 0
}

// rawComputeResourcesByTask
// +k8s:openapi-gen=false
type rawComputeResourcesByTask map[string]rawComputeResources

// serializeComputeResources stores the compute resources of source that hold unresolved
// variable references in the annotations of the v1beta1 object being converted to.
func serializeComputeResources(ctx context.Context, meta *metav1.ObjectMeta, source *v1.TaskSpec, taskName string) error {
	if meta == nil || source == nil {
		return nil
	}
	taskName = computeResourcesKey(ctx, taskName)
	raw := rawComputeResources{}
	for i, s := range source.Steps {
		if s.ComputeResources.HasUnresolvedReferences() {
			if raw.Steps == nil {
				raw.Steps = map[int]rawResources{}
			}
			raw.Steps[i] = rawOf(s.ComputeResources)
		}
	}
	if source.StepTemplate != nil && source.StepTemplate.ComputeResources.HasUnresolvedReferences() {
		r := rawOf(source.StepTemplate.ComputeResources)
		raw.StepTemplate = &r
	}
	for i, s := range source.Sidecars {
		if s.ComputeResources.HasUnresolvedReferences() {
			if raw.Sidecars == nil {
				raw.Sidecars = map[int]rawResources{}
			}
			raw.Sidecars[i] = rawOf(s.ComputeResources)
		}
	}
	if raw.isEmpty() {
		return nil
	}

	existing := rawComputeResourcesByTask{}
	if str, ok := meta.Annotations[ComputeResourcesAnnotationKey]; ok {
		if err := json.Unmarshal([]byte(str), &existing); err != nil {
			return fmt.Errorf("error serializing key %s from metadata: %w", ComputeResourcesAnnotationKey, err)
		}
	}
	existing[taskName] = raw
	return version.SerializeToMetadata(meta, existing, ComputeResourcesAnnotationKey)
}

// deserializeComputeResources restores the compute resources previously stored by
// serializeComputeResources onto sink, and drops the annotation once consumed.
func deserializeComputeResources(ctx context.Context, meta *metav1.ObjectMeta, sink *v1.TaskSpec, taskName string) error {
	if meta == nil || meta.Annotations == nil || sink == nil {
		return nil
	}
	str, ok := meta.Annotations[ComputeResourcesAnnotationKey]
	if !ok {
		return nil
	}
	taskName = computeResourcesKey(ctx, taskName)
	existing := rawComputeResourcesByTask{}
	if err := json.Unmarshal([]byte(str), &existing); err != nil {
		return fmt.Errorf("error deserializing key %s from metadata: %w", ComputeResourcesAnnotationKey, err)
	}
	raw, ok := existing[taskName]
	if !ok {
		return nil
	}

	for i, cr := range raw.Steps {
		if i >= len(sink.Steps) {
			return fmt.Errorf("deserialized step index %d is out of range of the target steps", i)
		}
		cr.restoreInto(&sink.Steps[i].ComputeResources)
	}
	if raw.StepTemplate != nil {
		if sink.StepTemplate == nil {
			sink.StepTemplate = &v1.StepTemplate{}
		}
		raw.StepTemplate.restoreInto(&sink.StepTemplate.ComputeResources)
	}
	for i, cr := range raw.Sidecars {
		if i >= len(sink.Sidecars) {
			return fmt.Errorf("deserialized sidecar index %d is out of range of the target sidecars", i)
		}
		cr.restoreInto(&sink.Sidecars[i].ComputeResources)
	}

	delete(existing, taskName)
	if len(existing) == 0 {
		delete(meta.Annotations, ComputeResourcesAnnotationKey)
		if len(meta.Annotations) == 0 {
			meta.Annotations = nil
		}
		return nil
	}
	updated, err := json.Marshal(existing)
	if err != nil {
		return err
	}
	meta.Annotations[ComputeResourcesAnnotationKey] = string(updated)
	return nil
}
