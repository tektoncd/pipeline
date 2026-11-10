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

func TestFitArtifactOutputs_NoBackendFallback(t *testing.T) {
	output := []result.RunResult{{
		Key: "artifact-large", Value: strings.Repeat("x", 4096), ResultType: result.StepArtifactsResultType,
	}}
	e := Entrypointer{}
	if err := e.fitArtifactOutputs(context.Background(), output, nil, 0, nil, ArtifactMetadata{}); err == nil {
		t.Fatal("expected an explicit error when no fallback can make the message fit")
	}
	e.CompressTerminationMessage = true
	if err := e.fitArtifactOutputs(context.Background(), output, nil, 0, nil, ArtifactMetadata{}); err != nil {
		t.Fatalf("compressed messages should remain subject to the compressed writer's size check: %v", err)
	}
}

func TestFitArtifactOutputs_FallbackRespectsContext(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "data"), []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, deadline := range []bool{false, true} {
		name := "cancelled"
		if deadline {
			name = "deadline"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			if deadline {
				cancel()
				ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			} else {
				cancel()
			}
			defer cancel()
			e := Entrypointer{ArtifactProvider: &stallingProvider{stallDuration: time.Minute}}
			output := []result.RunResult{{Key: "artifact-data", Value: "inline", ResultType: result.StepArtifactsResultType}}
			candidates := []inlineArtifactOutput{{
				output: ArtifactOutput{Name: "data", Path: dir, Repository: "example.com/data"},
				index:  0, size: 100,
			}}
			err := e.fitArtifactOutputs(ctx, output, candidates, 4096, nil, ArtifactMetadata{})
			if deadline {
				if !IsContextDeadlineError(err) {
					t.Fatalf("expected step deadline error, got %v", err)
				}
			} else if !IsContextCanceledError(err) {
				t.Fatalf("expected step cancellation error, got %v", err)
			}
		})
	}
}

