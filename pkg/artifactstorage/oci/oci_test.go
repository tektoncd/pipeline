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

package oci

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"

	"github.com/tektoncd/pipeline/pkg/artifactstorage"
)

func newTestRegistry(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(registry.New())
}

func TestOCIProvider_StoreAndFetch(t *testing.T) {
	server := newTestRegistry(t)
	defer server.Close()
	repository := strings.TrimPrefix(server.URL, "http://") + "/artifacts/team-a/sbom"
	p := NewOCIProvider(repository, WithInsecure(true))

	for _, content := range []string{"first artifact", "second artifact"} {
		ref, err := p.Store(t.Context(), artifactstorage.StoreOptions{
			ArtifactName: "sbom", Namespace: "team-a",
		}, strings.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}

		if ref.Backend != "oci" {
			t.Errorf("Backend = %q, want %q", ref.Backend, "oci")
		}
		if !strings.Contains(ref.Location, "@sha256:") {
			t.Errorf("Location %q should contain @sha256:", ref.Location)
		}

		reader, err := p.Fetch(t.Context(), ref)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(reader)
		closeErr := reader.Close()
		if err != nil {
			t.Fatal(err)
		}
		if closeErr != nil {
			t.Fatal(closeErr)
		}
		if string(data) != content {
			t.Errorf("fetched %q, want %q", data, content)
		}
	}
}

func TestOCIProvider_StoreRetentionTags(t *testing.T) {
	server := newTestRegistry(t)
	defer server.Close()
	repository := strings.TrimPrefix(server.URL, "http://") + "/artifacts/team-a/sbom"
	p := NewOCIProvider(repository, WithInsecure(true))
	repo, err := name.NewRepository(repository, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}

	wantTags := make(map[string]string)
	for _, content := range []string{"first artifact", "second artifact"} {
		ref, err := p.Store(t.Context(), artifactstorage.StoreOptions{
			ArtifactName: "sbom", Namespace: "team-a",
		}, strings.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		digestRef, err := name.NewDigest(ref.Location, name.Insecure)
		if err != nil {
			t.Fatalf("Location must be digest-pinned: %v", err)
		}
		digest := digestRef.DigestStr()
		wantTags[strings.Replace(digest, ":", "-", 1)] = digest
	}
	if len(wantTags) != 2 {
		t.Fatal("distinct uploads must retain separate tags")
	}
	tags, err := remote.List(repo, remote.WithContext(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != len(wantTags) {
		t.Fatalf("registry has %d tags, want %d: %v", len(tags), len(wantTags), tags)
	}
	for _, tag := range tags {
		wantDigest, ok := wantTags[tag]
		if !ok {
			t.Fatalf("unexpected retention tag %q", tag)
		}
		desc, err := remote.Get(repo.Tag(tag), remote.WithContext(t.Context()))
		if err != nil {
			t.Fatal(err)
		}
		if got := desc.Digest.String(); got != wantDigest {
			t.Errorf("tag %s resolves to %s, want %s", tag, got, wantDigest)
		}
	}
}

func TestOCIProvider_Name(t *testing.T) {
	p := NewOCIProvider("registry.example.com/artifacts")
	if got := p.Name(); got != "oci" {
		t.Errorf("Name() = %q, want %q", got, "oci")
	}
}

func TestOCIProvider_ImplementsInterfaces(t *testing.T) {
	p := NewOCIProvider("registry.example.com/artifacts")
	var _ artifactstorage.Provider = p
}

func TestNewOCIProvider_WithOptions(t *testing.T) {
	p := NewOCIProvider("registry.example.com/artifacts",
		WithInsecure(true),
	)
	if !p.insecure {
		t.Error("expected insecure to be true")
	}
	if p.repository != "registry.example.com/artifacts" {
		t.Errorf("repository = %q, want %q", p.repository, "registry.example.com/artifacts")
	}
}

func TestNewRepoInsecureClonesUsedAuthClient(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test") != "preserved" {
			http.Error(w, "missing header", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	tlsServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test") != "preserved" {
			http.Error(w, "missing header", http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer tlsServer.Close()

	originalHTTPClient := &http.Client{}
	client := &auth.Client{
		Client: originalHTTPClient,
		Header: http.Header{"X-Test": []string{"preserved"}},
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("original client status = %d", response.StatusCode)
	}

	provider := NewOCIProvider("", WithInsecure(true), WithAuthClient(client))
	repo, err := provider.newRepo("registry.example.com/artifacts")
	if err != nil {
		t.Fatal(err)
	}
	clone, ok := repo.Registry.Client.(*auth.Client)
	if !ok || clone == client {
		t.Fatal("expected an independent auth client")
	}
	if client.Client != originalHTTPClient {
		t.Fatal("original HTTP client was modified")
	}
	request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, tlsServer.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err = clone.Do(request)
	if err != nil {
		t.Fatalf("cloned client request: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("cloned client status = %d", response.StatusCode)
	}
}

func TestDetectContentType(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want string
	}{
		{"json object", []byte(`{"key": "value"}`), "application/json"},
		{"json array", []byte(`[1,2,3]`), "application/json"},
		{"xml", []byte(`<root><child/></root>`), "application/xml"},
		{"binary", []byte{0x00, 0x01, 0x02}, "application/octet-stream"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := detectContentType(tt.data)
			if got != tt.want {
				t.Errorf("detectContentType() = %q, want %q", got, tt.want)
			}
		})
	}
}
