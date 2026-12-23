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

package exec

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"

	v1types "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1/types"
	"github.com/tektoncd/pipeline/pkg/artifactstorage"
)

var _ artifactstorage.Provider = (*ExecProvider)(nil)
var _ artifactstorage.ContentAddressedProvider = (*ExecProvider)(nil)

// ExecProvider implements the Provider and ContentAddressedProvider interfaces
// by delegating to the artifact-transport binary via exec. This avoids pulling
// OCI-related dependencies (crypto/tls, net/http) into the entrypoint binary.
type ExecProvider struct {
	binary       string
	insecure     bool
	dockerConfig string
}

// Option configures the ExecProvider.
type Option func(*ExecProvider)

// WithInsecure allows plain HTTP transport.
func WithInsecure(insecure bool) Option {
	return func(p *ExecProvider) {
		p.insecure = insecure
	}
}

// WithDockerConfig sets the path to a Docker config JSON file for registry auth.
func WithDockerConfig(path string) Option {
	return func(p *ExecProvider) {
		p.dockerConfig = path
	}
}

// NewProvider creates an exec-based artifact storage provider that delegates
// operations to the given binary path. The binary path must be trusted.
func NewProvider(binary string, opts ...Option) *ExecProvider {
	p := &ExecProvider{binary: binary}
	for _, o := range opts {
		o(p)
	}
	return p
}

func (p *ExecProvider) Name() string { return "oci" }

func (p *ExecProvider) ContentAddressed() bool { return true }

func (p *ExecProvider) commonArgs() []string {
	var args []string
	if p.insecure {
		args = append(args, "--insecure")
	}
	if p.dockerConfig != "" {
		args = append(args, "--docker-config="+p.dockerConfig)
	}
	return args
}

func (p *ExecProvider) Store(ctx context.Context, opts artifactstorage.StoreOptions, content io.Reader) (*v1types.ArtifactStorageRef, error) {
	args := []string{"store", "--name=" + opts.ArtifactName, "--repo=" + opts.Repository}
	if opts.MediaType != "" {
		args = append(args, "--media-type="+opts.MediaType)
	}
	if opts.TaskRun != "" {
		args = append(args, "--taskrun="+opts.TaskRun)
	}
	if opts.PipelineRun != "" {
		args = append(args, "--pipelinerun="+opts.PipelineRun)
	}
	if opts.Namespace != "" {
		args = append(args, "--namespace="+opts.Namespace)
	}
	args = append(args, p.commonArgs()...)

	// #nosec G204 -- the binary path is trusted and arguments are passed without a shell.
	cmd := exec.CommandContext(ctx, p.binary, args...)
	cmd.Stdin = content
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("artifact-transport store: %s: %w", strings.TrimSpace(stderr.String()), ctxErr)
		}
		return nil, fmt.Errorf("artifact-transport store: %s: %w", strings.TrimSpace(stderr.String()), err)
	}

	var ref v1types.ArtifactStorageRef
	if err := json.Unmarshal(stdout.Bytes(), &ref); err != nil {
		return nil, fmt.Errorf("parsing store output: %w", err)
	}
	return &ref, nil
}

// cmdReadCloser wraps a stdout pipe so that Close also waits for the subprocess.
type cmdReadCloser struct {
	io.ReadCloser
	cmd    *exec.Cmd
	ctx    context.Context //nolint:containedctx // Close must report cancellation after Fetch returns.
	stderr *bytes.Buffer
}

func (c *cmdReadCloser) Close() error {
	pipeErr := c.ReadCloser.Close()
	waitErr := c.cmd.Wait()
	if waitErr != nil {
		if ctxErr := c.ctx.Err(); ctxErr != nil {
			waitErr = ctxErr
		}
		waitErr = fmt.Errorf("artifact-transport fetch-one: %s: %w", strings.TrimSpace(c.stderr.String()), waitErr)
	}
	return errors.Join(pipeErr, waitErr)
}

func (p *ExecProvider) Fetch(ctx context.Context, ref *v1types.ArtifactStorageRef) (io.ReadCloser, error) {
	args := []string{"fetch-one", "--location=" + ref.Location}
	if ref.Digest != "" {
		args = append(args, "--digest="+ref.Digest)
	}
	args = append(args, p.commonArgs()...)

	// #nosec G204 -- the binary path is trusted and arguments are passed without a shell.
	cmd := exec.CommandContext(ctx, p.binary, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("creating stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("artifact-transport fetch-one: %s: %w", strings.TrimSpace(stderr.String()), ctxErr)
		}
		return nil, fmt.Errorf("artifact-transport fetch-one: %s: %w", strings.TrimSpace(stderr.String()), err)
	}
	return &cmdReadCloser{ReadCloser: pipe, cmd: cmd, ctx: ctx, stderr: &stderr}, nil
}
