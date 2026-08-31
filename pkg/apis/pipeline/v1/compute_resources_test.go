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
package v1

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestComputeResourceRequirements_UnmarshalJSON(t *testing.T) {
	tests := []struct {
		name    string
		json    string
		want    ComputeResourceRequirements
		wantErr bool
	}{{
		name: "valid quantities",
		json: `{"requests":{"cpu":"100m","memory":"128Mi"},"limits":{"cpu":"200m","memory":"256Mi"}}`,
		want: ComputeResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("200m"),
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
		},
	}, {
		name: "param reference in requests",
		json: `{"requests":{"memory":"$(params.MEM)"},"limits":{"memory":"256Mi"}}`,
		want: ComputeResourceRequirements{
			Limits: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
			RawRequests: map[corev1.ResourceName]string{
				corev1.ResourceMemory: "$(params.MEM)",
			},
		},
	}, {
		name: "all param references",
		json: `{"requests":{"cpu":"$(params.CPU)","memory":"$(params.MEM)"},"limits":{"cpu":"$(params.CPU_LIMIT)"}}`,
		want: ComputeResourceRequirements{
			RawRequests: map[corev1.ResourceName]string{
				corev1.ResourceCPU:    "$(params.CPU)",
				corev1.ResourceMemory: "$(params.MEM)",
			},
			RawLimits: map[corev1.ResourceName]string{
				corev1.ResourceCPU: "$(params.CPU_LIMIT)",
			},
		},
	}, {
		name: "task result reference",
		json: `{"requests":{"memory":"$(tasks.get-config.results.memory)"}}`,
		want: ComputeResourceRequirements{
			RawRequests: map[corev1.ResourceName]string{
				corev1.ResourceMemory: "$(tasks.get-config.results.memory)",
			},
		},
	}, {
		name: "empty",
		json: `{}`,
		want: ComputeResourceRequirements{},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got ComputeResourceRequirements
			err := json.Unmarshal([]byte(tt.json), &got)
			if (err != nil) != tt.wantErr {
				t.Errorf("UnmarshalJSON() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if d := cmp.Diff(tt.want, got); d != "" {
				t.Errorf("UnmarshalJSON() diff (-want +got):\n%s", d)
			}
		})
	}
}

func TestComputeResourceRequirements_MarshalJSON(t *testing.T) {
	tests := []struct {
		name  string
		input ComputeResourceRequirements
		want  map[string]interface{} // compare as maps to avoid ordering issues
	}{{
		name: "valid quantities roundtrip",
		input: ComputeResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("100m"),
			},
		},
		want: map[string]interface{}{
			"requests": map[string]interface{}{"cpu": "100m"},
		},
	}, {
		name: "raw values serialize as strings",
		input: ComputeResourceRequirements{
			RawRequests: map[corev1.ResourceName]string{
				corev1.ResourceMemory: "$(params.MEM)",
			},
		},
		want: map[string]interface{}{
			"requests": map[string]interface{}{"memory": "$(params.MEM)"},
		},
	}, {
		name: "mixed parsed and raw",
		input: ComputeResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("100m"),
			},
			RawRequests: map[corev1.ResourceName]string{
				corev1.ResourceMemory: "$(params.MEM)",
			},
			Limits: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
		},
		want: map[string]interface{}{
			"requests": map[string]interface{}{
				"cpu":    "100m",
				"memory": "$(params.MEM)",
			},
			"limits": map[string]interface{}{
				"memory": "256Mi",
			},
		},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := json.Marshal(tt.input)
			if err != nil {
				t.Fatalf("MarshalJSON() error: %v", err)
			}
			var gotMap map[string]interface{}
			if err := json.Unmarshal(got, &gotMap); err != nil {
				t.Fatalf("failed to parse marshaled JSON: %v", err)
			}
			if d := cmp.Diff(tt.want, gotMap); d != "" {
				t.Errorf("MarshalJSON() diff (-want +got):\n%s", d)
			}
		})
	}
}

