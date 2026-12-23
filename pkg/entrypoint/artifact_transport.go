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
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	pipelinev1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1/types"
	"github.com/tektoncd/pipeline/pkg/artifactstorage"
	"github.com/tektoncd/pipeline/pkg/entrypoint/pipeline"
)

const algorithmSHA256 = "sha256"

// ArtifactInput describes an artifact to download before step execution.
type ArtifactInput struct {
	Name      string            `json:"name"`                // artifact name
	URI       string            `json:"uri,omitempty"`       // OCI URI (e.g., "registry:5000/artifacts/test@sha256:...")
	Path      string            `json:"path"`                // local path to extract to
	Inline    string            `json:"inline,omitempty"`    // base64-encoded tar.gz content (used instead of URI when set)
	Digest    map[string]string `json:"digest,omitempty"`    // content digest keyed by algorithm (e.g., "sha256": "<hex>")
	Reference bool              `json:"reference,omitempty"` // true for reference artifacts — no download needed, only metadata
}

// ArtifactOutput describes an artifact to upload after step execution.
type ArtifactOutput struct {
	Name       string                  `json:"name"`                 // artifact name
	Type       pipelinev1.ArtifactType `json:"type"`                 // "content" (transported by Tekton) or "reference" (step already stored it)
	Path       string                  `json:"path"`                 // for content: local dir to archive from; for reference: file containing "uri@digest"
	Repository string                  `json:"repository,omitempty"` // OCI repository to push to (content only)
	MediaType  string                  `json:"mediaType,omitempty"`  // artifact media type (content only)
	Subject    bool                    `json:"subject,omitempty"`    // whether this is a SLSA attestation subject
}

// UploadArtifact processes an output artifact after step execution.
//
// For "reference" artifacts, the step already stored the content elsewhere;
// this reads the URI (and required digest) the step wrote to output.Path and
// returns them as-is — no upload happens. A reference artifact with no digest
// is rejected, since Tekton must be able to guarantee every propagated
// reference is digest-pinned.
//
// For "content" artifacts, this archives output.Path into a tar.gz buffer and
// decides based on inlineThreshold and the pod-wide inline budget whether to
// inline the content in the termination message or push it to the storage
// backend via the Provider interface:
//   - size <= inlineThreshold AND pod budget allows: base64-encode and return inline
//   - size fits inlineThreshold but pod budget exhausted, with provider: push to backend
//   - size > inlineThreshold with provider: push to backend
//   - size > inlineThreshold and pod budget exhausted without provider: error (no fallback)
//
// provider may be nil when storage is disabled. budget may be nil, in which
// case only the per-artifact threshold is checked.
// ArtifactMetadata carries provenance metadata for OCI manifest annotations.
type ArtifactMetadata struct {
	TaskRun     string
	PipelineRun string
	Namespace   string
}

func UploadArtifact(ctx context.Context, output ArtifactOutput, provider artifactstorage.Provider, inlineThreshold int, budget *InlineBudgetTracker, metadata ArtifactMetadata) (*pipelinev1.ArtifactValue, error) {
	if output.Type == pipelinev1.ArtifactTypeReference {
		return readReferenceArtifact(output)
	}

	// Create a tar.gz buffer from the output path
	buf, err := createTarGzBuffer(output.Path)
	if err != nil {
		return nil, fmt.Errorf("creating tar.gz archive: %w", err)
	}

	dataBytes := buf.Bytes()
	dataSize := int64(len(dataBytes))

	h := sha256.New()
	h.Write(dataBytes)
	digestHex := hex.EncodeToString(h.Sum(nil))

	// Try to inline if the artifact fits the per-artifact threshold.
	encodedSize := base64.StdEncoding.EncodedLen(len(dataBytes))
	if inlineThreshold > 0 && encodedSize <= inlineThreshold {
		canInline := budget == nil
		if !canInline {
			var consumeErr error
			canInline, consumeErr = budget.TryConsume(encodedSize)
			if consumeErr != nil {
				return nil, fmt.Errorf("updating inline budget for artifact %q: %w", output.Name, consumeErr)
			}
		}
		if canInline {
			return &pipelinev1.ArtifactValue{
				Digest: map[pipelinev1.Algorithm]string{algorithmSHA256: digestHex},
				Size:   dataSize,
				Inline: base64.StdEncoding.EncodeToString(dataBytes),
			}, nil
		}
		// Pod budget exhausted — fall through to backend upload.
	}

	// No usable upload target: either no provider or the output has no
	// repository configured (storage disabled — TEP-0192 digest-only
	// fallback). The inline path above already ran, so if we are here
	// inlining either was not configured or did not succeed.
	if provider == nil || output.Repository == "" {
		if inlineThreshold > 0 {
			if budget != nil && encodedSize <= inlineThreshold {
				return nil, &InlineBudgetExceededError{
					ArtifactName: output.Name,
					ArtifactSize: int64(encodedSize),
					Remaining:    budget.Remaining(),
				}
			}
			return nil, fmt.Errorf("artifact %q (%d bytes encoded) exceeds inline threshold (%d) and no storage backend is configured",
				output.Name, encodedSize, inlineThreshold)
		}
		slog.Warn("Artifact storage is not enabled, content artifact will be digested but not uploaded. "+
			"Set enabled: \"true\" in config-artifact-storage ConfigMap to enable uploads.",
			slog.String("name", output.Name), slog.Int64("size", dataSize))
		return &pipelinev1.ArtifactValue{
			Digest: map[pipelinev1.Algorithm]string{algorithmSHA256: digestHex},
			Size:   dataSize,
		}, nil
	}

	// upload path
	ref, err := provider.Store(ctx, artifactstorage.StoreOptions{
		ArtifactName: output.Name,
		MediaType:    output.MediaType,
		Repository:   output.Repository,
		TaskRun:      metadata.TaskRun,
		PipelineRun:  metadata.PipelineRun,
		Namespace:    metadata.Namespace,
	}, bytes.NewReader(dataBytes))
	if err != nil {
		return nil, fmt.Errorf("storing artifact %q: %w", output.Name, err)
	}

	return &pipelinev1.ArtifactValue{
		Uri:    ref.Location,
		Digest: map[pipelinev1.Algorithm]string{algorithmSHA256: strings.TrimPrefix(ref.Digest, algorithmSHA256+":")},
		Size:   dataSize,
		Ref:    ref,
	}, nil
}

