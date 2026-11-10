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

package entrypoint

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	pipelinev1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1/types"
	"github.com/tektoncd/pipeline/pkg/artifactstorage"
	ocibackend "github.com/tektoncd/pipeline/pkg/artifactstorage/oci"
	"github.com/tektoncd/pipeline/pkg/result"
	"github.com/tektoncd/pipeline/pkg/termination"
)

func TestEntrypointer_ArtifactProvenanceOverflowFallsBackToBackend(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	registryHost := strings.TrimPrefix(srv.URL, "http://")
	provider := ocibackend.NewOCIProvider("",
		ocibackend.WithInsecure(true),
		ocibackend.WithRemoteOptions(remote.WithTransport(srv.Client().Transport)),
	)

	for _, tc := range []struct {
		name           string
		stepProvenance bool
		taskProvenance bool
	}{
		{name: "without provenance stays inline"},
		{name: "step provenance", stepProvenance: true},
		{name: "task provenance", taskProvenance: true},
		{name: "step and task provenance", stepProvenance: true, taskProvenance: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			outputDir := filepath.Join(dir, "output")
			if err := os.MkdirAll(outputDir, 0o755); err != nil {
				t.Fatal(err)
			}
			content := make([]byte, 384)
			if _, err := rand.New(rand.NewSource(42)).Read(content); err != nil {
				t.Fatal(err)
			}
			outputPath := filepath.Join(outputDir, "sbom.json")
			if err := os.WriteFile(outputPath, content, 0o644); err != nil {
				t.Fatal(err)
			}
			artifact := ArtifactOutput{
				Name:       "sbom",
				Path:       outputDir,
				Repository: registryHost + "/artifacts/sbom",
			}
			inlineValue, err := UploadArtifact(context.Background(), artifact, provider, 1024, nil, ArtifactMetadata{})
			if err != nil {
				t.Fatal(err)
			}
			if inlineValue.Inline == "" {
				t.Fatal("fixture must fit the inline threshold")
			}
			if err := os.Remove(outputPath); err != nil {
				t.Fatal(err)
			}
			inlineJSON, err := json.Marshal(inlineValue)
			if err != nil {
				t.Fatal(err)
			}
			inlineEntry := result.RunResult{
				Key: "artifact-sbom", Value: string(inlineJSON), ResultType: result.StepArtifactsResultType,
			}
			if wouldOverflowTerminationMessage(nil, inlineEntry, 0) {
				t.Fatal("inline artifact alone must fit the termination message")
			}

			stepDir := filepath.Join(dir, "step")
			artifactsDir := filepath.Join(dir, "artifacts")
			if err := os.MkdirAll(artifactsDir, 0o755); err != nil {
				t.Fatal(err)
			}
			var provenance []result.RunResult
			if tc.stepProvenance {
				provenance = append(provenance, result.RunResult{
					Key:        filepath.Join(stepDir, "artifacts", "provenance.json"),
					ResultType: result.StepArtifactsResultType,
				})
			}
			if tc.taskProvenance {
				provenance = append(provenance, result.RunResult{
					Key:        filepath.Join(artifactsDir, "provenance.json"),
					ResultType: result.TaskRunArtifactsResultType,
				})
			}
			provenanceSize := 0
			for i := range provenance {
				provenance[i].Value = `{"outputs":[{"name":"legacy","values":[{"uri":"https://example.com/"}]}]}`
				data, err := json.Marshal(provenance[i])
				if err != nil {
					t.Fatal(err)
				}
				provenanceSize += len(data) + 1
			}
			if len(provenance) > 0 {
				// Leave room for a backend reference, but not the inline payload.
				padding := 3400 - provenanceSize
				if padding < 0 {
					t.Fatal("provenance fixture paths exceed the size budget")
				}
				provenance[0].Value = strings.Replace(provenance[0].Value, "https://example.com/",
					"https://example.com/"+strings.Repeat("x", padding), 1)
				if !wouldOverflowTerminationMessage(nil, inlineEntry, 3400) {
					t.Fatal("provenance must push the inline artifact over the message limit")
				}
			}

			e := Entrypointer{
				Command:  []string{"produce"},
				PostFile: filepath.Join(dir, "post"),
				Waiter:   &fakeWaiter{waitCancelDuration: time.Minute},
				Runner: &fakeCallbackRunner{fn: func() {
					if err := os.WriteFile(outputPath, content, 0o644); err != nil {
						t.Fatal(err)
					}
					for _, entry := range provenance {
						if err := os.WriteFile(entry.Key, []byte(entry.Value), 0o644); err != nil {
							t.Fatal(err)
						}
					}
				}},
				PostWriter:              &fakePostWriter{},
				TerminationPath:         filepath.Join(dir, "termination"),
				StepMetadataDir:         stepDir,
				ArtifactsDirectory:      artifactsDir,
				ResultExtractionMethod:  ResultExtractionMethodTerminationMessage,
				ArtifactOutputs:         []ArtifactOutput{artifact},
				ArtifactProvider:        provider,
				ArtifactInlineThreshold: 1024,
			}
			if err := e.Go(); err != nil {
				t.Fatalf("Entrypointer.Go() error = %v", err)
			}
			message, err := os.ReadFile(e.TerminationPath)
			if err != nil {
				t.Fatal(err)
			}
			if len(message) > termination.MaxContainerTerminationMessageLength {
				t.Fatalf("termination message is %d bytes, exceeds limit", len(message))
			}
			var entries []result.RunResult
			if err := json.Unmarshal(message, &entries); err != nil {
				t.Fatal(err)
			}
			foundArtifact := false
			for _, entry := range entries {
				if entry.Key != "artifact-sbom" {
					continue
				}
				foundArtifact = true
				var value pipelinev1.ArtifactValue
				if err := json.Unmarshal([]byte(entry.Value), &value); err != nil {
					t.Fatal(err)
				}
				if len(provenance) == 0 {
					if value.Inline == "" || value.Uri != "" {
						t.Fatalf("expected inline artifact without provenance, got %+v", value)
					}
				} else if value.Inline != "" || !strings.Contains(value.Uri, "/artifacts/sbom@sha256:") {
					t.Fatalf("expected backend fallback with provenance, got %+v", value)
				}
			}
			if !foundArtifact {
				t.Fatal("termination message is missing the uploaded artifact")
			}
			for _, want := range provenance {
				found := false
				for _, got := range entries {
					if got == want {
						found = true
						break
					}
				}
				if !found {
					t.Errorf("termination message is missing provenance %s", want.Key)
				}
			}
		})
	}
}