func TestComputeResourceRequirements_ToK8s(t *testing.T) {
	tests := []struct {
		name    string
		input   ComputeResourceRequirements
		want    corev1.ResourceRequirements
		wantErr bool
	}{{
		name: "fully resolved",
		input: ComputeResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("100m"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
		},
		want: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("100m"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceMemory: resource.MustParse("256Mi"),
			},
		},
	}, {
		name: "unresolved param reference",
		input: ComputeResourceRequirements{
			RawRequests: map[corev1.ResourceName]string{
				corev1.ResourceMemory: "$(params.MEM)",
			},
		},
		wantErr: true,
	}, {
		name:  "empty is valid",
		input: ComputeResourceRequirements{},
		want:  corev1.ResourceRequirements{},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.input.ToK8s()
			if (err != nil) != tt.wantErr {
				t.Errorf("ToK8s() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err == nil {
				if d := cmp.Diff(tt.want, got); d != "" {
					t.Errorf("ToK8s() diff (-want +got):\n%s", d)
				}
			}
		})
	}
}

func TestComputeResourceRequirements_ApplyReplacements(t *testing.T) {
	input := ComputeResourceRequirements{
		RawRequests: map[corev1.ResourceName]string{
			corev1.ResourceMemory: "$(params.MEM)",
			corev1.ResourceCPU:    "$(params.CPU)",
		},
		RawLimits: map[corev1.ResourceName]string{
			corev1.ResourceMemory: "$(params.MEM_LIMIT)",
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("500m"),
		},
	}

	replacements := map[string]string{
		"params.MEM":       "128Mi",
		"params.CPU":       "100m",
		"params.MEM_LIMIT": "256Mi",
	}

	got := input.ApplyReplacements(replacements)

	want := ComputeResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse("128Mi"),
			corev1.ResourceCPU:    resource.MustParse("100m"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("500m"),
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
	}

	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("ApplyReplacements() diff (-want +got):\n%s", d)
	}
	if got.HasUnresolvedReferences() {
		t.Error("expected all references to be resolved")
	}
}

func TestComputeResourceRequirements_ApplyReplacements_Partial(t *testing.T) {
	input := ComputeResourceRequirements{
		RawRequests: map[corev1.ResourceName]string{
			corev1.ResourceMemory: "$(params.MEM)",
			corev1.ResourceCPU:    "$(params.CPU)",
		},
	}

	// Only resolve one of the two
	replacements := map[string]string{
		"params.MEM": "128Mi",
	}

	got := input.ApplyReplacements(replacements)

	if !got.HasUnresolvedReferences() {
		t.Error("expected unresolved references to remain")
	}
	wantRequests := corev1.ResourceList{
		corev1.ResourceMemory: resource.MustParse("128Mi"),
	}
	if d := cmp.Diff(wantRequests, got.Requests); d != "" {
		t.Errorf("Requests diff (-want +got):\n%s", d)
	}
	if got.RawRequests[corev1.ResourceCPU] != "$(params.CPU)" {
		t.Errorf("expected CPU to remain unresolved, got %q", got.RawRequests[corev1.ResourceCPU])
	}
}

func TestComputeResourceRequirements_IsZero(t *testing.T) {
	if !(ComputeResourceRequirements{}).IsZero() {
		t.Error("empty should be zero")
	}
	if (ComputeResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m")},
	}).IsZero() {
		t.Error("with requests should not be zero")
	}
	if (ComputeResourceRequirements{
		RawRequests: map[corev1.ResourceName]string{corev1.ResourceCPU: "$(params.CPU)"},
	}).IsZero() {
		t.Error("with raw requests should not be zero")
	}
}

func TestComputeResourceRequirements_JSONRoundTrip(t *testing.T) {
	// Verify that marshal → unmarshal produces identical results
	original := ComputeResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("100m"),
		},
		RawRequests: map[corev1.ResourceName]string{
			corev1.ResourceMemory: "$(params.MEM)",
		},
		Limits: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
		RawLimits: map[corev1.ResourceName]string{
			corev1.ResourceCPU: "$(params.CPU_LIMIT)",
		},
	}

	data, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("Marshal error: %v", err)
	}

	var roundTripped ComputeResourceRequirements
	if err := json.Unmarshal(data, &roundTripped); err != nil {
		t.Fatalf("Unmarshal error: %v", err)
	}

	if d := cmp.Diff(original, roundTripped); d != "" {
		t.Errorf("Round trip diff (-original +roundTripped):\n%s", d)
	}
}

