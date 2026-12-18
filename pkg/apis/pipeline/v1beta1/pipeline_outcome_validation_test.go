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

package v1beta1_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tektoncd/pipeline/pkg/apis/config"
	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	"github.com/tektoncd/pipeline/pkg/apis/pipeline/v1beta1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"knative.dev/pkg/apis"
)

func outcomeAdmissionSpec() *v1.PipelineSpec {
	return &v1.PipelineSpec{
		Outcome: &v1.PipelineOutcomeSpec{Result: "report"},
		Tasks:   []v1.PipelineTask{{Name: "produce", TaskRef: &v1.TaskRef{Name: "produce"}}},
		Results: []v1.PipelineResult{{
			Name: "report", Type: v1.ResultsTypeObject,
			Value: v1.ResultValue{Type: v1.ParamTypeObject, ObjectVal: map[string]string{
				"reason": "$(tasks.produce.results.reason)",
			}},
		}},
	}
}

func TestBetaOutcomeAdmission(t *testing.T) {
	for _, tc := range []struct {
		name       string
		enabled    bool
		selector   string
		annotation string
		legacy     bool
		wantError  string
	}{
		{name: "enabled", enabled: true, selector: "report"},
		{name: "disabled", selector: "report", wantError: "enable-pipelinerun-outcomes"},
		{name: "undeclared result", enabled: true, selector: "missing", wantError: "outcome.result"},
		{name: "expression selector", enabled: true, selector: "$(params.selector)", wantError: "outcome.result"},
		{name: "malformed annotation", enabled: true, selector: "report", annotation: "{", wantError: "metadata.annotations"},
		{name: "removed resources remain rejected", enabled: true, selector: "report", legacy: true, wantError: "spec.resources"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := *config.DefaultFeatureFlags
			flags.EnablePipelineRunOutcomes = tc.enabled
			ctx := config.ToContext(t.Context(), &config.Config{FeatureFlags: &flags})
			spec := outcomeAdmissionSpec()
			spec.Outcome.Result = tc.selector
			p := &v1beta1.Pipeline{}
			if err := p.ConvertFrom(ctx, &v1.Pipeline{
				ObjectMeta: metav1.ObjectMeta{Name: "pipeline"}, Spec: *spec,
			}); err != nil {
				t.Fatal(err)
			}
			pr := &v1beta1.PipelineRun{}
			if err := pr.ConvertFrom(ctx, &v1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "run"},
				Spec:       v1.PipelineRunSpec{PipelineSpec: spec},
			}); err != nil {
				t.Fatal(err)
			}
			if tc.annotation != "" {
				p.Annotations["tekton.dev/v1.pipeline-outcome"] = tc.annotation
				pr.Annotations["tekton.dev/v1.pipelinerun-spec-outcome"] = tc.annotation
			}
			if tc.legacy {
				p.Spec.Resources = []v1beta1.PipelineDeclaredResource{{Name: "legacy", Type: "git"}}
				pr.Spec.Resources = []v1beta1.PipelineResourceBinding{{Name: "legacy"}}
			}
			for _, surface := range []struct {
				name     string
				validate func(context.Context) *apis.FieldError
			}{
				{name: "Pipeline", validate: p.Validate},
				{name: "PipelineRun", validate: pr.Validate},
			} {
				t.Run(surface.name, func(t *testing.T) {
					err := surface.validate(ctx)
					if tc.wantError == "" {
						if err != nil {
							t.Fatalf("Validate() = %v", err)
						}
					} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
						t.Fatalf("Validate() = %v, want %q", err, tc.wantError)
					}
				})
			}
		})
	}
}

func TestBetaOutcomeSelectorImmutable(t *testing.T) {
	for _, tc := range []struct {
		name      string
		before    string
		after     string
		wantError bool
	}{
		{name: "unchanged", before: "report", after: "report"},
		{name: "changed", before: "report", after: "alternate", wantError: true},
		{name: "removed", before: "report", wantError: true},
		{name: "added", after: "report", wantError: true},
		{name: "no selector"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := *config.DefaultFeatureFlags
			flags.EnablePipelineRunOutcomes = true
			ctx := config.ToContext(t.Context(), &config.Config{FeatureFlags: &flags})
			spec := outcomeAdmissionSpec()
			alternate := spec.Results[0]
			alternate.Name = "alternate"
			spec.Results = append(spec.Results, alternate)
			if tc.before == "" {
				spec.Outcome = nil
			} else {
				spec.Outcome.Result = tc.before
			}
			old := &v1beta1.PipelineRun{}
			if err := old.ConvertFrom(ctx, &v1.PipelineRun{
				ObjectMeta: metav1.ObjectMeta{Name: "run"},
				Spec:       v1.PipelineRunSpec{PipelineSpec: spec},
				Status: v1.PipelineRunStatus{PipelineRunStatusFields: v1.PipelineRunStatusFields{
					StartTime: &metav1.Time{Time: time.Unix(1, 0)},
				}},
			}); err != nil {
				t.Fatal(err)
			}
			updated := old.DeepCopy()
			if updated.Annotations == nil {
				updated.Annotations = map[string]string{}
			}
			updated.Annotations["example.dev/note"] = "metadata update"
			if tc.after == "" {
				delete(updated.Annotations, "tekton.dev/v1.pipelinerun-spec-outcome")
			} else {
				updated.Annotations["tekton.dev/v1.pipelinerun-spec-outcome"] = `{"result":"` + tc.after + `"}`
			}
			err := updated.Validate(apis.WithinUpdate(ctx, old))
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "only status updates are allowed") {
					t.Fatalf("Validate() = %v, want immutable spec error", err)
				}
			} else if err != nil {
				t.Fatalf("metadata-only update rejected: %v", err)
			}
		})
	}
}
