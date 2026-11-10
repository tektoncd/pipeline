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
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/tektoncd/pipeline/pkg/artifactstorage"
)

func TestOCIProvider_StoreRetentionTags(t *testing.T) {
	server := httptest.NewServer(registry.New())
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
		tag := strings.Replace(digestRef.DigestStr(), ":", "-", 1)
		wantTags[tag] = digestRef.DigestStr()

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
	if len(wantTags) != 2 {
		t.Fatal("distinct uploads must retain separate tags")
	}
	tags, err := remote.List(repo, remote.WithContext(t.Context()))
	if err != nil {
		t.Fatal(err)
	}
	if len(tags) != len(wantTags) {
		t.Fatalf("registry has %d tags, want %d", len(tags), len(wantTags))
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
		if desc.Digest.String() != wantDigest {
			t.Errorf("tag %s resolves to %s, want %s", tag, desc.Digest.String(), wantDigest)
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

func TestIsNotFound(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "transport error with 404 status code",
			err:  &transport.Error{StatusCode: http.StatusNotFound},
			want: true,
		},
		{
			name: "transport error with MANIFEST_UNKNOWN diagnostic",
			err: &transport.Error{
				StatusCode: http.StatusBadRequest,
				Errors:     []transport.Diagnostic{{Code: transport.ManifestUnknownErrorCode}},
			},
			want: true,
		},
		{
			name: "transport error with NAME_UNKNOWN diagnostic",
			err: &transport.Error{
				StatusCode: http.StatusBadRequest,
				Errors:     []transport.Diagnostic{{Code: transport.NameUnknownErrorCode}},
			},
			want: true,
		},
		{
			name: "transport error with 403 is not treated as not-found",
			err:  &transport.Error{StatusCode: http.StatusForbidden},
			want: false,
		},
		{
			name: "repo name containing 404 is not treated as not-found",
			err: &transport.Error{
				StatusCode: http.StatusForbidden,
				Errors:     []transport.Diagnostic{{Code: transport.DeniedErrorCode, Message: "artifacts404: access denied"}},
			},
			want: false,
		},
		{
			name: "non-transport error is not treated as not-found",
			err:  errors.New("connection refused"),
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isNotFound(tt.err)
			if got != tt.want {
				t.Errorf("isNotFound() = %v, want %v", got, tt.want)
			}
		})
	}
}
