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
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"

	v1types "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1/types"
	"github.com/tektoncd/pipeline/pkg/artifactstorage"
)

// OCIProvider implements the Provider and ContentAddressedProvider interfaces
// using OCI registries via oras-go/v2.
type OCIProvider struct {
	repository string
	insecure   bool
	client     *auth.Client
}

var _ artifactstorage.Provider = (*OCIProvider)(nil)
var _ artifactstorage.ContentAddressedProvider = (*OCIProvider)(nil)

// Option configures the OCI provider.
type Option func(*OCIProvider)

// WithInsecure allows plain HTTP transport and skips TLS verification.
func WithInsecure(insecure bool) Option {
	return func(p *OCIProvider) {
		p.insecure = insecure
	}
}

// WithAuthClient sets the auth client used for all registry calls.
func WithAuthClient(c *auth.Client) Option {
	return func(p *OCIProvider) {
		p.client = c
	}
}

// NewOCIProvider creates an OCI-backed artifact storage provider.
func NewOCIProvider(repository string, opts ...Option) *OCIProvider {
	p := &OCIProvider{
		repository: repository,
	}
	for _, o := range opts {
		o(p)
	}
	return p
}

func (p *OCIProvider) Name() string { return "oci" }

func (p *OCIProvider) ContentAddressed() bool { return true }

func (p *OCIProvider) newRepo(reference string) (*remote.Repository, error) {
	repo, err := remote.NewRepository(reference)
	if err != nil {
		return nil, err
	}
	repo.Registry.PlainHTTP = p.insecure
	if p.client != nil {
		repo.Registry.Client = p.client
	}
	if p.insecure {
		if p.client != nil {
			clientCopy := p.client.Clone()
			clientCopy.Client = &http.Client{
				Transport: &http.Transport{
					TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // user opted in
				},
			}
			repo.Registry.Client = clientCopy
		} else {
			repo.Registry.Client = &auth.Client{
				Client: &http.Client{
					Transport: &http.Transport{
						TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // user opted in
					},
				},
			}
		}
	}
	return repo, nil
}

const artifactConfigMediaType = "application/vnd.tekton.artifact.config.v1+json"

func (p *OCIProvider) Store(ctx context.Context, opts artifactstorage.StoreOptions, contentReader io.Reader) (*v1types.ArtifactStorageRef, error) {
	data, err := io.ReadAll(contentReader)
	if err != nil {
		return nil, fmt.Errorf("reading content: %w", err)
	}

	h := sha256.New()
	h.Write(data)
	contentDigest := hex.EncodeToString(h.Sum(nil))

	layerMediaType := opts.MediaType
	if layerMediaType == "" {
		layerMediaType = detectContentType(data)
	}

	now := time.Now().UTC().Format(time.RFC3339)

	cfgBlob := struct {
		Created  string `json:"created"`
		Artifact struct {
			Name        string `json:"name"`
			TaskRun     string `json:"taskrun,omitempty"`
			PipelineRun string `json:"pipelinerun,omitempty"`
			Namespace   string `json:"namespace,omitempty"`
			ContentType string `json:"contentType,omitempty"`
		} `json:"artifact"`
	}{
		Created: now,
	}
	cfgBlob.Artifact.Name = opts.ArtifactName
	cfgBlob.Artifact.ContentType = layerMediaType
	annotations := map[string]string{
		"dev.tekton.artifact/name":    opts.ArtifactName,
		"dev.tekton.artifact/created": now,
	}
	if opts.TaskRun != "" {
		cfgBlob.Artifact.TaskRun = opts.TaskRun
		annotations["dev.tekton.artifact/taskrun"] = opts.TaskRun
	}
	if opts.PipelineRun != "" {
		cfgBlob.Artifact.PipelineRun = opts.PipelineRun
		annotations["dev.tekton.artifact/pipelinerun"] = opts.PipelineRun
	}
	if opts.Namespace != "" {
		cfgBlob.Artifact.Namespace = opts.Namespace
		annotations["dev.tekton.artifact/namespace"] = opts.Namespace
	}

	repoName := opts.Repository
	if repoName == "" {
		repoName = p.repository
	}

	repo, err := p.newRepo(repoName)
	if err != nil {
		return nil, fmt.Errorf("creating repository client for %q: %w", repoName, err)
	}

	// Push the content layer as a blob.
	layerDesc := content.NewDescriptorFromBytes(layerMediaType, data)
	if err := repo.Push(ctx, layerDesc, bytes.NewReader(data)); err != nil {
		return nil, fmt.Errorf("pushing content blob: %w", err)
	}

	// Push the config blob.
	cfgJSON, err := json.Marshal(cfgBlob)
	if err != nil {
		return nil, fmt.Errorf("marshaling config blob: %w", err)
	}
	cfgDesc := content.NewDescriptorFromBytes(artifactConfigMediaType, cfgJSON)
	if err := repo.Push(ctx, cfgDesc, bytes.NewReader(cfgJSON)); err != nil {
		return nil, fmt.Errorf("pushing config blob: %w", err)
	}

	// Build and push the manifest.
	manifest := ocispec.Manifest{
		MediaType:   ocispec.MediaTypeImageManifest,
		Config:      cfgDesc,
		Layers:      []ocispec.Descriptor{layerDesc},
		Annotations: annotations,
	}
	manifest.SchemaVersion = 2

	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return nil, fmt.Errorf("marshaling manifest: %w", err)
	}
	manifestDesc := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, manifestJSON)

	// Tag with digest-based tag for retention (prevents untagged cleanup).
	tag := strings.Replace(manifestDesc.Digest.String(), ":", "-", 1)
	if err := repo.PushReference(ctx, manifestDesc, bytes.NewReader(manifestJSON), tag); err != nil {
		return nil, fmt.Errorf("pushing tagged manifest to %s:%s: %w", repoName, tag, err)
	}

	return &v1types.ArtifactStorageRef{
		Backend:     "oci",
		Location:    repoName + "@" + manifestDesc.Digest.String(),
		Digest:      "sha256:" + contentDigest,
		ContentType: layerMediaType,
	}, nil
}

