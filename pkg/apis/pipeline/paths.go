/*
Copyright 2019 The Tekton Authors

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

package pipeline

const (
	// WorkspaceDir is the root directory used for PipelineResources and (by default) Workspaces
	WorkspaceDir = "/workspace"
	// DefaultResultPath is the path for a task result to create the result file
	DefaultResultPath = "/tekton/results"
	// HomeDir is the HOME directory of PipelineResources
	HomeDir = "/tekton/home"
	// CredsDir is the directory where credentials are placed to meet the legacy credentials
	// helpers image (aka "creds-init") contract
	CredsDir = "/tekton/creds" // #nosec
	// StepsDir is the directory used for a step to store any metadata related to the step
	StepsDir = "/tekton/steps"

	ScriptDir = "/tekton/scripts"

	ArtifactsDir = "/tekton/artifacts"

	// ArtifactsFetchedFile is the marker file written by the artifact-fetch
	// init container after all content input artifacts have been downloaded.
	// Steps check for this file to skip redundant downloads.
	ArtifactsFetchedFile = ArtifactsDir + "/.fetched"
	// SecretMaskDir is the directory where secret values are mounted
	// for redaction from step logs when secret masking is enabled.
	SecretMaskDir = "/tekton/secret-mask" //nolint:gosec // G101: not a credential, just a directory path
)
