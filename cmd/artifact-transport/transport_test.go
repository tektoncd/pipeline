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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
	v1types "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1/types"
	"github.com/tektoncd/pipeline/pkg/artifactstorage"
	execprovider "github.com/tektoncd/pipeline/pkg/artifactstorage/exec"
	"github.com/tektoncd/pipeline/pkg/entrypoint"
)

func TestMain(m *testing.M) {
	if os.Getenv("TEKTON_ARTIFACT_TRANSPORT_TEST_HELPER") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestUnknownSubcommandEscapesLogInput(t *testing.T) {
	t.Setenv("TEKTON_ARTIFACT_TRANSPORT_TEST_HELPER", "1")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	cmd := exec.CommandContext(t.Context(), binary, "invalid\nforged log entry")
	output, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatal("unknown subcommand succeeded")
	}
	if !strings.Contains(string(output), `unknown subcommand "invalid\nforged log entry"`) {
		t.Fatalf("unexpected output: %q", output)
	}
	if strings.Count(string(output), "\n") != 1 {
		t.Fatalf("subcommand injected a log line: %q", output)
	}
}

func TestFetchCopiesTransportBeforeRegistryAccess(t *testing.T) {
	credentialEnvironment(t)
	t.Setenv("TEKTON_ARTIFACT_TRANSPORT_TEST_HELPER", "1")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "registry denied", http.StatusForbidden)
	}))
	defer server.Close()
	destination := filepath.Join(t.TempDir(), "artifact-transport")
	inputs := `[{"name":"data","uri":"` + strings.TrimPrefix(server.URL, "http://") + `/repo:latest","path":"` + t.TempDir() + `"}]`
	cmd := exec.CommandContext(t.Context(), binary, "fetch", inputs, "--insecure", "--copy-to="+destination)
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "403") {
		t.Fatalf("fetch error = %v, output = %s; want registry failure", err, output)
	}
	source, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o111 != 0o111 {
		t.Fatalf("copied transport is not executable by all users: %v", info.Mode().Perm())
	}
	if err := os.Chmod(destination, 0o700); err != nil {
		t.Fatal(err)
	}
	copied, err := os.ReadFile(destination)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(source) != sha256.Sum256(copied) {
		t.Fatal("copied transport binary differs from source")
	}
}

func TestCopyTruncatesExistingDestination(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source")
	dst := filepath.Join(dir, "destination")
	if err := os.WriteFile(src, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("old and longer"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runCp([]string{src, dst}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dst)
	if err != nil || string(got) != "new" {
		t.Fatalf("copy = %q, err = %v", got, err)
	}
}

func TestFetchCopiesAndExtractsMixedInputs(t *testing.T) {
	credentialEnvironment(t)
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	content := []byte("artifact content")
	if err := tw.WriteHeader(&tar.Header{Name: "data.txt", Mode: 0o644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	reg := httptest.NewServer(registry.New())
	defer reg.Close()
	host := strings.TrimPrefix(reg.URL, "http://")
	provider, err := buildProvider("oci", true, "")
	if err != nil {
		t.Fatal(err)
	}
	ref, err := provider.Store(context.Background(), artifactstorage.StoreOptions{
		ArtifactName: "test",
		Repository:   host + "/artifacts/test",
	}, bytes.NewReader(archive.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	digest := sha256.Sum256(archive.Bytes())
	inputs, err := json.Marshal([]entrypoint.ArtifactInput{
		{Name: "remote", URI: ref.Location, Path: filepath.Join(dir, "remote"), Digest: map[string]string{"sha256": hex.EncodeToString(digest[:])}},
		{Name: "inline", Inline: base64.StdEncoding.EncodeToString(archive.Bytes()), Path: filepath.Join(dir, "inline"), Digest: map[string]string{"sha256": hex.EncodeToString(digest[:])}},
		{Name: "reference", Reference: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(dir, "artifact-transport")
	marker := filepath.Join(dir, "fetched")
	if err := runFetchWithMarker([]string{string(inputs), "--insecure", "--copy-to=" + destination}, marker); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"remote", "inline"} {
		got, err := os.ReadFile(filepath.Join(dir, name, "data.txt"))
		if err != nil || !bytes.Equal(got, content) {
			t.Errorf("%s contents = %q, err = %v", name, got, err)
		}
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != "fetched 2 artifacts\n" {
		t.Errorf("marker = %q, err = %v", got, err)
	}
	if info, err := os.Stat(destination); err != nil || info.Mode().Perm()&0o111 != 0o111 {
		t.Errorf("copied transport info = %v, err = %v", info, err)
	}
}

func TestExecProviderWithTransport(t *testing.T) {
	credentialEnvironment(t)
	t.Setenv("TEKTON_ARTIFACT_TRANSPORT_TEST_HELPER", "1")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	reg := httptest.NewServer(registry.New())
	defer reg.Close()
	host := strings.TrimPrefix(reg.URL, "http://")
	provider := execprovider.NewProvider(binary, execprovider.WithInsecure(true))
	ctx := context.Background()

	ref, err := provider.Store(ctx, artifactstorage.StoreOptions{
		ArtifactName: "test",
		Repository:   host + "/artifacts/test",
	}, strings.NewReader("content"))
	if err != nil {
		t.Fatal(err)
	}
	reader, err := provider.Fetch(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	data, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil || string(data) != "content" {
		t.Fatalf("Fetch = %q, read error %v, close error %v", data, readErr, closeErr)
	}

	failure := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "registry denied", http.StatusForbidden)
	}))
	defer failure.Close()
	failureRef := &v1types.ArtifactStorageRef{Location: strings.TrimPrefix(failure.URL, "http://") + "/artifacts/test:latest"}
	reader, err = provider.Fetch(ctx, failureRef)
	if err != nil {
		t.Fatal(err)
	}
	_, readErr = io.ReadAll(reader)
	closeErr = reader.Close()
	if readErr != nil || closeErr == nil || !strings.Contains(closeErr.Error(), "403") {
		t.Fatalf("failed Fetch read error = %v, close error = %v; want helper registry error", readErr, closeErr)
	}
	err = entrypoint.DownloadArtifact(ctx, entrypoint.ArtifactInput{
		Name: "test",
		URI:  failureRef.Location,
		Path: t.TempDir(),
	}, provider)
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("DownloadArtifact error = %v; want helper registry error", err)
	}
}