func TestEntrypointer_ArtifactOutputsFitRegardlessOfOrder(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	provider := ocibackend.NewOCIProvider("",
		ocibackend.WithInsecure(true),
		ocibackend.WithRemoteOptions(remote.WithTransport(srv.Client().Transport)),
	)
	for _, reverse := range []bool{false, true} {
		name := "inline first"
		if reverse {
			name = "backend first"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			artifactsDir := filepath.Join(dir, "artifacts")
			resultDir := filepath.Join(dir, "results")
			for _, path := range []string{artifactsDir, resultDir} {
				if err := os.MkdirAll(path, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			outputs := []ArtifactOutput{
				{Name: "small", Path: filepath.Join(dir, "small"), Repository: strings.TrimPrefix(srv.URL, "http://") + "/artifacts/small"},
				{Name: "large", Path: filepath.Join(dir, "large"), Repository: strings.TrimPrefix(srv.URL, "http://") + "/artifacts/large"},
			}
			contents := [][]byte{make([]byte, 384), make([]byte, 2048)}
			rng := rand.New(rand.NewSource(42))
			backendEntries := []result.RunResult{{
				Key: "StartedAt", Value: "2026-12-17T06:31:21.000Z", ResultType: result.InternalTektonResultType,
			}}
			var inlineEntry result.RunResult
			for i, artifact := range outputs {
				if _, err := rng.Read(contents[i]); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(artifact.Path, 0o755); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(artifact.Path, "data")
				if err := os.WriteFile(path, contents[i], 0o644); err != nil {
					t.Fatal(err)
				}
				value, err := UploadArtifact(context.Background(), artifact, provider, 1024, nil, ArtifactMetadata{})
				if err != nil {
					t.Fatal(err)
				}
				if (value.Inline != "") != (i == 0) {
					t.Fatalf("artifact %s has unexpected inline eligibility", artifact.Name)
				}
				if i == 0 {
					data, err := json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
					inlineEntry = result.RunResult{Key: "artifact-small", Value: string(data), ResultType: result.StepArtifactsResultType}
					value, err = UploadArtifact(context.Background(), artifact, provider, 0, nil, ArtifactMetadata{})
					if err != nil {
						t.Fatal(err)
					}
				}
				data, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				backendEntries = append(backendEntries, result.RunResult{
					Key: "artifact-" + artifact.Name, Value: string(data), ResultType: result.StepArtifactsResultType,
				})
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			taskResult := result.RunResult{Key: "padding", ResultType: result.TaskRunResultType}
			backendEntries = append(backendEntries, taskResult)
			data, err := json.Marshal(backendEntries)
			if err != nil {
				t.Fatal(err)
			}
			taskResult.Value = strings.Repeat("x", termination.MaxContainerTerminationMessageLength-len(data)-64)
			backendEntries[3] = taskResult
			data, err = json.Marshal(backendEntries)
			if err != nil {
				t.Fatal(err)
			}
			if len(data) > termination.MaxContainerTerminationMessageLength {
				t.Fatal("fixture with two backend references must fit")
			}
			mixedEntries := append([]result.RunResult(nil), backendEntries...)
			mixedEntries[1] = inlineEntry
			data, err = json.Marshal(mixedEntries)
			if err != nil {
				t.Fatal(err)
			}
			if len(data) <= termination.MaxContainerTerminationMessageLength {
				t.Fatal("fixture with inline and backend outputs must overflow")
			}
			resultJSON, err := json.Marshal(taskResult)
			if err != nil {
				t.Fatal(err)
			}
			if wouldOverflowTerminationMessage(backendEntries[:1], inlineEntry, len(resultJSON)+1) {
				t.Fatal("first inline output with pending result must fit before the second output")
			}
			orderedOutputs := append([]ArtifactOutput(nil), outputs...)
			if reverse {
				orderedOutputs[0], orderedOutputs[1] = orderedOutputs[1], orderedOutputs[0]
			}
			e := Entrypointer{
				Command: []string{"produce"},
				Runner: &fakeCallbackRunner{fn: func() {
					for i, artifact := range outputs {
						if err := os.WriteFile(filepath.Join(artifact.Path, "data"), contents[i], 0o644); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.WriteFile(filepath.Join(resultDir, "padding"), []byte(taskResult.Value), 0o644); err != nil {
						t.Fatal(err)
					}
				}},
				Waiter:                  &fakeWaiter{waitCancelDuration: time.Minute},
				PostWriter:              &fakePostWriter{},
				PostFile:                filepath.Join(dir, "post"),
				TerminationPath:         filepath.Join(dir, "termination"),
				StepMetadataDir:         filepath.Join(dir, "step"),
				ArtifactsDirectory:      artifactsDir,
				ResultsDirectory:        resultDir,
				Results:                 []string{"padding"},
				ResultExtractionMethod:  ResultExtractionMethodTerminationMessage,
				ArtifactOutputs:         orderedOutputs,
				ArtifactProvider:        provider,
				ArtifactInlineThreshold: 1024,
			}
			if err := e.Go(); err != nil {
				t.Fatalf("Entrypointer.Go() = %v", err)
			}
			message, err := os.ReadFile(e.TerminationPath)
			if err != nil {
				t.Fatal(err)
			}
			if len(message) > termination.MaxContainerTerminationMessageLength {
				t.Fatalf("termination message is %d bytes", len(message))
			}
			var entries []result.RunResult
			if err := json.Unmarshal(message, &entries); err != nil {
				t.Fatal(err)
			}
			found := make(map[string]bool)
			for _, entry := range entries {
				if entry.Key == "padding" {
					if entry.Value != taskResult.Value {
						t.Error("task result was not preserved")
					}
					found[entry.Key] = true
				}
				if entry.ResultType != result.StepArtifactsResultType {
					continue
				}
				var value pipelinev1.ArtifactValue
				if err := json.Unmarshal([]byte(entry.Value), &value); err != nil {
					t.Fatal(err)
				}
				if value.Inline != "" || value.Uri == "" || len(value.Digest) == 0 {
					t.Fatalf("expected backend artifact with digest, got %+v", value)
				}
				found[entry.Key] = true
			}
			for _, key := range []string{"artifact-small", "artifact-large", "padding"} {
				if !found[key] {
					t.Errorf("missing termination entry %s", key)
				}
			}
			budget, err := os.ReadFile(filepath.Join(artifactsDir, ".inline-budget"))
			if err != nil {
				t.Fatal(err)
			}
			if string(budget) != "0" {
				t.Errorf("inline budget was not refunded: %s", budget)
			}
		})
	}
}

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