func (p *OCIProvider) Fetch(ctx context.Context, ref *v1types.ArtifactStorageRef) (io.ReadCloser, error) {
	repoName, digestRef := splitLocation(ref.Location)
	repo, err := p.newRepo(repoName)
	if err != nil {
		return nil, fmt.Errorf("creating repository client for %q: %w", repoName, err)
	}

	// Resolve the reference to get the manifest descriptor.
	manifestDesc, err := repo.Resolve(ctx, digestRef)
	if err != nil {
		return nil, fmt.Errorf("resolving artifact %q: %w", ref.Location, err)
	}

	// Fetch the manifest to find the first layer.
	manifestRC, err := repo.Fetch(ctx, manifestDesc)
	if err != nil {
		return nil, fmt.Errorf("fetching manifest from %s: %w", ref.Location, err)
	}
	defer manifestRC.Close()

	var manifest ocispec.Manifest
	if err := json.NewDecoder(manifestRC).Decode(&manifest); err != nil {
		return nil, fmt.Errorf("decoding manifest: %w", err)
	}
	if len(manifest.Layers) == 0 {
		return nil, fmt.Errorf("artifact at %s has no layers", ref.Location)
	}

	// Fetch the first layer (content blob).
	layerRC, err := repo.Fetch(ctx, manifest.Layers[0])
	if err != nil {
		return nil, fmt.Errorf("fetching layer from %s: %w", ref.Location, err)
	}

	if digestStr := strings.TrimPrefix(ref.Digest, "sha256:"); digestStr != "" {
		return artifactstorage.NewVerifyingReader(layerRC, digestStr), nil
	}
	return layerRC, nil
}

// splitLocation splits a location like "host/repo@sha256:abc" or "host/repo:tag"
// into the bare repository name and the full reference. v3 of oras-go requires
// NewRepository to receive a plain repository without tag or digest.
func splitLocation(location string) (repo, reference string) {
	if idx := strings.Index(location, "@"); idx >= 0 {
		return location[:idx], location
	}
	// Handle tag references like "host/repo:tag". The tag is after the last ":"
	// but only if it comes after the last "/", to avoid splitting on the port
	// in "host:port/repo".
	lastSlash := strings.LastIndex(location, "/")
	if idx := strings.LastIndex(location, ":"); idx > lastSlash {
		return location[:idx], location
	}
	return location, location
}

// detectContentType sniffs the content bytes and returns a MIME type.
func detectContentType(data []byte) string {
	trimmed := bytes.TrimLeft(data, " \t\r\n")
	if len(trimmed) > 0 {
		switch trimmed[0] {
		case '{', '[':
			return "application/json"
		case '<':
			return "application/xml"
		}
	}
	ct := http.DetectContentType(data)
	if strings.HasPrefix(ct, "text/") {
		return "text/plain; charset=utf-8"
	}
	return "application/octet-stream"
}