// readReferenceArtifact reads the "uri@sha256:digest" line the step wrote for
// a reference-type artifact, and returns it as an ArtifactValue without any
// upload. The URI must carry a digest suffix ("@sha256:..."): a step that has
// just pushed content always knows its digest, and requiring it here
// guarantees every reference artifact recorded by Tekton is digest-pinned.
func readReferenceArtifact(output ArtifactOutput) (*pipelinev1.ArtifactValue, error) {
	data, err := os.ReadFile(output.Path)
	if err != nil {
		return nil, fmt.Errorf("reading reference artifact %q: %w", output.Name, err)
	}
	uri := strings.TrimSpace(string(data))
	if uri == "" {
		return nil, fmt.Errorf("reference artifact %q: no uri written to %s", output.Name, output.Path)
	}
	idx := strings.LastIndex(uri, "@sha256:")
	if idx == -1 {
		return nil, fmt.Errorf("reference artifact %q: uri %q must carry a digest (\"...@sha256:<digest>\")", output.Name, uri)
	}
	digest := strings.TrimPrefix(uri[idx+1:], "sha256:")
	if len(digest) != 64 {
		return nil, fmt.Errorf("reference artifact %q: digest in uri %q must be 64 hex characters, got %d", output.Name, uri, len(digest))
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return nil, fmt.Errorf("reference artifact %q: invalid hex in digest %q: %w", output.Name, digest, err)
	}
	return &pipelinev1.ArtifactValue{
		Uri: uri,
		Digest: map[pipelinev1.Algorithm]string{
			algorithmSHA256: digest,
		},
	}, nil
}

// DownloadArtifact fetches an artifact via the Provider interface and extracts
// its contents to input.Path. If the input carries inline data, it decodes and
// extracts directly without any network call.
//
// Digest verification is handled by the Provider layer (via VerifiedFetch for
// non-content-addressed backends, or inherently by the transport for
// content-addressed backends like OCI).
// artifactsFetched returns true if the artifact-fetch init container has
// already downloaded all content input artifacts (indicated by its marker file).
func artifactsFetched() bool {
	_, err := os.Stat(pipeline.ArtifactsFetchedFile)
	return err == nil
}

func DownloadArtifact(ctx context.Context, input ArtifactInput, provider artifactstorage.Provider) error {
	if input.Inline != "" {
		return verifyAndExtractInlineArtifact(input)
	}

	if provider == nil {
		return fmt.Errorf("no storage provider configured for downloading artifact %q", input.Name)
	}

	digestStr := ""
	if d, ok := input.Digest[algorithmSHA256]; ok {
		digestStr = algorithmSHA256 + ":" + d
	}
	storageRef := &pipelinev1.ArtifactStorageRef{
		Location: input.URI,
		Digest:   digestStr,
	}

	rc, err := provider.Fetch(ctx, storageRef)
	if err != nil {
		return fmt.Errorf("fetching artifact %q from %s: %w", input.Name, input.URI, err)
	}

	data, err := io.ReadAll(rc)
	closeErr := rc.Close()
	if err != nil {
		return fmt.Errorf("reading artifact %q from %s: %w", input.Name, input.URI, errors.Join(err, closeErr))
	}
	if closeErr != nil {
		return fmt.Errorf("fetching artifact %q from %s: %w", input.Name, input.URI, closeErr)
	}

	if err := verifyDigest(data, input.Digest); err != nil {
		return fmt.Errorf("registry artifact %q: %w", input.Name, err)
	}

	return extractTarGz(bytes.NewReader(data), input.Path)
}

