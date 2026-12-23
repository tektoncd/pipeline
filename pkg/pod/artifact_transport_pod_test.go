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

package pod

import (
	"strings"
	"testing"

	"github.com/tektoncd/pipeline/pkg/apis/config"
	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	entrypointpaths "github.com/tektoncd/pipeline/pkg/entrypoint/pipeline"
	"github.com/tektoncd/pipeline/test/names"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	logtesting "knative.dev/pkg/logging/testing"
	"knative.dev/pkg/system"
)

func TestPodArtifactTransportSelection(t *testing.T) {
	tests := []struct {
		name          string
		inputs        string
		artifacts     *v1.ArtifactDeclarations
		stepArtifacts *v1.StepArtifacts
		enabled       bool
		transport     int
		fetch         bool
		copy          bool
		inline        bool
		invalid       bool
	}{
		{name: "empty", artifacts: &v1.ArtifactDeclarations{}, enabled: true},
		{name: "reference input", artifacts: &v1.ArtifactDeclarations{Inputs: []v1.ArtifactDeclaration{{Name: "ref", Type: v1.ArtifactTypeReference}}}, inputs: `[{"name":"ref","reference":true}]`},
		{name: "reference output", artifacts: &v1.ArtifactDeclarations{Outputs: []v1.ArtifactDeclaration{{Name: "ref", Type: v1.ArtifactTypeReference}}}, enabled: true},
		{name: "inline input", artifacts: &v1.ArtifactDeclarations{Inputs: []v1.ArtifactDeclaration{{Name: "data"}}}, inputs: `[{"name":"data","inline":"dGVzdA==","path":"/tekton/artifacts/inputs/data"}]`, inline: true},
		{name: "output storage disabled", artifacts: &v1.ArtifactDeclarations{Outputs: []v1.ArtifactDeclaration{{Name: "data"}}}},
		{name: "step provenance only", stepArtifacts: &v1.StepArtifacts{Outputs: []v1.ArtifactDeclaration{{Name: "data"}}}, enabled: true},
		{name: "multiple producers", artifacts: &v1.ArtifactDeclarations{Outputs: []v1.ArtifactDeclaration{{Name: "data"}}}, enabled: true, transport: 1, copy: true},
		{name: "registry input", artifacts: &v1.ArtifactDeclarations{Inputs: []v1.ArtifactDeclaration{{Name: "data"}}}, inputs: `[{"name":"data","uri":"registry.example/data@sha256:abc","path":"/tekton/artifacts/inputs/data"}]`, transport: 1, fetch: true},
		{name: "registry input and output", artifacts: &v1.ArtifactDeclarations{Inputs: []v1.ArtifactDeclaration{{Name: "data"}}, Outputs: []v1.ArtifactDeclaration{{Name: "out"}}}, inputs: `[{"name":"data","uri":"registry.example/data@sha256:abc","path":"/tekton/artifacts/inputs/data"},{"name":"inline","inline":"dGVzdA==","path":"/tekton/artifacts/inputs/inline"}]`, enabled: true, transport: 1, fetch: true, copy: true},
		{name: "inline and output", artifacts: &v1.ArtifactDeclarations{Inputs: []v1.ArtifactDeclaration{{Name: "data"}}, Outputs: []v1.ArtifactDeclaration{{Name: "out"}}}, inputs: `[{"name":"data","inline":"dGVzdA==","path":"/tekton/artifacts/inputs/data"}]`, enabled: true, transport: 1, copy: true, inline: true},
		{name: "unresolved input", artifacts: &v1.ArtifactDeclarations{Inputs: []v1.ArtifactDeclaration{{Name: "data"}}}, transport: 1, copy: true},
		{name: "malformed inputs", artifacts: &v1.ArtifactDeclarations{Inputs: []v1.ArtifactDeclaration{{Name: "data"}}}, inputs: `{invalid`, invalid: true},
		{name: "invalid field type", artifacts: &v1.ArtifactDeclarations{Inputs: []v1.ArtifactDeclaration{{Name: "data"}}}, inputs: `[{"name":"data","reference":true,"path":42}]`, invalid: true},
		{name: "null inputs", artifacts: &v1.ArtifactDeclarations{Inputs: []v1.ArtifactDeclaration{{Name: "data"}}}, inputs: `null`, invalid: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fakek8s.NewSimpleClientset(&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}})
			store := config.NewStore(logtesting.TestLogger(t))
			store.OnConfigChanged(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()}, Data: map[string]string{"enable-artifacts": "true"}})
			store.OnConfigChanged(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()}})
			if tt.enabled {
				store.OnConfigChanged(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: config.GetArtifactStorageConfigName(), Namespace: system.Namespace()}, Data: map[string]string{"enabled": "true", "oci-repository": "registry.example/artifacts"}})
			}
			names.TestingSeed()
			tr := &v1.TaskRun{ObjectMeta: metav1.ObjectMeta{Name: "test-taskrun", Namespace: "default", Annotations: map[string]string{ReleaseAnnotation: fakeVersion}}}
			if tt.inputs != "" {
				tr.Annotations["tekton.dev/artifact-inputs"] = tt.inputs
			}
			task := v1.TaskSpec{Artifacts: tt.artifacts, Steps: []v1.Step{
				{Name: "one", Image: "bash", Command: []string{"echo", "/tekton/artifacts/outputs/data"}, Artifacts: tt.stepArtifacts},
				{Name: "two", Image: "bash", Command: []string{"echo", "/tekton/artifacts/outputs/data"}},
			}}
			builder := Builder{Images: images, KubeClient: client, EntrypointCache: fakeCache{}}
			pod, err := builder.Build(store.ToContext(t.Context()), tr, task)
			if tt.invalid {
				if err == nil || !strings.Contains(err.Error(), "parsing resolved artifact inputs") {
					t.Fatalf("Build error = %v, want invalid input error", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			fetch, copyFound, inlineFound := false, false, false
			for _, c := range pod.Spec.InitContainers {
				if c.Name == ContainerNamePrepare {
					mounted := false
					for _, env := range c.Env {
						if env.Name == entrypointpaths.InlineArtifactInputsEnv && env.Value == tt.inputs {
							inlineFound = true
						}
					}
					for _, mount := range c.VolumeMounts {
						if mount.Name == "tekton-internal-artifacts" && !mount.ReadOnly {
							mounted = true
						}
					}
					if mounted != tt.inline {
						t.Errorf("prepare artifact mount = %v, want %v", mounted, tt.inline)
					}
				}
				if c.Image != images.ArtifactTransportImage {
					continue
				}
				count++
				fetch = fetch || c.Name == ContainerNameArtifactFetch
				copyFound = copyFound || c.Name == ContainerNameArtifactTransportCopy
				for _, arg := range c.Command {
					if arg == "--copy-to="+artifactTransportBinary {
						copyFound = true
						mounted := false
						for _, mount := range c.VolumeMounts {
							mounted = mounted || (mount.Name == binVolumeName && !mount.ReadOnly)
						}
						if !mounted {
							t.Error("fetch-and-copy requires a writable bin mount")
						}
					}
				}
			}
			if count != tt.transport || fetch != tt.fetch || copyFound != tt.copy || inlineFound != tt.inline {
				t.Errorf("transport=%d fetch=%v copy=%v inline=%v, want %d %v %v %v", count, fetch, copyFound, inlineFound, tt.transport, tt.fetch, tt.copy, tt.inline)
			}
			if tt.inputs != "" {
				for _, c := range pod.Spec.Containers {
					for _, arg := range c.Args {
						if arg == "-artifact_inputs" {
							t.Errorf("resolved inputs still passed to step %s", c.Name)
						}
					}
				}
			}
		})
	}
}