func TestEntrypointer_ArtifactOutputUpload(t *testing.T) {
	reg := registry.New()
	srv := httptest.NewServer(reg)
	defer srv.Close()
	registryHost := strings.TrimPrefix(srv.URL, "http://")

	provider := ocibackend.NewOCIProvider("",
		ocibackend.WithInsecure(true),
		ocibackend.WithRemoteOptions(remote.WithTransport(srv.Client().Transport)),
	)

	tmpDir := t.TempDir()
	stepMetadataDir := filepath.Join(tmpDir, "step-metadata")
	if err := os.MkdirAll(filepath.Join(stepMetadataDir, "artifacts"), 0o755); err != nil {
		t.Fatal(err)
	}

	outputDir := filepath.Join(tmpDir, "output-artifacts")
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		t.Fatal(err)
	}

	e := Entrypointer{
		Command:  []string{"echo", "hello"},
		PostFile: filepath.Join(tmpDir, "postfile"),
		Waiter:   &fakeWaiter{waitCancelDuration: time.Minute},
		Runner: &writeFileRunner{
			path:    filepath.Join(outputDir, "sbom.json"),
			content: []byte(`{"components":[]}`),
		},
		PostWriter:      &fakePostWriter{},
		TerminationPath: filepath.Join(tmpDir, "termination"),
		StepMetadataDir: stepMetadataDir,
		ArtifactOutputs: []ArtifactOutput{
			{
				Name:       "sbom",
				Path:       outputDir,
				Repository: registryHost + "/artifacts/sbom",
				MediaType:  "application/vnd.cyclonedx+json",
			},
		},
		ArtifactProvider: provider,
	}

	if err := e.Go(); err != nil {
		t.Fatalf("Entrypointer.Go() error = %v", err)
	}

	termContent, err := os.ReadFile(filepath.Join(tmpDir, "termination"))
	if err != nil {
		t.Fatalf("failed to read termination file: %v", err)
	}
	termStr := string(termContent)
	if !strings.Contains(termStr, "artifact-sbom") {
		t.Errorf("termination message should contain artifact-sbom, got: %s", termStr)
	}
	if !strings.Contains(termStr, "artifacts/sbom@sha256:") {
		t.Errorf("termination message should contain artifact URI, got: %s", termStr)
	}
}

// writeFileRunner writes path during Run to simulate a step producing an artifact.
type writeFileRunner struct {
	path    string
	content []byte
}

func (r *writeFileRunner) Run(ctx context.Context, args ...string) error {
	return os.WriteFile(r.path, r.content, 0o644)
}

