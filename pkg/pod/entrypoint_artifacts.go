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
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tektoncd/pipeline/pkg/apis/pipeline"
	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
)

// ArtifactProvenance carries TaskRun/PipelineRun identifiers for OCI manifest annotations.
type ArtifactProvenance struct {
	TaskRun     string
	PipelineRun string
	Namespace   string
}

// artifactEntrypointArgs generates entrypoint CLI args for artifact transport
// based on the TaskSpec's artifact declarations and the artifact storage config.
func artifactEntrypointArgs(taskSpec *v1.TaskSpec, backend string, ociRepository string, insecure bool, inlineThreshold int, provenance ArtifactProvenance) []string {
	if taskSpec == nil || taskSpec.Artifacts == nil {
		return nil
	}

	var args []string

	if len(taskSpec.Artifacts.Inputs) > 0 {
		type artifactInput struct {
			Name string `json:"name"`
			URI  string `json:"uri"`
			Path string `json:"path"`
		}
		var inputs []artifactInput
		for _, decl := range taskSpec.Artifacts.Inputs {
			inputs = append(inputs, artifactInput{
				Name: decl.Name,
				// URI will be resolved at runtime from pipeline bindings or params
				Path: filepath.Join(pipeline.ArtifactsDir, "inputs", decl.Name),
			})
		}
		data, err := json.Marshal(inputs)
		if err != nil {
			return nil
		}
		args = append(args, "-artifact_inputs", string(data))
	}

	if len(taskSpec.Artifacts.Outputs) > 0 {
		type artifactOutput struct {
			Name       string          `json:"name"`
			Type       v1.ArtifactType `json:"type"`
			Path       string          `json:"path"`
			Repository string          `json:"repository,omitempty"`
			MediaType  string          `json:"mediaType,omitempty"`
			Subject    bool            `json:"subject,omitempty"`
		}
		var outputs []artifactOutput
		for _, decl := range taskSpec.Artifacts.Outputs {
			artifactType := decl.Type
			if artifactType == "" {
				artifactType = v1.ArtifactTypeContent
			}
			out := artifactOutput{
				Name:    decl.Name,
				Type:    artifactType,
				Subject: decl.Subject,
			}
			if artifactType == v1.ArtifactTypeReference {
				// Reference artifacts: the step writes the URI+digest to a file;
				// Tekton does not transport or store any content.
				out.Path = filepath.Join(pipeline.ArtifactsDir, "outputs", decl.Name+".uri")
			} else {
				// Content artifacts: the step writes data under this directory.
				// When content storage is configured, the entrypoint uploads it;
				// otherwise (TEP-0192 "disabled storage" default) it is still
				// digested and recorded, just not uploaded -- leave Repository
				// unset rather than building a broken "/<name>" path.
				out.Path = filepath.Join(pipeline.ArtifactsDir, "outputs", decl.Name)
				if ociRepository != "" {
					out.Repository = fmt.Sprintf("%s/%s/%s", strings.TrimRight(ociRepository, "/"), provenance.Namespace, decl.Name)
				}
				out.MediaType = decl.MediaType
			}
			outputs = append(outputs, out)
		}
		data, err := json.Marshal(outputs)
		if err != nil {
			return nil
		}
		args = append(args, "-artifact_outputs", string(data))
	}

	if backend != "" {
		args = append(args, "-artifact_backend", backend)
	}

	if insecure {
		args = append(args, "-artifact_insecure")
	}

	if inlineThreshold > 0 {
		args = append(args, "-artifact_inline_threshold", strconv.Itoa(inlineThreshold))
	}

	if provenance.TaskRun != "" {
		args = append(args, "-artifact_taskrun", provenance.TaskRun)
	}
	if provenance.PipelineRun != "" {
		args = append(args, "-artifact_pipelinerun", provenance.PipelineRun)
	}
	if provenance.Namespace != "" {
		args = append(args, "-artifact_namespace", provenance.Namespace)
	}

	return args
}

// stepHasArtifactOutputs returns true if the step declares any artifact outputs.
func stepHasArtifactOutputs(step v1.Step) bool {
	return step.Artifacts != nil && len(step.Artifacts.Outputs) > 0
}

