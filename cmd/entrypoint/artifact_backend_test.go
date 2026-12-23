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

package main

import (
	"strings"
	"testing"

	"github.com/tektoncd/pipeline/pkg/entrypoint"
)

func TestConfigureArtifactProvider(t *testing.T) {
	tests := []struct {
		name        string
		backend     string
		inputs      []entrypoint.ArtifactInput
		outputs     []entrypoint.ArtifactOutput
		wantBackend string
		wantError   string
	}{
		{
			name:        "OCI upload",
			backend:     "oci",
			outputs:     []entrypoint.ArtifactOutput{{Name: "output"}},
			wantBackend: "oci",
		},
		{
			name:        "OCI input",
			backend:     "oci",
			inputs:      []entrypoint.ArtifactInput{{Name: "input"}},
			wantBackend: "oci",
		},
		{
			name:      "unsupported upload backend",
			backend:   "unknown",
			outputs:   []entrypoint.ArtifactOutput{{Name: "output"}},
			wantError: `unknown artifact storage backend "unknown"`,
		},
		{
			name:      "unsupported input backend",
			backend:   "unknown",
			inputs:    []entrypoint.ArtifactInput{{Name: "input"}},
			wantError: `unknown artifact storage backend "unknown"`,
		},
		{
			name:      "empty backend with artifacts",
			outputs:   []entrypoint.ArtifactOutput{{Name: "output"}},
			wantError: `unknown artifact storage backend ""`,
		},
		{
			name:    "no artifacts leaves backend unused",
			backend: "unknown",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &entrypoint.Entrypointer{
				ArtifactInputs:  tt.inputs,
				ArtifactOutputs: tt.outputs,
			}
			err := configureArtifactProvider(e, tt.backend, true, "/tmp/docker-config")
			if tt.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantError) {
					t.Fatalf("configureArtifactProvider() error = %v, want %q", err, tt.wantError)
				}
				if e.ArtifactProvider != nil {
					t.Fatal("provider configured for unsupported backend")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantBackend == "" {
				if e.ArtifactProvider != nil {
					t.Fatal("provider configured without artifacts")
				}
				return
			}
			if e.ArtifactProvider == nil || e.ArtifactProvider.Name() != tt.wantBackend {
				t.Fatalf("provider = %v, want backend %q", e.ArtifactProvider, tt.wantBackend)
			}
		})
	}
}