func TestEntrypointer_UploadRespectsStepTimeout(t *testing.T) {
	tmpDir := t.TempDir()
	stepMetadataDir := filepath.Join(tmpDir, "step-metadata")
	if err := os.MkdirAll(filepath.Join(stepMetadataDir, "artifacts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stepMetadataDir, "results"), 0o755); err != nil {
		t.Fatal(err)
	}

	outputDir := filepath.Join(tmpDir, "output-artifacts")
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		t.Fatal(err)
	}

	postFile := filepath.Join(tmpDir, "postfile")
	fpw := &fakePostWriter{}
	provider := &stallingProvider{stallDuration: 10 * time.Second}
	timeout := 200 * time.Millisecond

	e := Entrypointer{
		Command:  []string{"echo", "hello"},
		PostFile: postFile,
		Waiter:   &fakeWaiter{waitCancelDuration: time.Minute},
		Runner: &writeFileRunner{
			path:    filepath.Join(outputDir, "data.txt"),
			content: []byte("artifact content"),
		},
		PostWriter:      fpw,
		TerminationPath: filepath.Join(tmpDir, "termination"),
		StepMetadataDir: stepMetadataDir,
		Timeout:         &timeout,
		ArtifactOutputs: []ArtifactOutput{
			{
				Name:       "data",
				Path:       outputDir,
				Repository: "registry.example.com/artifacts/data",
				Type:       "content",
			},
		},
		ArtifactProvider: provider,
	}

	err := e.Go()
	if err == nil {
		t.Fatal("expected step to fail when upload exceeds step timeout, but it succeeded")
	}
	if !IsContextDeadlineError(err) {
		t.Errorf("expected ErrContextDeadlineExceeded, got: %v", err)
	}
	if fpw.wrote == nil || *fpw.wrote != postFile+".err" {
		t.Errorf("expected PostFile %s.err to be written on timeout, got: %v", postFile, fpw.wrote)
	}

	// Verify the termination message contains "TimeoutExceeded" reason.
	termContent, termErr := os.ReadFile(filepath.Join(tmpDir, "termination"))
	if termErr != nil {
		t.Fatalf("failed to read termination file: %v", termErr)
	}
	if !strings.Contains(string(termContent), "TimeoutExceeded") {
		t.Errorf("termination message should contain TimeoutExceeded reason, got: %s", termContent)
	}
}

func TestEntrypointer_UploadRespectsStepCancellation(t *testing.T) {
	tmpDir := t.TempDir()
	stepMetadataDir := filepath.Join(tmpDir, "step-metadata")
	if err := os.MkdirAll(filepath.Join(stepMetadataDir, "artifacts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stepMetadataDir, "results"), 0o755); err != nil {
		t.Fatal(err)
	}

	outputDir := filepath.Join(tmpDir, "output-artifacts")
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		t.Fatal(err)
	}

	postFile := filepath.Join(tmpDir, "postfile")
	fpw := &fakePostWriter{}
	provider := &stallingProvider{stallDuration: 10 * time.Second}

	e := Entrypointer{
		Command:  []string{"echo", "hello"},
		PostFile: postFile,
		Waiter:   &fakeWaiter{waitCancelDuration: 200 * time.Millisecond},
		Runner: &writeFileRunner{
			path:    filepath.Join(outputDir, "data.txt"),
			content: []byte("artifact content"),
		},
		PostWriter:      fpw,
		TerminationPath: filepath.Join(tmpDir, "termination"),
		StepMetadataDir: stepMetadataDir,
		ArtifactOutputs: []ArtifactOutput{
			{
				Name:       "data",
				Path:       outputDir,
				Repository: "registry.example.com/artifacts/data",
				Type:       "content",
			},
		},
		ArtifactProvider: provider,
	}

	err := e.Go()
	if err == nil {
		t.Fatal("expected step to fail when upload is cancelled, but it succeeded")
	}
	if !IsContextCanceledError(err) {
		t.Errorf("expected ErrContextCanceled, got: %v", err)
	}
	if fpw.wrote == nil || *fpw.wrote != postFile+".err" {
		t.Errorf("expected PostFile %s.err to be written on cancellation, got: %v", postFile, fpw.wrote)
	}

	termContent, termErr := os.ReadFile(filepath.Join(tmpDir, "termination"))
	if termErr != nil {
		t.Fatalf("failed to read termination file: %v", termErr)
	}
	if !strings.Contains(string(termContent), "Cancelled") {
		t.Errorf("termination message should contain Cancelled reason, got: %s", termContent)
	}
}

// stallingProvider is a fake artifact storage provider whose Store blocks
// until the context is cancelled, simulating a stalled registry push.
type stallingProvider struct {
	stallDuration time.Duration
}

var errStallingProviderFetchUnsupported = errors.New("stalling provider does not support Fetch")

func (p *stallingProvider) Name() string { return "stalling" }
func (p *stallingProvider) Store(ctx context.Context, opts artifactstorage.StoreOptions, content io.Reader) (*pipelinev1.ArtifactStorageRef, error) {
	select {
	case <-time.After(p.stallDuration):
		return &pipelinev1.ArtifactStorageRef{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
func (p *stallingProvider) Fetch(ctx context.Context, ref *pipelinev1.ArtifactStorageRef) (io.ReadCloser, error) {
	return nil, errStallingProviderFetchUnsupported
}
func (p *stallingProvider) Delete(ctx context.Context, ref *pipelinev1.ArtifactStorageRef) error {
	return nil
}
func (p *stallingProvider) Exists(ctx context.Context, ref *pipelinev1.ArtifactStorageRef) (bool, error) {
	return false, nil
}