func TestComputeResourceRequirements_UnmarshalNumericValues(t *testing.T) {
	// Kubernetes allows bare numbers for resource quantities (e.g. cpu: 500)
	jsonData := `{"requests":{"cpu":500,"memory":"128Mi"},"limits":{"cpu":"1","memory":5000}}`
	var cr ComputeResourceRequirements
	if err := json.Unmarshal([]byte(jsonData), &cr); err != nil {
		t.Fatalf("Unmarshal error: %v", err)
	}
	if cr.Requests.Cpu().String() != "500" {
		t.Errorf("expected cpu request 500, got %s", cr.Requests.Cpu())
	}
	if cr.Requests.Memory().String() != "128Mi" {
		t.Errorf("expected memory request 128Mi, got %s", cr.Requests.Memory())
	}
	if cr.Limits.Cpu().String() != "1" {
		t.Errorf("expected cpu limit 1, got %s", cr.Limits.Cpu())
	}
	if cr.Limits.Memory().String() != "5k" {
		t.Errorf("expected memory limit 5000, got %s", cr.Limits.Memory())
	}
	if cr.HasUnresolvedReferences() {
		t.Error("numeric values should not be unresolved references")
	}
}

func TestFromK8sResourceRequirements(t *testing.T) {
	k8s := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU: resource.MustParse("100m"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse("256Mi"),
		},
	}
	got := FromK8sResourceRequirements(k8s)
	if d := cmp.Diff(k8s.Requests, got.Requests); d != "" {
		t.Errorf("Requests diff: %s", d)
	}
	if d := cmp.Diff(k8s.Limits, got.Limits); d != "" {
		t.Errorf("Limits diff: %s", d)
	}
	if got.HasUnresolvedReferences() {
		t.Error("k8s conversion should not have unresolved references")
	}
}

func TestComputeResourceRequirements_ApplyReplacements_InvalidQuantity(t *testing.T) {
	input := ComputeResourceRequirements{
		RawRequests: map[corev1.ResourceName]string{
			corev1.ResourceMemory: "$(params.MEM)",
		},
	}

	// Substituting an invalid quantity leaves it in RawRequests
	replacements := map[string]string{
		"params.MEM": "notanumber",
	}

	got := input.ApplyReplacements(replacements)

	if !got.HasUnresolvedReferences() {
		t.Error("expected unresolved references for invalid quantity")
	}
	if got.RawRequests[corev1.ResourceMemory] != "notanumber" {
		t.Errorf("expected raw value 'notanumber', got %q", got.RawRequests[corev1.ResourceMemory])
	}

	// ToK8s should fail with a clear error
	_, err := got.ToK8s()
	if err == nil {
		t.Fatal("expected error from ToK8s with unresolved references")
	}
	if !strings.Contains(err.Error(), "not valid quantities") {
		t.Errorf("expected 'not valid quantities' error, got: %v", err)
	}
}

func TestComputeResourceRequirements_ApplyReplacements_PartialSubstitution(t *testing.T) {
	// Partial substitution like "$(params.prefix)-100m" produces an invalid quantity
	input := ComputeResourceRequirements{
		RawRequests: map[corev1.ResourceName]string{
			corev1.ResourceCPU: "$(params.prefix)-100m",
		},
	}

	replacements := map[string]string{
		"params.prefix": "some",
	}

	got := input.ApplyReplacements(replacements)

	// "some-100m" is not a valid quantity, so it stays in RawRequests
	if !got.HasUnresolvedReferences() {
		t.Error("expected unresolved references for partial substitution result")
	}
	if got.RawRequests[corev1.ResourceCPU] != "some-100m" {
		t.Errorf("expected raw value 'some-100m', got %q", got.RawRequests[corev1.ResourceCPU])
	}
}

func TestComputeResourceRequirements_Validate(t *testing.T) {
	tests := []struct {
		name    string
		input   ComputeResourceRequirements
		wantErr bool
	}{{
		name: "valid variable reference",
		input: ComputeResourceRequirements{
			RawRequests: map[corev1.ResourceName]string{
				corev1.ResourceMemory: "$(params.MEM)",
			},
		},
		wantErr: false,
	}, {
		name: "invalid raw value - not a variable reference",
		input: ComputeResourceRequirements{
			RawRequests: map[corev1.ResourceName]string{
				corev1.ResourceMemory: "notaref",
			},
		},
		wantErr: true,
	}, {
		name:    "no raw values - valid",
		input:   ComputeResourceRequirements{},
		wantErr: false,
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := tt.input.Validate("computeResources")
			if (errs != nil) != tt.wantErr {
				t.Errorf("Validate() error = %v, wantErr %v", errs, tt.wantErr)
			}
		})
	}
}

