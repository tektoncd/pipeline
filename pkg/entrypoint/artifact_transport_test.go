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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
	pipelinev1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1/types"
	"github.com/tektoncd/pipeline/pkg/artifactstorage"
	ocibackend "github.com/tektoncd/pipeline/pkg/artifactstorage/oci"
)

type failingArtifactReader struct {
	readErr  error
	closeErr error
}

func (r *failingArtifactReader) Read([]byte) (int, error) {
	if r.readErr != nil {
		return 0, r.readErr
	}
	return 0, io.EOF
}

func (r *failingArtifactReader) Close() error { return r.closeErr }

type readerArtifactProvider struct {
	artifactstorage.Provider
	reader io.ReadCloser
}

func (p *readerArtifactProvider) Fetch(context.Context, *pipelinev1.ArtifactStorageRef) (io.ReadCloser, error) {
	return p.reader, nil
}

func TestDownloadArtifactReadAndCloseErrors(t *testing.T) {
	readErr := errors.New("read failed")
	closeErr := errors.New("helper stderr")
	for _, tc := range []struct {
		name              string
		readErr, closeErr error
	}{
		{name: "read failure", readErr: readErr},
		{name: "close failure", closeErr: closeErr},
		{name: "both failures", readErr: readErr, closeErr: closeErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &readerArtifactProvider{reader: &failingArtifactReader{readErr: tc.readErr, closeErr: tc.closeErr}}
			err := DownloadArtifact(context.Background(), ArtifactInput{Name: "data", URI: "registry.example/data", Path: t.TempDir()}, provider)
			if err == nil || tc.readErr != nil && !errors.Is(err, tc.readErr) || tc.closeErr != nil && !errors.Is(err, tc.closeErr) {
				t.Fatalf("DownloadArtifact error = %v, want read %v and close %v", err, tc.readErr, tc.closeErr)
			}
		})
	}
}

func testOCIProvider(srv *httptest.Server) *ocibackend.OCIProvider {
	return ocibackend.NewOCIProvider("",
		ocibackend.WithInsecure(true),
	)
}

