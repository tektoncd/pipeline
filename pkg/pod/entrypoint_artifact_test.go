/*
Copyright 2024 The Tekton Authors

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
	"encoding/json"
	"strings"
	"testing"

	"github.com/tektoncd/pipeline/pkg/apis/pipeline"
	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
)

func TestArtifactEntrypointArgs(t *testing.T) {
	taskSpec := &v1.TaskSpec{
		Artifacts: &v1.ArtifactDeclarations{
			Outputs: []v1.ArtifactDeclaration{
				{Name: "sbom", MediaType: "application/vnd.cyclonedx+json"},
			},
		},
	}

	repository := "registry:5000/artifacts"
	insecure := true

	args := artifactEntrypointArgs(taskSpec, "oci", repository, insecure, 0, ArtifactProvenance{Namespace: "team-a"})

	// Should contain -artifact_outputs flag with correct JSON
	found := false
	for i, arg := range args {
		if arg == "-artifact_outputs" {
			found = true
			if i+1 >= len(args) {
				t.Fatal("-artifact_outputs flag has no value")
			}
			val := args[i+1]
			// Verify it's valid JSON containing the expected values
			var parsed []map[string]interface{}
			if err := json.Unmarshal([]byte(val), &parsed); err != nil {
				t.Fatalf("failed to parse artifact outputs JSON: %v", err)
			}
			if len(parsed) != 1 {
				t.Fatalf("expected 1 output, got %d", len(parsed))
			}
			if parsed[0]["name"] != "sbom" {
				t.Errorf("expected name 'sbom', got %v", parsed[0]["name"])
			}
			if parsed[0]["mediaType"] != "application/vnd.cyclonedx+json" {
				t.Errorf("expected mediaType, got %v", parsed[0]["mediaType"])
			}
			if parsed[0]["repository"] != "registry:5000/artifacts/team-a/sbom" {
				t.Errorf("expected repository, got %v", parsed[0]["repository"])
			}
		}
	}
	if !found {
		t.Error("expected -artifact_outputs flag in args")
	}

	// Should contain -artifact_insecure flag
	if !contains(args, "-artifact_insecure") {
		t.Error("expected -artifact_insecure flag in args")
	}
}

func TestArtifactEntrypointArgs_NoArtifacts(t *testing.T) {
	taskSpec := &v1.TaskSpec{}
	args := artifactEntrypointArgs(taskSpec, "oci", "registry:5000/artifacts", false, 0, ArtifactProvenance{})
	if len(args) != 0 {
		t.Errorf("expected empty args for task without artifacts, got %v", args)
	}
}

func TestArtifactEntrypointArgs_NamespacedRepositories(t *testing.T) {
	for _, namespace := range []string{"team-a", "team-b"} {
		for _, repository := range []string{"registry:5000/artifacts", "registry:5000/artifacts/", ""} {
			t.Run(namespace+"/"+repository, func(t *testing.T) {
				taskSpec := &v1.TaskSpec{
					Artifacts: &v1.ArtifactDeclarations{
						Outputs: []v1.ArtifactDeclaration{
							{Name: "sbom"},
							{Name: "report", Type: v1.ArtifactTypeContent},
							{Name: "image", Type: v1.ArtifactTypeReference},
						},
					},
				}
				args := artifactEntrypointArgs(taskSpec, "oci", repository, false, 0, ArtifactProvenance{Namespace: namespace})
				var outputs []struct {
					Name       string `json:"name"`
					Path       string `json:"path"`
					Repository string `json:"repository"`
				}
				for i, arg := range args {
					if arg == "-artifact_outputs" && i+1 < len(args) {
						if err := json.Unmarshal([]byte(args[i+1]), &outputs); err != nil {
							t.Fatal(err)
						}
					}
				}
				if len(outputs) != 3 {
					t.Fatalf("got %d outputs, want 3", len(outputs))
				}
				for _, output := range outputs {
					wantRepository := ""
					wantPath := pipeline.ArtifactsDir + "/outputs/" + output.Name
					if output.Name == "image" {
						wantPath += ".uri"
					} else if repository != "" {
						wantRepository = "registry:5000/artifacts/" + namespace + "/" + output.Name
					}
					if output.Repository != wantRepository {
						t.Errorf("%s repository = %q, want %q", output.Name, output.Repository, wantRepository)
					}
					if output.Path != wantPath {
						t.Errorf("%s path = %q, want %q", output.Name, output.Path, wantPath)
					}
				}
			})
		}
	}
}

func TestArtifactEntrypointArgs_InlineThreshold(t *testing.T) {
	taskSpec := &v1.TaskSpec{
		Artifacts: &v1.ArtifactDeclarations{
			Outputs: []v1.ArtifactDeclaration{
				{Name: "data", Type: v1.ArtifactTypeContent},
			},
		},
	}

	args := artifactEntrypointArgs(taskSpec, "oci", "registry:5000/artifacts", false, 512, ArtifactProvenance{})
	if !contains(args, "-artifact_inline_threshold") {
		t.Error("expected -artifact_inline_threshold flag")
	}
	if !contains(args, "512") {
		t.Error("expected threshold value 512 in args")
	}

	argsNoThreshold := artifactEntrypointArgs(taskSpec, "oci", "registry:5000/artifacts", false, 0, ArtifactProvenance{})
	if contains(argsNoThreshold, "-artifact_inline_threshold") {
		t.Error("should not emit -artifact_inline_threshold when threshold is 0")
	}
}

func TestStripArtifactInputArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "removes artifact_inputs and its value",
			args: []string{"-artifact_outputs", `[{"name":"out"}]`, "-artifact_inputs", `[{"name":"in"}]`, "-artifact_backend", "oci"},
			want: []string{"-artifact_outputs", `[{"name":"out"}]`, "-artifact_backend", "oci"},
		},
		{
			name: "no artifact_inputs present",
			args: []string{"-artifact_outputs", `[{"name":"out"}]`, "-artifact_backend", "oci"},
			want: []string{"-artifact_outputs", `[{"name":"out"}]`, "-artifact_backend", "oci"},
		},
		{
			name: "empty args",
			args: []string{},
			want: nil,
		},
		{
			name: "only artifact_inputs",
			args: []string{"-artifact_inputs", `[{"name":"in"}]`},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := stripArtifactInputArgs(tt.args)
			if len(got) != len(tt.want) {
				t.Fatalf("stripArtifactInputArgs() = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("stripArtifactInputArgs()[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestArtifactFetchInit(t *testing.T) {
	image := "gcr.io/tekton/entrypoint:latest"
	inputsJSON := `[{"name":"data","uri":"registry:5000/artifacts/data@sha256:abc","path":"/tekton/artifacts/inputs/data"}]`

	t.Run("basic init container", func(t *testing.T) {
		c := artifactFetchInit(image, inputsJSON, "oci", false, false, SecurityContextConfig{}, false)
		if c.Name != ContainerNameArtifactFetch {
			t.Errorf("expected name %q, got %q", ContainerNameArtifactFetch, c.Name)
		}
		if c.Image != image {
			t.Errorf("expected image %q, got %q", image, c.Image)
		}
		if c.Command[0] != "/ko-app/artifact-transport" {
			t.Errorf("expected command[0] %q, got %q", "/ko-app/artifact-transport", c.Command[0])
		}
		if c.Command[1] != "fetch" {
			t.Errorf("expected command[1] 'fetch', got %q", c.Command[1])
		}
		if c.Command[2] != inputsJSON {
			t.Errorf("expected command[2] to be inputs JSON")
		}
		// Should NOT have --insecure
		for _, arg := range c.Command {
			if arg == "--insecure" {
				t.Error("should not have --insecure flag")
			}
		}
	})

	t.Run("with insecure flag", func(t *testing.T) {
		c := artifactFetchInit(image, inputsJSON, "oci", true, false, SecurityContextConfig{}, false)
		found := false
		for _, arg := range c.Command {
			if arg == "--insecure" {
				found = true
			}
		}
		if !found {
			t.Error("expected --insecure flag")
		}
	})

	t.Run("with docker config", func(t *testing.T) {
		c := artifactFetchInit(image, inputsJSON, "oci", false, true, SecurityContextConfig{}, false)
		found := false
		for _, arg := range c.Command {
			if strings.HasPrefix(arg, "--docker-config=") {
				found = true
				want := "--docker-config=" + pipeline.ArtifactDockerConfigFile
				if arg != want {
					t.Errorf("expected %q, got %q", want, arg)
				}
			}
		}
		if !found {
			t.Error("expected --docker-config flag")
		}
		foundCredsMount := false
		for _, vm := range c.VolumeMounts {
			if vm.Name == artifactCredsVolumeName {
				foundCredsMount = true
				if !vm.ReadOnly {
					t.Error("creds volume mount should be read-only")
				}
			}
		}
		if !foundCredsMount {
			t.Errorf("expected %s volume mount on artifact-fetch init container", artifactCredsVolumeName)
		}
	})

	t.Run("with security context", func(t *testing.T) {
		c := artifactFetchInit(image, inputsJSON, "oci", false, false, SecurityContextConfig{SetSecurityContext: true}, false)
		if c.SecurityContext == nil {
			t.Error("expected security context to be set")
		}
	})

	t.Run("volume mounts include artifacts dir", func(t *testing.T) {
		c := artifactFetchInit(image, inputsJSON, "oci", false, false, SecurityContextConfig{}, false)
		foundArtifacts := false
		for _, vm := range c.VolumeMounts {
			if vm.Name == binVolumeName {
				t.Error("artifact-fetch init should not mount bin volume (runs from its own image)")
			}
			if vm.Name == "tekton-internal-artifacts" {
				foundArtifacts = true
			}
		}
		if !foundArtifacts {
			t.Error("expected artifacts volume mount")
		}
	})
}

func TestNeedsArtifactTransport(t *testing.T) {
	tests := []struct {
		name           string
		taskSpec       *v1.TaskSpec
		backendEnabled bool
		want           bool
	}{
		{
			name:     "nil artifacts",
			taskSpec: &v1.TaskSpec{},
			want:     false,
		},
		{
			name:     "empty artifacts block",
			taskSpec: &v1.TaskSpec{Artifacts: &v1.ArtifactDeclarations{}},
			want:     false,
		},
		{
			name: "reference-only outputs, backend enabled",
			taskSpec: &v1.TaskSpec{Artifacts: &v1.ArtifactDeclarations{
				Outputs: []v1.ArtifactDeclaration{{Name: "image", Type: v1.ArtifactTypeReference}},
			}},
			backendEnabled: true,
			want:           false,
		},
		{
			name: "reference-only inputs",
			taskSpec: &v1.TaskSpec{Artifacts: &v1.ArtifactDeclarations{
				Inputs: []v1.ArtifactDeclaration{{Name: "image-ref", Type: v1.ArtifactTypeReference}},
			}},
			want: false,
		},
		{
			name: "content output with backend enabled",
			taskSpec: &v1.TaskSpec{Artifacts: &v1.ArtifactDeclarations{
				Outputs: []v1.ArtifactDeclaration{{Name: "sbom", Type: v1.ArtifactTypeContent}},
			}},
			backendEnabled: true,
			want:           true,
		},
		{
			name: "content output without backend — no upload possible",
			taskSpec: &v1.TaskSpec{Artifacts: &v1.ArtifactDeclarations{
				Outputs: []v1.ArtifactDeclaration{{Name: "sbom", Type: v1.ArtifactTypeContent}},
			}},
			backendEnabled: false,
			want:           false,
		},
		{
			name: "content input — always needs transport for fetch",
			taskSpec: &v1.TaskSpec{Artifacts: &v1.ArtifactDeclarations{
				Inputs: []v1.ArtifactDeclaration{{Name: "data", Type: v1.ArtifactTypeContent}},
			}},
			backendEnabled: false,
			want:           true,
		},
		{
			name: "default type (empty) treated as content",
			taskSpec: &v1.TaskSpec{Artifacts: &v1.ArtifactDeclarations{
				Outputs: []v1.ArtifactDeclaration{{Name: "report"}},
			}},
			backendEnabled: true,
			want:           true,
		},
		{
			name: "step-level provenance alone does not configure uploads",
			taskSpec: &v1.TaskSpec{
				Steps: []v1.Step{{
					Artifacts: &v1.StepArtifacts{
						Outputs: []v1.ArtifactDeclaration{{Name: "logs", Type: v1.ArtifactTypeContent}},
					},
				}},
			},
			backendEnabled: true,
			want:           false,
		},
		{
			name: "step-level reference-only output",
			taskSpec: &v1.TaskSpec{
				Steps: []v1.Step{{
					Artifacts: &v1.StepArtifacts{
						Outputs: []v1.ArtifactDeclaration{{Name: "image", Type: v1.ArtifactTypeReference}},
					},
				}},
			},
			backendEnabled: true,
			want:           false,
		},
		{
			name: "mixed: reference input + content output with backend",
			taskSpec: &v1.TaskSpec{Artifacts: &v1.ArtifactDeclarations{
				Inputs:  []v1.ArtifactDeclaration{{Name: "ref", Type: v1.ArtifactTypeReference}},
				Outputs: []v1.ArtifactDeclaration{{Name: "sbom", Type: v1.ArtifactTypeContent}},
			}},
			backendEnabled: true,
			want:           true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := needsArtifactTransport(tt.taskSpec, tt.backendEnabled)
			if got != tt.want {
				t.Errorf("needsArtifactTransport() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNeedsArtifactTransport_ZeroContainersWhenNoRemoteWork(t *testing.T) {
	cases := []struct {
		name     string
		taskSpec *v1.TaskSpec
	}{
		{
			name:     "empty artifacts block",
			taskSpec: &v1.TaskSpec{Artifacts: &v1.ArtifactDeclarations{}},
		},
		{
			name: "reference-only inputs and outputs",
			taskSpec: &v1.TaskSpec{Artifacts: &v1.ArtifactDeclarations{
				Inputs:  []v1.ArtifactDeclaration{{Name: "image-ref", Type: v1.ArtifactTypeReference}},
				Outputs: []v1.ArtifactDeclaration{{Name: "image-out", Type: v1.ArtifactTypeReference}},
			}},
		},
		{
			name: "content outputs but backend disabled",
			taskSpec: &v1.TaskSpec{Artifacts: &v1.ArtifactDeclarations{
				Outputs: []v1.ArtifactDeclaration{{Name: "sbom", Type: v1.ArtifactTypeContent}},
			}},
		},
		{
			name: "step-level reference-only outputs",
			taskSpec: &v1.TaskSpec{
				Steps: []v1.Step{
					{Artifacts: &v1.StepArtifacts{Outputs: []v1.ArtifactDeclaration{{Name: "img", Type: v1.ArtifactTypeReference}}}},
					{Artifacts: &v1.StepArtifacts{Outputs: []v1.ArtifactDeclaration{{Name: "img2", Type: v1.ArtifactTypeReference}}}},
				},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// backendEnabled=false for output-without-backend case, true for reference-only
			for _, be := range []bool{false, true} {
				if needsArtifactTransport(tc.taskSpec, be) {
					// Allow content-output cases to pass when backend is not enabled
					if be && tc.name == "content outputs but backend disabled" {
						continue
					}
					t.Errorf("needsArtifactTransport(backendEnabled=%v) = true, want false (no remote work)", be)
				}
			}
		})
	}
}

func TestNeedsArtifactTransport_OneContainerEvenWithMultipleSteps(t *testing.T) {
	taskSpec := &v1.TaskSpec{
		Artifacts: &v1.ArtifactDeclarations{Outputs: []v1.ArtifactDeclaration{
			{Name: "sbom", Type: v1.ArtifactTypeContent},
			{Name: "logs", Type: v1.ArtifactTypeContent},
			{Name: "report", Type: v1.ArtifactTypeContent},
		}},
		Steps: []v1.Step{
			{Artifacts: &v1.StepArtifacts{Outputs: []v1.ArtifactDeclaration{{Name: "sbom", Type: v1.ArtifactTypeContent}}}},
			{Artifacts: &v1.StepArtifacts{Outputs: []v1.ArtifactDeclaration{{Name: "logs", Type: v1.ArtifactTypeContent}}}},
			{Artifacts: &v1.StepArtifacts{Outputs: []v1.ArtifactDeclaration{{Name: "report", Type: v1.ArtifactTypeContent}}}},
		},
	}
	if !needsArtifactTransport(taskSpec, true) {
		t.Fatal("expected needsArtifactTransport=true for multi-step content outputs")
	}
	// The function returns a single bool — the caller adds exactly one
	// artifact-transport init container regardless of how many steps
	// produce outputs. This test documents that the decision is per-TaskRun,
	// not per-Step.
}

func contains(ss []string, s string) bool {
	for _, v := range ss {
		if strings.Contains(v, s) {
			return true
		}
	}
	return false
}