func TestComputeResourceRequirements_Validate_VariableReferenceForms(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		wantErr bool
	}{
		{name: "plain reference", value: "$(params.MEM)"},
		{name: "reference with a quantity suffix", value: "$(params.SIZE)Mi"},
		{name: "reference with a prefix and a suffix", value: "1$(params.SIZE)0Mi"},
		{name: "bracket notation", value: `$(params["my.mem"])`},
		{name: "result reference", value: "$(tasks.a.results.mem)"},
		{name: "two references", value: "$(params.A)$(params.B)"},
		{name: "unclosed reference", value: "$(params.MEM", wantErr: true},
		{name: "second reference unclosed", value: "$(params.A)$(params.B", wantErr: true},
		{name: "not a reference at all", value: "notaref", wantErr: true},
		{name: "empty", value: "", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := ComputeResourceRequirements{
				RawRequests: map[corev1.ResourceName]string{corev1.ResourceMemory: tt.value},
			}
			if errs := r.Validate("computeResources"); (errs != nil) != tt.wantErr {
				t.Errorf("Validate(%q) error = %v, wantErr %v", tt.value, errs, tt.wantErr)
			}
		})
	}
}

func TestComputeResourceRequirements_Merge(t *testing.T) {
	tests := []struct {
		name     string
		base     ComputeResourceRequirements
		override ComputeResourceRequirements
		want     ComputeResourceRequirements
	}{{
		name: "override wins, other keys are kept",
		base: ComputeResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("100m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
		},
		override: ComputeResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")},
		},
		want: ComputeResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("200m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
		},
	}, {
		name: "raw values from the base survive the merge",
		base: ComputeResourceRequirements{
			RawRequests: map[corev1.ResourceName]string{corev1.ResourceMemory: "$(params.MEM)"},
		},
		override: ComputeResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")},
		},
		want: ComputeResourceRequirements{
			Requests:    corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("200m")},
			RawRequests: map[corev1.ResourceName]string{corev1.ResourceMemory: "$(params.MEM)"},
		},
	}, {
		name: "raw values from the override survive the merge",
		base: ComputeResourceRequirements{
			Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
		},
		override: ComputeResourceRequirements{
			RawLimits: map[corev1.ResourceName]string{corev1.ResourceCPU: "$(params.CPU)"},
		},
		want: ComputeResourceRequirements{
			Limits:    corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
			RawLimits: map[corev1.ResourceName]string{corev1.ResourceCPU: "$(params.CPU)"},
		},
	}, {
		name: "a raw override replaces a parsed base value",
		base: ComputeResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
		},
		override: ComputeResourceRequirements{
			RawRequests: map[corev1.ResourceName]string{corev1.ResourceMemory: "$(params.MEM)"},
		},
		want: ComputeResourceRequirements{
			RawRequests: map[corev1.ResourceName]string{corev1.ResourceMemory: "$(params.MEM)"},
		},
	}, {
		name: "a parsed override replaces a raw base value",
		base: ComputeResourceRequirements{
			RawRequests: map[corev1.ResourceName]string{corev1.ResourceMemory: "$(params.MEM)"},
		},
		override: ComputeResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
		},
		want: ComputeResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
		},
	}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.base.Merge(tt.override)
			if d := cmp.Diff(tt.want, got); d != "" {
				t.Errorf("Merge() diff (-want +got): %s", d)
			}
		})
	}
}

func TestComputeResourceRequirementsClaims(t *testing.T) {
	var cr ComputeResourceRequirements
	if err := json.Unmarshal([]byte(`{"requests":{"cpu":"1"},"claims":[{"name":"accelerator"}]}`), &cr); err != nil {
		t.Fatal(err)
	}
	want := []corev1.ResourceClaim{{Name: "accelerator"}}
	if d := cmp.Diff(want, cr.Claims); d != "" {
		t.Errorf("claims after unmarshal: %s", d)
	}
	k8s, err := cr.ApplyReplacements(nil).ToK8s()
	if err != nil {
		t.Fatal(err)
	}
	if d := cmp.Diff(want, k8s.Claims); d != "" {
		t.Errorf("claims after ToK8s: %s", d)
	}
	b, err := json.Marshal(cr)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"claims":[{"name":"accelerator"}]`) {
		t.Errorf("claims lost on marshal: %s", b)
	}
	merged := ComputeResourceRequirements{}.Merge(cr)
	if d := cmp.Diff(want, merged.Claims); d != "" {
		t.Errorf("claims after Merge: %s", d)
	}
}