func TestUploadAndDownloadArtifact(t *testing.T) {
	reg := registry.New()
	srv := httptest.NewServer(reg)
	defer srv.Close()

	registryHost := strings.TrimPrefix(srv.URL, "http://")
	provider := testOCIProvider(srv)

	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "result.json"), []byte(`{"passed": true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "sub", "nested.txt"), []byte("nested content"), 0o644); err != nil {
		t.Fatal(err)
	}

	output := ArtifactOutput{
		Name:       "test-results",
		Path:       srcDir,
		Repository: registryHost + "/artifacts/test-results",
		MediaType:  "application/vnd.tekton.artifact.test.v1+tar.gz",
	}

	ctx := context.Background()
	av, err := UploadArtifact(ctx, output, provider, 0, nil, ArtifactMetadata{})
	if err != nil {
		t.Fatalf("UploadArtifact() error = %v", err)
	}

	if av.Uri == "" {
		t.Error("expected non-empty URI")
	}
	if len(av.Digest) == 0 {
		t.Error("expected at least one digest entry")
	}
	if _, ok := av.Digest["sha256"]; !ok {
		t.Error("expected sha256 digest")
	}
	if av.Ref == nil {
		t.Error("expected Ref to be populated for OCI upload")
	}
	if av.Size == 0 {
		t.Error("expected non-zero Size")
	}

	dstDir := t.TempDir()
	digest := make(map[string]string, len(av.Digest))
	for k, v := range av.Digest {
		digest[string(k)] = v
	}
	input := ArtifactInput{
		Name:   "test-results",
		URI:    av.Uri,
		Path:   dstDir,
		Digest: digest,
	}

	if err := DownloadArtifact(ctx, input, provider); err != nil {
		t.Fatalf("DownloadArtifact() error = %v", err)
	}

	content, err := os.ReadFile(filepath.Join(dstDir, "result.json"))
	if err != nil {
		t.Fatalf("failed to read downloaded file: %v", err)
	}
	if string(content) != `{"passed": true}` {
		t.Errorf("content mismatch: got %q", string(content))
	}

	nested, err := os.ReadFile(filepath.Join(dstDir, "sub", "nested.txt"))
	if err != nil {
		t.Fatalf("failed to read nested file: %v", err)
	}
	if string(nested) != "nested content" {
		t.Errorf("nested content mismatch: got %q", string(nested))
	}
}

func TestUploadArtifact_EmptyDir(t *testing.T) {
	reg := registry.New()
	srv := httptest.NewServer(reg)
	defer srv.Close()

	registryHost := strings.TrimPrefix(srv.URL, "http://")
	provider := testOCIProvider(srv)

	srcDir := t.TempDir()
	output := ArtifactOutput{
		Name:       "empty",
		Path:       srcDir,
		Repository: registryHost + "/artifacts/empty",
		MediaType:  "application/vnd.tekton.artifact.v1+tar.gz",
	}

	ctx := context.Background()
	av, err := UploadArtifact(ctx, output, provider, 0, nil, ArtifactMetadata{})
	if err != nil {
		t.Fatalf("UploadArtifact() error = %v", err)
	}
	if av.Uri == "" {
		t.Error("expected non-empty URI even for empty dir")
	}
}

func TestDownloadArtifact_InvalidURI(t *testing.T) {
	reg := registry.New()
	srv := httptest.NewServer(reg)
	defer srv.Close()
	provider := testOCIProvider(srv)

	ctx := context.Background()
	input := ArtifactInput{
		Name: "bad",
		URI:  "not-a-valid-reference",
		Path: t.TempDir(),
	}
	err := DownloadArtifact(ctx, input, provider)
	if err == nil {
		t.Error("expected error for invalid URI")
	}
}

func TestDownloadArtifact_NilProvider(t *testing.T) {
	ctx := context.Background()
	input := ArtifactInput{
		Name: "test",
		URI:  "registry.example.com/artifacts/test@sha256:" + strings.Repeat("a", 64),
		Path: t.TempDir(),
	}
	err := DownloadArtifact(ctx, input, nil)
	if err == nil {
		t.Error("expected error when provider is nil")
	}
	if !strings.Contains(err.Error(), "no storage provider") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestUploadArtifact_ReferenceType(t *testing.T) {
	srcDir := t.TempDir()
	uriFile := filepath.Join(srcDir, "image.uri")
	if err := os.WriteFile(uriFile, []byte("registry.example.com/myapp@sha256:"+strings.Repeat("a", 64)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	output := ArtifactOutput{
		Name: "image",
		Type: "reference",
		Path: uriFile,
	}

	av, err := UploadArtifact(context.Background(), output, nil, 0, nil, ArtifactMetadata{})
	if err != nil {
		t.Fatalf("UploadArtifact() error = %v", err)
	}
	wantURI := "registry.example.com/myapp@sha256:" + strings.Repeat("a", 64)
	if av.Uri != wantURI {
		t.Errorf("Uri = %q, want %q", av.Uri, wantURI)
	}
	if av.Digest["sha256"] != strings.Repeat("a", 64) {
		t.Errorf("Digest[sha256] = %q, want %q", av.Digest["sha256"], strings.Repeat("a", 64))
	}
}

func TestUploadArtifact_ReferenceType_NoDigest(t *testing.T) {
	srcDir := t.TempDir()
	uriFile := filepath.Join(srcDir, "image.uri")
	if err := os.WriteFile(uriFile, []byte("registry.example.com/myapp:latest"), 0o644); err != nil {
		t.Fatal(err)
	}

	output := ArtifactOutput{
		Name: "image",
		Type: "reference",
		Path: uriFile,
	}

	if _, err := UploadArtifact(context.Background(), output, nil, 0, nil, ArtifactMetadata{}); err == nil {
		t.Fatal("expected error for reference artifact missing a digest")
	}
}

func TestUploadArtifact_ReferenceType_InvalidDigest(t *testing.T) {
	for _, tc := range []struct {
		name string
		uri  string
	}{
		{"too short", "registry.example.com/app@sha256:abcd"},
		{"non-hex chars", "registry.example.com/app@sha256:" + strings.Repeat("g", 64)},
		{"empty after prefix", "registry.example.com/app@sha256:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srcDir := t.TempDir()
			uriFile := filepath.Join(srcDir, "image.uri")
			if err := os.WriteFile(uriFile, []byte(tc.uri), 0o644); err != nil {
				t.Fatal(err)
			}
			output := ArtifactOutput{
				Name: "image",
				Type: "reference",
				Path: uriFile,
			}
			if _, err := UploadArtifact(context.Background(), output, nil, 0, nil, ArtifactMetadata{}); err == nil {
				t.Fatalf("expected error for invalid digest in uri %q", tc.uri)
			}
		})
	}
}

func TestUploadArtifact_ContentType_NoProvider_DigestOnly(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "data.json"), []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	output := ArtifactOutput{
		Name: "results",
		Type: "content",
		Path: srcDir,
	}

	av, err := UploadArtifact(context.Background(), output, nil, 0, nil, ArtifactMetadata{})
	if err != nil {
		t.Fatalf("UploadArtifact() error = %v", err)
	}
	if av.Uri != "" {
		t.Errorf("expected no Uri when storage is disabled, got %q", av.Uri)
	}
	if av.Digest["sha256"] == "" {
		t.Error("expected a sha256 digest even when storage is disabled")
	}
}

func TestUploadArtifact_ProviderExists_EmptyRepository_DigestOnly(t *testing.T) {
	reg := registry.New()
	srv := httptest.NewServer(reg)
	defer srv.Close()
	provider := testOCIProvider(srv)

	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "data.json"), []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	output := ArtifactOutput{
		Name:       "results",
		Type:       "content",
		Path:       srcDir,
		Repository: "", // storage disabled — no repository configured
	}

	av, err := UploadArtifact(context.Background(), output, provider, 0, nil, ArtifactMetadata{})
	if err != nil {
		t.Fatalf("UploadArtifact() error = %v, expected digest-only success per TEP-0192", err)
	}
	if av.Uri != "" {
		t.Errorf("expected no Uri when repository is empty, got %q", av.Uri)
	}
	if av.Ref != nil {
		t.Error("expected no Ref when repository is empty")
	}
	if av.Digest["sha256"] == "" {
		t.Error("expected a sha256 digest even when repository is empty")
	}
	if av.Size == 0 {
		t.Error("expected non-zero Size")
	}
}

func TestUploadArtifact_InlineSmallContent(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "small.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	output := ArtifactOutput{
		Name: "small",
		Type: "content",
		Path: srcDir,
	}

	av, err := UploadArtifact(context.Background(), output, nil, 4096, nil, ArtifactMetadata{})
	if err != nil {
		t.Fatalf("UploadArtifact() error = %v", err)
	}
	if av.Inline == "" {
		t.Fatal("expected Inline to be populated for small content")
	}
	if av.Uri != "" {
		t.Errorf("expected no Uri for inlined content, got %q", av.Uri)
	}
	if av.Ref != nil {
		t.Error("expected no Ref for inlined content")
	}
	if av.Digest["sha256"] == "" {
		t.Error("expected sha256 digest for inlined content")
	}
	if av.Size == 0 {
		t.Error("expected non-zero Size for inlined content")
	}
}

func TestUploadArtifact_InlineExceedsThreshold_NoProvider_Error(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "big.bin"), make([]byte, 2000), 0o644); err != nil {
		t.Fatal(err)
	}

	output := ArtifactOutput{
		Name: "big",
		Type: "content",
		Path: srcDir,
	}

	_, err := UploadArtifact(context.Background(), output, nil, 100, nil, ArtifactMetadata{})
	if err == nil {
		t.Fatal("expected error when content exceeds inline threshold and no provider is configured")
	}
	if !strings.Contains(err.Error(), "exceeds inline threshold") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestUploadArtifact_InlineEncodedSizeExceedsThreshold_FallsBackToProvider(t *testing.T) {
	reg := registry.New()
	srv := httptest.NewServer(reg)
	defer srv.Close()
	registryHost := strings.TrimPrefix(srv.URL, "http://")
	provider := testOCIProvider(srv)

	// Write content whose raw tar.gz is under the threshold but whose
	// base64-encoded form exceeds it.  base64 inflates by ~4/3, so a
	// threshold of 200 rejects a ~160-byte archive once encoded (~216 bytes).
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "data.bin"), make([]byte, 100), 0o644); err != nil {
		t.Fatal(err)
	}

	buf, err := createTarGzBuffer(srcDir)
	if err != nil {
		t.Fatal(err)
	}
	rawSize := buf.Len()
	encodedSize := base64.StdEncoding.EncodedLen(rawSize)
	// Pick a threshold between raw and encoded size so raw fits but encoded doesn't.
	threshold := (rawSize + encodedSize) / 2
	if rawSize >= threshold || encodedSize <= threshold {
		t.Fatalf("test setup broken: raw=%d encoded=%d threshold=%d", rawSize, encodedSize, threshold)
	}

	output := ArtifactOutput{
		Name:       "encoded-overflow",
		Type:       "content",
		Path:       srcDir,
		Repository: registryHost + "/artifacts/encoded-overflow",
	}

	av, err := UploadArtifact(context.Background(), output, provider, threshold, nil, ArtifactMetadata{})
	if err != nil {
		t.Fatalf("UploadArtifact() error = %v, expected fallback to backend upload", err)
	}
	if av.Inline != "" {
		t.Error("expected no Inline — encoded size exceeds threshold")
	}
	if av.Uri == "" {
		t.Error("expected Uri from backend upload fallback")
	}
}

func TestUploadArtifact_InlineExceedsThreshold_WithProvider_Uploads(t *testing.T) {
	reg := registry.New()
	srv := httptest.NewServer(reg)
	defer srv.Close()
	registryHost := strings.TrimPrefix(srv.URL, "http://")
	provider := testOCIProvider(srv)

	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "big.bin"), make([]byte, 2000), 0o644); err != nil {
		t.Fatal(err)
	}

	output := ArtifactOutput{
		Name:       "big",
		Type:       "content",
		Path:       srcDir,
		Repository: registryHost + "/artifacts/big",
	}

	av, err := UploadArtifact(context.Background(), output, provider, 100, nil, ArtifactMetadata{})
	if err != nil {
		t.Fatalf("UploadArtifact() error = %v", err)
	}
	if av.Inline != "" {
		t.Error("expected no Inline for content above threshold")
	}
	if av.Uri == "" {
		t.Error("expected Uri when falling back to backend upload")
	}
	if av.Ref == nil {
		t.Error("expected Ref for backend upload")
	}
	if av.Ref != nil && av.Ref.Backend != "oci" {
		t.Errorf("expected backend=oci, got %q", av.Ref.Backend)
	}
}

func TestUploadArtifact_InlineBudgetExhausted_FallsBackToProvider(t *testing.T) {
	reg := registry.New()
	srv := httptest.NewServer(reg)
	defer srv.Close()
	registryHost := strings.TrimPrefix(srv.URL, "http://")
	provider := testOCIProvider(srv)

	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "small.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	output := ArtifactOutput{
		Name:       "small",
		Type:       "content",
		Path:       srcDir,
		Repository: registryHost + "/artifacts/small",
	}

	budgetFile := filepath.Join(t.TempDir(), "budget")
	budget, budgetErr := NewInlineBudgetTracker(budgetFile, 10)
	if budgetErr != nil {
		t.Fatal(budgetErr)
	}
	if _, consumeErr := budget.TryConsume(10); consumeErr != nil {
		t.Fatal(consumeErr)
	}

	av, err := UploadArtifact(context.Background(), output, provider, 4096, budget, ArtifactMetadata{})
	if err != nil {
		t.Fatalf("UploadArtifact() error = %v", err)
	}
	if av.Inline != "" {
		t.Error("expected no Inline when pod budget is exhausted")
	}
	if av.Uri == "" {
		t.Error("expected Uri when falling back to backend upload")
	}
}

func TestUploadArtifact_InlineBudgetExhausted_NoProvider_Error(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "small.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	output := ArtifactOutput{
		Name: "small",
		Type: "content",
		Path: srcDir,
	}

	budgetFile := filepath.Join(t.TempDir(), "budget")
	budget, budgetErr := NewInlineBudgetTracker(budgetFile, 10)
	if budgetErr != nil {
		t.Fatal(budgetErr)
	}
	if _, consumeErr := budget.TryConsume(10); consumeErr != nil {
		t.Fatal(consumeErr)
	}

	_, err := UploadArtifact(context.Background(), output, nil, 4096, budget, ArtifactMetadata{})
	if err == nil {
		t.Fatal("expected error when budget is exhausted and no provider is configured")
	}
	var exceededErr *InlineBudgetExceededError
	if !errors.As(err, &exceededErr) {
		t.Errorf("expected InlineBudgetExceededError, got %T: %v", err, err)
	}
}

func TestUploadArtifact_InlineBudgetAllowsInline(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "small.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	output := ArtifactOutput{
		Name: "small",
		Type: "content",
		Path: srcDir,
	}

	budgetFile := filepath.Join(t.TempDir(), "budget")
	budget, budgetErr := NewInlineBudgetTracker(budgetFile, 2048)
	if budgetErr != nil {
		t.Fatal(budgetErr)
	}

	av, err := UploadArtifact(context.Background(), output, nil, 4096, budget, ArtifactMetadata{})
	if err != nil {
		t.Fatalf("UploadArtifact() error = %v", err)
	}
	if av.Inline == "" {
		t.Fatal("expected Inline to be populated when budget allows")
	}
	if budget.Consumed() == 0 {
		t.Error("expected budget to be consumed after inlining")
	}
}

func TestDownloadArtifact_OCI_RoundTrip(t *testing.T) {
	reg := registry.New()
	srv := httptest.NewServer(reg)
	defer srv.Close()
	registryHost := strings.TrimPrefix(srv.URL, "http://")
	provider := testOCIProvider(srv)

	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "data.json"), []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	output := ArtifactOutput{
		Name:       "verified",
		Type:       "content",
		Path:       srcDir,
		Repository: registryHost + "/artifacts/verified",
	}

	ctx := context.Background()
	av, err := UploadArtifact(ctx, output, provider, 0, nil, ArtifactMetadata{})
	if err != nil {
		t.Fatalf("UploadArtifact() error = %v", err)
	}

	dstDir := t.TempDir()
	input := ArtifactInput{
		Name:   "verified",
		URI:    av.Uri,
		Path:   dstDir,
		Digest: map[string]string{"sha256": av.Digest["sha256"]},
	}
	if err := DownloadArtifact(ctx, input, provider); err != nil {
		t.Fatalf("DownloadArtifact() error = %v", err)
	}
	content, err := os.ReadFile(filepath.Join(dstDir, "data.json"))
	if err != nil {
		t.Fatalf("failed to read downloaded file: %v", err)
	}
	if string(content) != `{"ok":true}` {
		t.Errorf("content mismatch: got %q", string(content))
	}
}

func TestDownloadArtifact_OCI_WrongDigest(t *testing.T) {
	reg := registry.New()
	srv := httptest.NewServer(reg)
	defer srv.Close()
	registryHost := strings.TrimPrefix(srv.URL, "http://")
	provider := testOCIProvider(srv)

	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "data.json"), []byte(`{"ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	output := ArtifactOutput{
		Name:       "tampered",
		Type:       "content",
		Path:       srcDir,
		Repository: registryHost + "/artifacts/tampered",
	}

	ctx := context.Background()
	av, err := UploadArtifact(ctx, output, provider, 0, nil, ArtifactMetadata{})
	if err != nil {
		t.Fatalf("UploadArtifact() error = %v", err)
	}

	dstDir := t.TempDir()
	input := ArtifactInput{
		Name:   "tampered",
		URI:    av.Uri,
		Path:   dstDir,
		Digest: map[string]string{"sha256": strings.Repeat("f", 64)},
	}
	err = DownloadArtifact(ctx, input, provider)
	if err == nil {
		t.Fatal("expected error for wrong digest on registry fetch path")
	}
	if !strings.Contains(err.Error(), "digest") {
		t.Errorf("expected digest-related error, got: %v", err)
	}
}