// verifyAndExtractInlineArtifact decodes base64 inline data, verifies its digest if
// expected, and extracts it to the input path.
func verifyAndExtractInlineArtifact(input ArtifactInput) error {
	data, err := base64.StdEncoding.DecodeString(input.Inline)
	if err != nil {
		return fmt.Errorf("decoding inline artifact: %w", err)
	}
	if err := verifyDigest(data, input.Digest); err != nil {
		return fmt.Errorf("inline artifact %q: %w", input.Name, err)
	}
	return extractTarGz(bytes.NewReader(data), input.Path)
}

// DigestMismatchError is returned when downloaded content does not match the expected digest.
type DigestMismatchError struct {
	Algorithm string
	Expected  string
	Actual    string
}

func (e *DigestMismatchError) Error() string {
	return fmt.Sprintf("digest verification failed: expected %s:%s, got %s:%s", e.Algorithm, e.Expected, e.Algorithm, e.Actual)
}

// verifyDigest computes the SHA-256 digest of data and compares it against
// expectedDigest. It returns an error if the digest map is empty or missing
// a sha256 entry, since unverified artifacts must not be accepted.
func verifyDigest(data []byte, expectedDigest map[string]string) error {
	if len(expectedDigest) == 0 {
		return errors.New("artifact has no digest; integrity cannot be verified")
	}
	expected, ok := expectedDigest[algorithmSHA256]
	if !ok {
		return fmt.Errorf("artifact digest has no %s entry; only found algorithms %v", algorithmSHA256, slices.Collect(maps.Keys(expectedDigest)))
	}
	h := sha256.New()
	h.Write(data)
	actual := hex.EncodeToString(h.Sum(nil))
	if actual != expected {
		return &DigestMismatchError{Algorithm: algorithmSHA256, Expected: expected, Actual: actual}
	}
	return nil
}

// createTarGzBuffer creates a tar.gz archive of the directory at path into a buffer.
// Containment is enforced by os.OpenRoot; file types are verified via fstat
// on the opened fd to prevent blocking on a substituted FIFO.
// Internal file symlinks are resolved and archived as regular files.
// Internal directory symlinks are skipped to avoid cycles.
// External symlinks (escaping the root) are rejected.
// Non-regular entries (FIFO, device, socket) are skipped with a log warning.
func createTarGzBuffer(path string) (*bytes.Buffer, error) {
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("opening artifact directory: %w", err)
	}
	defer root.Close()

	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)

	err = filepath.Walk(path, func(file string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(path, file)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}

		if fi.Mode()&os.ModeSymlink != 0 {
			// root.Stat follows symlinks with kernel-enforced
			// containment: returns an error if the target escapes.
			targetInfo, statErr := root.Stat(rel)
			if statErr != nil {
				return fmt.Errorf("symlink %q: target is outside artifact directory or cannot be resolved: %w", rel, statErr)
			}

			if targetInfo.IsDir() {
				slog.Warn("Skipping symlink to directory in artifact output directory", slog.String("path", rel))
				return nil
			}

			if !targetInfo.Mode().IsRegular() {
				slog.Warn("Skipping symlink to non-regular file in artifact output directory", slog.String("path", rel), slog.String("type", targetInfo.Mode().Type().String()))
				return nil
			}

			return openAndArchiveFile(tw, root, rel)
		}

		if fi.IsDir() {
			header, hdrErr := tar.FileInfoHeader(fi, "")
			if hdrErr != nil {
				return hdrErr
			}
			header.Name = rel
			return tw.WriteHeader(header)
		}

		if !fi.Mode().IsRegular() {
			slog.Warn("Skipping non-regular file in artifact output directory", slog.String("path", rel), slog.String("type", fi.Mode().Type().String()))
			return nil
		}

		return openAndArchiveFile(tw, root, rel)
	})
	if err != nil {
		return nil, err
	}

	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, err
	}

	return &buf, nil
}

// openAndArchiveFile opens rel via root with O_NONBLOCK (preventing
// blocks on FIFOs), verifies via fstat that the opened fd is a regular
// file, and writes it into tw.
func openAndArchiveFile(tw *tar.Writer, root *os.Root, rel string) error {
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		slog.Warn("Skipping file: not regular after open",
			slog.String("path", rel), slog.String("type", fi.Mode().Type().String()))
		return nil
	}

	header, err := tar.FileInfoHeader(fi, "")
	if err != nil {
		return err
	}
	header.Name = rel
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

// extractTarGz decompresses a gzip stream and extracts the tar entries to dst.
func extractTarGz(r io.Reader, dst string) error {
	gr, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		target := filepath.Join(dst, header.Name) //nolint:gosec // traversal is checked on the next line
		if !strings.HasPrefix(target, filepath.Clean(dst)+string(os.PathSeparator)) {
			return fmt.Errorf("invalid tar entry: %s", header.Name)
		}

		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeSymlink:
			continue
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(header.Mode&0o777))
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil { //nolint:gosec // size bounded by artifact content
				f.Close()
				return err
			}
			f.Close()
		}
	}
	return nil
}
