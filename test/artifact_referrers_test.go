//go:build e2e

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

// This file covers the OCI referrers linkage produced by the reconciler
// (AttachReferrers): when a PipelineRun succeeds, every non-subject artifact
// output is linked to the subject artifact through an OCI referrer manifest
// pushed to the subject's repository. It requires a registry implementing
// the OCI distribution spec v1.1 referrers API — the plain docker registry
// deployed by withRegistry has no such endpoint, so the same test fails
// there, proving the coverage is new.
package test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/tektoncd/pipeline/test/parse"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	knativetest "knative.dev/pkg/test"
	"knative.dev/pkg/test/helpers"
)

// ociReferrersResponse mirrors the OCI distribution spec v1.1 referrers
// endpoint response: a list of descriptors referring to the subject digest.
type ociReferrersResponse struct {
	Manifests []ociDescriptor `json:"manifests"`
}

type ociDescriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations"`
}

// ociManifest mirrors the parts of an OCI image manifest the referrer
// assertions need: the Tekton annotations and the subject linkage.
type ociManifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	Annotations   map[string]string `json:"annotations"`
	Subject       *ociDescriptor    `json:"subject"`
}

// TestArtifactReferrers verifies that after a PipelineRun producing a
// subject artifact (subject: true) and a companion artifact succeeds, the
// reconciler has linked the companion to the subject in the OCI registry:
// the referrers API lists a referrer manifest whose annotations name the
// companion artifact and whose subject digest matches the subject.
//
// Failure of the referrer attachment only logs a controller warning — the
// PipelineRun still succeeds — so the assertions here read the registry
// through the API server's service proxy rather than trusting run status.
//
// Zot publishes per-architecture images only; this test is excluded on
// architectures without a Zot image (see initExcludedTests).
//
// @test:execution=serial
// @test:reason=modifies config-artifact-storage and feature-flags ConfigMaps
func TestArtifactReferrers(t *testing.T) {
	skipIfExcluded(t)

	ctx := context.Background()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	c, namespace := setup(ctx, t)
	knativetest.CleanupOnInterrupt(func() { tearDown(ctx, t, c, namespace) }, t.Logf)
	defer tearDown(ctx, t, c, namespace)

	withZot(ctx, t, c, namespace)
	restore := withArtifactStorageAt(ctx, t, c, fmt.Sprintf("zot.%s.svc.cluster.local:5000", namespace))
	defer restore()

	checkFlagsEnabled := requireAllGates(requireEnableArtifactsGate)
	checkFlagsEnabled(ctx, t, c, namespace)

	const (
		sbomName      = "sbom"
		sbomMediaType = "application/vnd.cyclonedx+json"
	)

	produce := parse.MustParseV1Task(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  artifacts:
    outputs:
      - name: image
        type: content
        subject: true
      - name: sbom
        type: content
        mediaType: %s
  steps:
    - name: produce
      image: %s
      script: |
        mkdir -p $(outputs.image.path) $(outputs.sbom.path)
        printf 'placeholder image bytes' > $(outputs.image.path)/image.tar
        printf '{"bomFormat":"CycloneDX","specVersion":"1.6","components":[]}' > $(outputs.sbom.path)/sbom.json
`, helpers.ObjectNameForTest(t), namespace, sbomMediaType, getTestImage(busyboxImage)))
	if _, err := c.V1TaskClient.Create(ctx, produce, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create producer Task: %v", err)
	}

	pipeline := parse.MustParseV1Pipeline(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  tasks:
    - name: produce
      taskRef:
        name: %s
`, helpers.ObjectNameForTest(t), namespace, produce.Name))
	if _, err := c.V1PipelineClient.Create(ctx, pipeline, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create Pipeline: %v", err)
	}

	prName := helpers.ObjectNameForTest(t)
	pr := parse.MustParseV1PipelineRun(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  pipelineRef:
    name: %s
`, prName, namespace, pipeline.Name))
	if _, err := c.V1PipelineRunClient.Create(ctx, pr, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create PipelineRun: %v", err)
	}

	if err := WaitForPipelineRunState(ctx, c, prName, timeout, PipelineRunSucceed(prName), "PipelineRunSucceeded", v1Version); err != nil {
		t.Fatalf("Error waiting for PipelineRun to finish: %v", err)
	}

	// Read the subject artifact's registry coordinates from the producer's
	// recorded outputs: the URI gives the repository, the digest identifies
	// the subject for the referrers query.
	prodTRs, err := c.V1TaskRunClient.List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("tekton.dev/pipelineRun=%s,tekton.dev/pipelineTask=produce", prName),
	})
	if err != nil {
		t.Fatalf("Failed to list produce TaskRuns: %v", err)
	}
	if len(prodTRs.Items) != 1 {
		t.Fatalf("expected exactly one produce TaskRun, got %d", len(prodTRs.Items))
	}
	subjectURI := ""
	for _, out := range prodTRs.Items[0].Status.Artifacts.Outputs {
		if out.Name == "image" {
			subjectURI = out.Values[0].Uri
		}
	}
	if subjectURI == "" {
		t.Fatalf("producer TaskRun did not record the subject artifact output; got %+v", prodTRs.Items[0].Status.Artifacts)
	}

	zotHost := fmt.Sprintf("zot.%s.svc.cluster.local:5000", namespace)
	if !strings.HasPrefix(subjectURI, zotHost+"/") {
		t.Fatalf("subject URI %q does not point at the Zot registry host %q", subjectURI, zotHost)
	}
	// Values[0].Uri is the registry reference of the uploaded artifact —
	// "<host>/<repo>@sha256:<manifest digest>" — while Values[0].Digest is
	// the digest of the artifact's *content* (the file bytes). The referrers
	// API is keyed on the manifest digest, so take it from the URI.
	at := strings.LastIndex(subjectURI, "@sha256:")
	if at == -1 {
		t.Fatalf("subject URI %q is not digest-addressed", subjectURI)
	}
	subjectRepo := strings.TrimSuffix(strings.TrimPrefix(subjectURI, zotHost+"/"), subjectURI[at:])
	subjectDigest := subjectURI[at+1:]
	if subjectRepo == "" || subjectDigest == "" {
		t.Fatalf("failed to derive repository and digest from subject URI %q (repo %q, digest %q)", subjectURI, subjectRepo, subjectDigest)
	}

	// Attachment happens in the reconcile that marks the run succeeded and
	// only logs a warning on failure, so poll the referrers endpoint rather
	// than asserting once.
	referrers, err := pollReferrers(ctx, c, namespace, subjectRepo, subjectDigest)
	if err != nil {
		t.Fatalf("referrers for subject %s@%s were not linked: %v (check controller logs for \"Failed to attach artifact referrers\")", subjectRepo, subjectDigest, err)
	}

	// Exactly one referrer is expected: the companion SBOM artifact. Fetch
	// its manifest and assert the Tekton annotations and subject linkage.
	if len(referrers.Manifests) != 1 {
		t.Fatalf("expected exactly 1 referrer for the subject, got %d: %+v", len(referrers.Manifests), referrers.Manifests)
	}
	referrerDigest := referrers.Manifests[0].Digest

	manifestRaw, err := zotProxyGet(ctx, c, namespace, fmt.Sprintf("/v2/%s/manifests/%s", subjectRepo, referrerDigest))
	if err != nil {
		t.Fatalf("failed to fetch referrer manifest %s: %v", referrerDigest, err)
	}
	var manifest ociManifest
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatalf("failed to parse referrer manifest %s: %v\nmanifest: %s", referrerDigest, err, manifestRaw)
	}
	if manifest.Subject == nil || manifest.Subject.Digest != subjectDigest {
		t.Fatalf("referrer manifest %s has wrong subject; want %s, got %+v", referrerDigest, subjectDigest, manifest.Subject)
	}
	if manifest.Annotations["tekton.dev/artifact.name"] != sbomName {
		t.Fatalf("referrer manifest %s does not name the companion artifact %q; annotations: %v", referrerDigest, sbomName, manifest.Annotations)
	}
	if manifest.Annotations["org.opencontainers.image.artifact.type"] != sbomMediaType {
		t.Fatalf("referrer manifest %s does not carry artifact type %q; annotations: %v", referrerDigest, sbomMediaType, manifest.Annotations)
	}
}

// referrerPollTimeout bounds the wait for the referrers API to list the
// companion artifact. Attachment runs in the same reconcile that marks the
// PipelineRun succeeded, so by the time the run is green the referrer is
// normally already there; this only absorbs small propagation delays.
const referrerPollTimeout = 2 * time.Minute

// pollReferrers queries the Zot referrers API through the API server's
// service proxy until it returns a non-empty referrer list for the subject.
func pollReferrers(ctx context.Context, c *clients, namespace, repo, subjectDigest string) (*ociReferrersResponse, error) {
	deadline := time.Now().Add(referrerPollTimeout)
	path := fmt.Sprintf("/v2/%s/referrers/%s", repo, subjectDigest)
	for {
		raw, err := zotProxyGet(ctx, c, namespace, path)
		if err == nil {
			var resp ociReferrersResponse
			if jsonErr := json.Unmarshal(raw, &resp); jsonErr == nil && len(resp.Manifests) > 0 {
				return &resp, nil
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("no referrers returned for %s within %s (last response: %q, %v)", path, referrerPollTimeout, raw, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// zotProxyGet issues a GET against the Zot service through the kube API
// server's service proxy, so the test works from outside the cluster
// without port-forwarding (the zot.<ns> DNS name only resolves in-cluster).
func zotProxyGet(ctx context.Context, c *clients, namespace, path string) ([]byte, error) {
	return c.KubeClient.CoreV1().Services(namespace).ProxyGet("http", "zot", "5000", path, nil).DoRaw(ctx)
}