func TestDownloadArtifact_Inline_DigestVerification(t *testing.T) {
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "hello.txt"), []byte("hello world"), 0o644); err != nil {
		t.Fatal(err)
	}

	buf, err := createTarGzBuffer(srcDir)
	if err != nil {
		t.Fatal(err)
	}
	dataBytes := buf.Bytes()
	encoded := base64.StdEncoding.EncodeToString(dataBytes)

	h := sha256.New()
	h.Write(dataBytes)
	correctDigest := hex.EncodeToString(h.Sum(nil))

	t.Run("correct digest", func(t *testing.T) {
		dstDir := t.TempDir()
		input := ArtifactInput{
			Name:   "inline-verified",
			Inline: encoded,
			Path:   dstDir,
			Digest: map[string]string{"sha256": correctDigest},
		}
		if err := DownloadArtifact(context.Background(), input, nil); err != nil {
			t.Fatalf("DownloadArtifact() error = %v", err)
		}
		content, err := os.ReadFile(filepath.Join(dstDir, "hello.txt"))
		if err != nil {
			t.Fatalf("failed to read file: %v", err)
		}
		if string(content) != "hello world" {
			t.Errorf("content mismatch: got %q", string(content))
		}
	})

	t.Run("wrong digest", func(t *testing.T) {
		dstDir := t.TempDir()
		input := ArtifactInput{
			Name:   "inline-verified",
			Inline: encoded,
			Path:   dstDir,
			Digest: map[string]string{"sha256": strings.Repeat("f", 64)},
		}
		err := DownloadArtifact(context.Background(), input, nil)
		if err == nil {
			t.Fatal("expected error for wrong digest")
		}
		var mismatch *DigestMismatchError
		if !errors.As(err, &mismatch) {
			t.Fatalf("expected DigestMismatchError, got %T: %v", err, err)
		}
	})

	t.Run("no digest returns error", func(t *testing.T) {
		dstDir := t.TempDir()
		input := ArtifactInput{
			Name:   "inline-verified",
			Inline: encoded,
			Path:   dstDir,
		}
		if err := DownloadArtifact(context.Background(), input, nil); err == nil {
			t.Fatal("DownloadArtifact() expected error for missing digest, got nil")
		}
	})
}

