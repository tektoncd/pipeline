/*
Copyright 2023 The Tekton Authors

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

package subcommands

import (
	"context"
	"fmt"
	"os"

	"github.com/tektoncd/pipeline/pkg/entrypoint"
	"github.com/tektoncd/pipeline/pkg/entrypoint/pipeline"
)

// InitCommand is the name of main initialization command
const InitCommand = "init"

// init copies the entrypoint to the right place and sets up /tekton/steps directory for the pod.
// This expects  the list of steps (in order matching the Task spec).
func entrypointInit(src, dst string, steps []string) error {
	if err := cp(src, dst); err != nil {
		return err
	}
	if err := stepInit(steps); err != nil {
		return err
	}
	inputsJSON := os.Getenv(pipeline.InlineArtifactInputsEnv)
	if inputsJSON == "" {
		return nil
	}
	inputs, err := entrypoint.ParseArtifactInputs(inputsJSON)
	if err != nil {
		return fmt.Errorf("parsing inline artifact inputs: %w", err)
	}
	for _, input := range inputs {
		if input.Reference {
			continue
		}
		if input.Inline == "" {
			return fmt.Errorf("artifact %q is not inline", input.Name)
		}
		if err := os.MkdirAll(input.Path, 0o755); err != nil {
			return fmt.Errorf("creating directory for artifact %q: %w", input.Name, err)
		}
		if err := entrypoint.DownloadArtifact(context.Background(), input, nil); err != nil {
			return fmt.Errorf("extracting artifact %q: %w", input.Name, err)
		}
	}
	return nil
}