// stepNeedsArtifactCreds returns true if the step needs artifact registry
// credentials. A step needs credentials when:
//  1. It has step-level artifact output declarations, OR
//  2. Its script/command/args reference a task-level artifact output path
//     (after variable substitution, e.g. /tekton/artifacts/outputs/<name>), OR
//  3. The task has outputs but no step can be identified as the producer
//     (safe fallback — mount on all steps).
func stepNeedsArtifactCreds(step v1.Step, taskSpec *v1.TaskSpec) bool {
	if stepHasArtifactOutputs(step) {
		return true
	}
	if taskSpec == nil || taskSpec.Artifacts == nil || len(taskSpec.Artifacts.Outputs) == 0 {
		return false
	}
	if stepReferencesArtifactOutputs(step, taskSpec) {
		return true
	}
	// If any other step can be identified as a producer (via step-level
	// declarations or output path references), this step doesn't need creds.
	for _, s := range taskSpec.Steps {
		if s.Name == step.Name {
			continue
		}
		if stepHasArtifactOutputs(s) || stepReferencesArtifactOutputs(s, taskSpec) {
			return false
		}
	}
	// No step could be identified as a producer — fall back to mounting on all.
	return true
}

// stepReferencesArtifactOutputs checks whether the step's script, command, or
// args contain any resolved artifact output path from the task-level declarations.
func stepReferencesArtifactOutputs(step v1.Step, taskSpec *v1.TaskSpec) bool {
	if taskSpec == nil || taskSpec.Artifacts == nil {
		return false
	}
	for _, out := range taskSpec.Artifacts.Outputs {
		outputPath := filepath.Join(pipeline.ArtifactsDir, "outputs", out.Name)
		if strings.Contains(step.Script, outputPath) {
			return true
		}
		for _, arg := range step.Args {
			if strings.Contains(arg, outputPath) {
				return true
			}
		}
		for _, cmd := range step.Command {
			if strings.Contains(cmd, outputPath) {
				return true
			}
		}
	}
	return false
}

// needsArtifactTransport conservatively handles unresolved content inputs.
func needsArtifactTransport(taskSpec *v1.TaskSpec, backendEnabled bool) bool {
	if taskSpec == nil || taskSpec.Artifacts == nil {
		return false
	}
	if needsArtifactUpload(taskSpec, backendEnabled) {
		return true
	}
	for _, input := range taskSpec.Artifacts.Inputs {
		if input.Type == "" || input.Type == v1.ArtifactTypeContent {
			return true
		}
	}
	return false
}

// needsArtifactUpload reports whether task-level outputs can be uploaded.
func needsArtifactUpload(taskSpec *v1.TaskSpec, backendEnabled bool) bool {
	if !backendEnabled || taskSpec == nil || taskSpec.Artifacts == nil {
		return false
	}
	for _, output := range taskSpec.Artifacts.Outputs {
		if output.Type == "" || output.Type == v1.ArtifactTypeContent {
			return true
		}
	}
	return false
}

func classifyResolvedArtifactInputs(inputsJSON string) (remote, inline bool, err error) {
	var inputs []struct {
		Name      string            `json:"name"`
		URI       string            `json:"uri"`
		Path      string            `json:"path"`
		Inline    string            `json:"inline"`
		Digest    map[string]string `json:"digest"`
		Reference bool              `json:"reference"`
	}
	if err := json.Unmarshal([]byte(inputsJSON), &inputs); err != nil {
		return false, false, fmt.Errorf("parsing resolved artifact inputs: %w", err)
	}
	if inputs == nil {
		return false, false, errors.New("parsing resolved artifact inputs: expected an array")
	}
	for _, input := range inputs {
		if input.Reference {
			continue
		}
		if input.Inline != "" {
			inline = true
		} else {
			remote = true
		}
	}
	return remote, inline, nil
}

// stripArtifactInputArgs removes -artifact_inputs and its value from args.
// This is used when an init container handles input fetching so steps don't
// attempt redundant downloads with placeholder (empty-URI) input declarations.
func stripArtifactInputArgs(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		if args[i] == "-artifact_inputs" {
			i++ // skip the next arg (the JSON value)
			continue
		}
		out = append(out, args[i])
	}
	return out
}