func TestCreateTarGzBuffer_WithSymlinks(t *testing.T) {
	srcDir := t.TempDir()

	// Create a regular file
	if err := os.WriteFile(filepath.Join(srcDir, "file.txt"), []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a subdirectory with a file
	subDir := filepath.Join(srcDir, "subdir")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "nested.txt"), []byte("nested"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a symlink to a file
	if err := os.Symlink("file.txt", filepath.Join(srcDir, "link-to-file")); err != nil {
		t.Fatal(err)
	}

	// Create a symlink to a directory (this was the bug — .agents/skills -> ../skills)
	if err := os.Symlink("subdir", filepath.Join(srcDir, "link-to-dir")); err != nil {
		t.Fatal(err)
	}

	buf, err := createTarGzBuffer(srcDir)
	if err != nil {
		t.Fatalf("createTarGzBuffer() error = %v", err)
	}
	if buf.Len() == 0 {
		t.Fatal("expected non-empty buffer")
	}

	// Extract and verify symlinks are preserved
	dstDir := t.TempDir()
	if err := extractTarGz(buf, dstDir); err != nil {
		t.Fatalf("extractTarGz() error = %v", err)
	}

	// Verify regular file
	content, err := os.ReadFile(filepath.Join(dstDir, "file.txt"))
	if err != nil {
		t.Fatalf("failed to read file.txt: %v", err)
	}
	if string(content) != "content" {
		t.Errorf("file.txt content = %q, want %q", string(content), "content")
	}

	// Verify nested file
	nested, err := os.ReadFile(filepath.Join(dstDir, "subdir", "nested.txt"))
	if err != nil {
		t.Fatalf("failed to read subdir/nested.txt: %v", err)
	}
	if string(nested) != "nested" {
		t.Errorf("nested.txt content = %q, want %q", string(nested), "nested")
	}

	// Symlinks are resolved to regular files during tar creation.
	// Verify link-to-file is a regular file with the right content.
	linkInfo, err := os.Lstat(filepath.Join(dstDir, "link-to-file"))
	if err != nil {
		t.Fatalf("failed to stat link-to-file: %v", err)
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 {
		t.Error("link-to-file should be a regular file, not a symlink")
	}
	linkedContent, err := os.ReadFile(filepath.Join(dstDir, "link-to-file"))
	if err != nil {
		t.Fatalf("failed to read link-to-file: %v", err)
	}
	if string(linkedContent) != "content" {
		t.Errorf("link-to-file content = %q, want %q", string(linkedContent), "content")
	}

	// Symlink to directory is skipped during creation (directory symlinks
	// are not followed to avoid cycles), so link-to-dir won't exist.
	if _, err := os.Lstat(filepath.Join(dstDir, "link-to-dir")); !os.IsNotExist(err) {
		t.Error("link-to-dir should not exist — directory symlinks are skipped")
	}
}

func TestCreateTarGzBuffer_NestedSymlinks(t *testing.T) {
	// Reproduce the exact layout that caused the tektoncd/pipeline clone failure:
	// .agents/skills -> ../skills (symlink to a directory)
	srcDir := t.TempDir()

	skillsDir := filepath.Join(srcDir, "skills")
	if err := os.MkdirAll(skillsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillsDir, "SKILL.md"), []byte("# Skill"), 0o644); err != nil {
		t.Fatal(err)
	}

	agentsDir := filepath.Join(srcDir, ".agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../skills", filepath.Join(agentsDir, "skills")); err != nil {
		t.Fatal(err)
	}

	buf, err := createTarGzBuffer(srcDir)
	if err != nil {
		t.Fatalf("createTarGzBuffer() should not fail with symlinks to directories, got: %v", err)
	}

	dstDir := t.TempDir()
	if err := extractTarGz(buf, dstDir); err != nil {
		t.Fatalf("extractTarGz() error = %v", err)
	}

	// Directory symlinks are skipped during tar creation (filepath.Walk
	// does not follow them). The .agents/skills symlink won't exist in
	// the extracted output, but the real skills/ directory content is
	// preserved.
	if _, err := os.Lstat(filepath.Join(dstDir, ".agents", "skills")); !os.IsNotExist(err) {
		t.Error(".agents/skills symlink should not exist — directory symlinks are skipped")
	}

	// The real directory content is still accessible at its original path.
	content, err := os.ReadFile(filepath.Join(dstDir, "skills", "SKILL.md"))
	if err != nil {
		t.Fatalf("failed to read skills/SKILL.md: %v", err)
	}
	if string(content) != "# Skill" {
		t.Errorf("SKILL.md content = %q, want %q", string(content), "# Skill")
	}
}

func TestUploadAndDownloadArtifact_WithSymlinks(t *testing.T) {
	reg := registry.New()
	srv := httptest.NewServer(reg)
	defer srv.Close()

	registryHost := strings.TrimPrefix(srv.URL, "http://")
	provider := testOCIProvider(srv)

	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte("package main"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcDir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "pkg", "lib.go"), []byte("package pkg"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink to directory
	if err := os.Symlink("pkg", filepath.Join(srcDir, "link-pkg")); err != nil {
		t.Fatal(err)
	}
	// Symlink to file
	if err := os.Symlink("main.go", filepath.Join(srcDir, "link-main")); err != nil {
		t.Fatal(err)
	}

	output := ArtifactOutput{
		Name:       "source-with-symlinks",
		Path:       srcDir,
		Repository: registryHost + "/artifacts/source-symlinks",
	}

	ctx := context.Background()
	av, err := UploadArtifact(ctx, output, provider, 0, nil, ArtifactMetadata{})
	if err != nil {
		t.Fatalf("UploadArtifact() error = %v", err)
	}

	dstDir := t.TempDir()
	digest := make(map[string]string, len(av.Digest))
	for k, v := range av.Digest {
		digest[string(k)] = v
	}
	input := ArtifactInput{
		Name:   "source-with-symlinks",
		URI:    av.Uri,
		Path:   dstDir,
		Digest: digest,
	}

	if err := DownloadArtifact(ctx, input, provider); err != nil {
		t.Fatalf("DownloadArtifact() error = %v", err)
	}

	// Verify regular file
	content, err := os.ReadFile(filepath.Join(dstDir, "main.go"))
	if err != nil {
		t.Fatalf("failed to read main.go: %v", err)
	}
	if string(content) != "package main" {
		t.Errorf("main.go content = %q, want %q", string(content), "package main")
	}

	// Symlink to file is resolved to a regular file with the same content
	linkInfo, err := os.Lstat(filepath.Join(dstDir, "link-main"))
	if err != nil {
		t.Fatalf("failed to stat link-main: %v", err)
	}
	if linkInfo.Mode()&os.ModeSymlink != 0 {
		t.Error("link-main should be a regular file, not a symlink")
	}
	linkContent, err := os.ReadFile(filepath.Join(dstDir, "link-main"))
	if err != nil {
		t.Fatalf("failed to read link-main: %v", err)
	}
	if string(linkContent) != "package main" {
		t.Errorf("link-main content = %q, want %q", string(linkContent), "package main")
	}

	// Verify lib.go content is accessible under pkg/
	libContent, err := os.ReadFile(filepath.Join(dstDir, "pkg", "lib.go"))
	if err != nil {
		t.Fatalf("failed to read pkg/lib.go: %v", err)
	}
	if string(libContent) != "package pkg" {
		t.Errorf("lib.go content = %q, want %q", string(libContent), "package pkg")
	}
}

func TestExtractTarGz_SkipsSymlinks(t *testing.T) {
	// Craft a tar with a symlink entry manually since createTarGzBuffer
	// resolves symlinks to regular files.
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	tw.WriteHeader(&tar.Header{Name: "safe.txt", Typeflag: tar.TypeReg, Size: 4, Mode: 0o644})
	tw.Write([]byte("safe"))
	tw.WriteHeader(&tar.Header{Name: "abs-link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})
	tw.WriteHeader(&tar.Header{Name: "rel-link", Typeflag: tar.TypeSymlink, Linkname: "../../etc/passwd"})
	tw.Close()
	gw.Close()

	dstDir := t.TempDir()
	if err := extractTarGz(&buf, dstDir); err != nil {
		t.Fatalf("extractTarGz() error = %v", err)
	}

	// Regular file should be extracted
	if _, err := os.Stat(filepath.Join(dstDir, "safe.txt")); err != nil {
		t.Errorf("safe.txt should exist: %v", err)
	}
	// Symlinks should be skipped, not created
	if _, err := os.Lstat(filepath.Join(dstDir, "abs-link")); !os.IsNotExist(err) {
		t.Error("abs-link symlink should not have been created")
	}
	if _, err := os.Lstat(filepath.Join(dstDir, "rel-link")); !os.IsNotExist(err) {
		t.Error("rel-link symlink should not have been created")
	}
}

func TestCreateTarGzBuffer_SymlinkEscapeRejected(t *testing.T) {
	srcDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(srcDir, "safe.txt"), []byte("safe"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a file outside the artifact directory
	outsideDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(outsideDir, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Symlink pointing outside the artifact directory
	if err := os.Symlink(filepath.Join(outsideDir, "secret.txt"), filepath.Join(srcDir, "escape-link")); err != nil {
		t.Fatal(err)
	}

	_, err := createTarGzBuffer(srcDir)
	if err == nil {
		t.Fatal("expected error for symlink escaping artifact directory")
	}
	if !strings.Contains(err.Error(), "outside artifact directory") {
		t.Errorf("expected 'outside artifact directory' in error, got: %v", err)
	}
}

func TestCreateTarGzBuffer_SkipsFIFO(t *testing.T) {
	srcDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(srcDir, "regular.txt"), []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a FIFO (named pipe)
	fifoPath := filepath.Join(srcDir, "pipe")
	if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
		t.Skipf("cannot create FIFO: %v", err)
	}

	buf, err := createTarGzBuffer(srcDir)
	if err != nil {
		t.Fatalf("createTarGzBuffer() should skip FIFO, got error: %v", err)
	}

	dstDir := t.TempDir()
	if err := extractTarGz(buf, dstDir); err != nil {
		t.Fatalf("extractTarGz() error = %v", err)
	}

	// Regular file should be present
	if _, err := os.Stat(filepath.Join(dstDir, "regular.txt")); err != nil {
		t.Errorf("regular.txt should exist: %v", err)
	}

	// FIFO should not be in the archive
	if _, err := os.Lstat(filepath.Join(dstDir, "pipe")); !os.IsNotExist(err) {
		t.Error("FIFO should not be included in the archive")
	}
}

func TestOpenAndArchiveFile_SkipsFIFO(t *testing.T) {
	dir := t.TempDir()

	fifoPath := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifoPath, 0o644); err != nil {
		t.Skipf("cannot create FIFO: %v", err)
	}

	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	// openAndArchiveFile should skip the FIFO via fstat, not block.
	if err := openAndArchiveFile(tw, root, "pipe"); err != nil {
		t.Fatalf("openAndArchiveFile() should skip FIFO, got error: %v", err)
	}

	tw.Close()
	gw.Close()

	// Archive should be empty (no entries written).
	gr, err := gzip.NewReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gr)
	if _, err := tr.Next(); err == nil {
		t.Error("expected no tar entries for a FIFO-only directory")
	}
}

func TestVerifyDigest(t *testing.T) {
	data := []byte("test data for digest verification")
	h := sha256.New()
	h.Write(data)
	correctDigest := hex.EncodeToString(h.Sum(nil))

	tests := []struct {
		name         string
		digest       map[string]string
		wantErr      bool
		wantMismatch bool
	}{
		{name: "nil digest", digest: nil, wantErr: true},
		{name: "empty digest", digest: map[string]string{}, wantErr: true},
		{name: "correct sha256", digest: map[string]string{"sha256": correctDigest}, wantErr: false},
		{name: "wrong sha256", digest: map[string]string{"sha256": strings.Repeat("0", 64)}, wantErr: true, wantMismatch: true},
		{name: "unknown algorithm only", digest: map[string]string{"md5": "abc"}, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyDigest(data, tc.digest)
			if (err != nil) != tc.wantErr {
				t.Errorf("verifyDigest() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantMismatch {
				var mismatch *DigestMismatchError
				if !errors.As(err, &mismatch) {
					t.Errorf("expected DigestMismatchError, got %T", err)
				}
			}
		})
	}
}
