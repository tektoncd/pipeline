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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/oras-project/oras-go/v3/registry/remote/auth"
	"github.com/oras-project/oras-go/v3/registry/remote/credentials"
	v1types "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1/types"
	"github.com/tektoncd/pipeline/pkg/artifactstorage"
	ocibackend "github.com/tektoncd/pipeline/pkg/artifactstorage/oci"
	"github.com/tektoncd/pipeline/pkg/entrypoint"
	"github.com/tektoncd/pipeline/pkg/entrypoint/pipeline"
)

const (
	dstPermissions = 0311
	insecureFlag   = "--insecure"
)

func main() {
	if len(os.Args) < 2 {
		log.Fatal("usage: artifact-transport <subcommand> [args...]")
	}

	var err error
	switch os.Args[1] {
	case "cp":
		err = runCp(os.Args[2:])
	case "fetch":
		err = runFetch(os.Args[2:])
	case "store":
		err = runStore(os.Args[2:])
	case "fetch-one":
		err = runFetchOne(os.Args[2:])
	default:
		log.Fatalf("unknown subcommand %q", os.Args[1]) //nolint:gosec // %q escapes newlines and control characters.
	}
	if err != nil {
		log.Fatal(err)
	}
}

func runCp(args []string) error {
	if len(args) != 2 {
		return errors.New("usage: artifact-transport cp <src> <dst>")
	}
	src, dst := args[0], args[1]
	// #nosec G703 -- cp intentionally accepts a caller-supplied source path.
	s, err := os.Open(src)
	if err != nil {
		return err
	}
	defer s.Close()

	// #nosec G703 -- cp intentionally accepts a caller-supplied destination path.
	d, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, dstPermissions)
	if err != nil {
		return err
	}
	if _, err := io.Copy(d, s); err != nil {
		return errors.Join(err, d.Close())
	}
	return d.Close()
}

func runFetch(args []string) error {
	return runFetchWithMarker(args, pipeline.ArtifactsFetchedFile)
}

func runFetchWithMarker(args []string, marker string) error {
	if len(args) < 1 {
		return errors.New("artifact-transport fetch requires at least 1 argument: <inputs-json>")
	}

	inputsJSON := args[0]
	insecure := false
	backend := "oci"
	dockerConfig := ""
	copyTo := ""

	for _, arg := range args[1:] {
		switch {
		case arg == insecureFlag:
			insecure = true
		case strings.HasPrefix(arg, "--backend="):
			backend = arg[len("--backend="):]
		case strings.HasPrefix(arg, "--docker-config="):
			dockerConfig = arg[len("--docker-config="):]
		case strings.HasPrefix(arg, "--copy-to="):
			copyTo = arg[len("--copy-to="):]
			if copyTo == "" {
				return errors.New("artifact-transport fetch: --copy-to cannot be empty")
			}
		default:
			return fmt.Errorf("artifact-transport fetch: unknown flag %q", arg)
		}
	}

	inputs, err := entrypoint.ParseArtifactInputs(inputsJSON)
	if err != nil {
		return fmt.Errorf("parsing artifact inputs: %w", err)
	}
	if copyTo != "" {
		src, err := os.Executable()
		if err != nil {
			return fmt.Errorf("locating artifact transport: %w", err)
		}
		if err := runCp([]string{src, copyTo}); err != nil {
			return fmt.Errorf("copying artifact transport: %w", err)
		}
	}

	provider, err := buildProvider(backend, insecure, dockerConfig)
	if err != nil {
		return err
	}

	ctx := context.Background()
	downloaded := 0
	for _, input := range inputs {
		if input.Reference {
			continue
		}
		if err := os.MkdirAll(input.Path, 0o755); err != nil {
			return fmt.Errorf("creating directory for artifact %q: %w", input.Name, err)
		}
		if err := entrypoint.DownloadArtifact(ctx, input, provider); err != nil {
			return fmt.Errorf("downloading artifact %q: %w", input.Name, err)
		}
		downloaded++
		log.Printf("artifact-transport fetch: downloaded %q to %s", input.Name, input.Path)
	}

	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return fmt.Errorf("creating marker directory: %w", err)
	}
	if err := os.WriteFile(marker, []byte(fmt.Sprintf("fetched %d artifacts\n", downloaded)), 0o600); err != nil {
		return fmt.Errorf("writing fetched marker: %w", err)
	}

	log.Printf("artifact-transport fetch: completed, %d content artifacts downloaded", downloaded)
	return nil
}

func runStore(args []string) error {
	name := ""
	repo := ""
	mediaType := ""
	taskrun := ""
	pipelinerun := ""
	namespace := ""
	insecure := false
	dockerConfig := ""

	for _, arg := range args {
		switch {
		case strings.HasPrefix(arg, "--name="):
			name = arg[len("--name="):]
		case strings.HasPrefix(arg, "--repo="):
			repo = arg[len("--repo="):]
		case strings.HasPrefix(arg, "--media-type="):
			mediaType = arg[len("--media-type="):]
		case strings.HasPrefix(arg, "--taskrun="):
			taskrun = arg[len("--taskrun="):]
		case strings.HasPrefix(arg, "--pipelinerun="):
			pipelinerun = arg[len("--pipelinerun="):]
		case strings.HasPrefix(arg, "--namespace="):
			namespace = arg[len("--namespace="):]
		case arg == insecureFlag:
			insecure = true
		case strings.HasPrefix(arg, "--docker-config="):
			dockerConfig = arg[len("--docker-config="):]
		default:
			return fmt.Errorf("artifact-transport store: unknown flag %q", arg)
		}
	}

	if repo == "" {
		return errors.New("artifact-transport store: --repo is required")
	}

	provider, err := buildProvider("oci", insecure, dockerConfig)
	if err != nil {
		return err
	}

	data, err := io.ReadAll(os.Stdin)
	if err != nil {
		return fmt.Errorf("reading content from stdin: %w", err)
	}

	ctx := context.Background()
	ref, err := provider.Store(ctx, artifactstorage.StoreOptions{
		ArtifactName: name,
		MediaType:    mediaType,
		Repository:   repo,
		TaskRun:      taskrun,
		PipelineRun:  pipelinerun,
		Namespace:    namespace,
	}, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("storing artifact: %w", err)
	}

	return json.NewEncoder(os.Stdout).Encode(ref)
}

func runFetchOne(args []string) error {
	location := ""
	digest := ""
	insecure := false
	dockerConfig := ""

	for _, arg := range args {
		switch {
		case strings.HasPrefix(arg, "--location="):
			location = arg[len("--location="):]
		case strings.HasPrefix(arg, "--digest="):
			digest = arg[len("--digest="):]
		case arg == insecureFlag:
			insecure = true
		case strings.HasPrefix(arg, "--docker-config="):
			dockerConfig = arg[len("--docker-config="):]
		default:
			return fmt.Errorf("artifact-transport fetch-one: unknown flag %q", arg)
		}
	}

	if location == "" {
		return errors.New("artifact-transport fetch-one: --location is required")
	}

	provider, err := buildProvider("oci", insecure, dockerConfig)
	if err != nil {
		return err
	}

	ref := &v1types.ArtifactStorageRef{
		Location: location,
		Digest:   digest,
	}

	rc, err := provider.Fetch(context.Background(), ref)
	if err != nil {
		return fmt.Errorf("fetching artifact: %w", err)
	}
	_, readErr := io.Copy(os.Stdout, rc)
	return errors.Join(readErr, rc.Close())
}

func buildProvider(backend string, insecure bool, dockerConfig string) (artifactstorage.Provider, error) {
	if backend != "oci" {
		return nil, fmt.Errorf("unsupported backend %q", backend)
	}

	var opts []ocibackend.Option
	opts = append(opts, ocibackend.WithInsecure(insecure))

	store, err := buildCredentialStore(dockerConfig)
	if err != nil {
		return nil, err
	}
	if store != nil {
		client := &auth.Client{
			CredentialFunc: remote.NewCredentialFunc(store),
		}
		opts = append(opts, ocibackend.WithAuthClient(client))
	}

	return ocibackend.NewOCIProvider("", opts...), nil
}

func buildCredentialStore(dockerConfig string) (credentials.Store, error) {
	defaultStore := &defaultCredentialStore{}
	if dockerConfig != "" {
		explicit, err := credentials.NewStore(dockerConfig, credentials.StoreOptions{
			IgnoreDefaultNativeStore: true,
		})
		if err != nil {
			return nil, fmt.Errorf("loading docker config from %s: %w", dockerConfig, err)
		}
		return credentials.NewStoreWithFallbacks(explicit, defaultStore), nil
	}
	return defaultStore, nil
}

// Load the default only when the explicit store has no credentials, as the
// previous multi-keychain did.
type defaultCredentialStore struct {
	once  sync.Once
	store credentials.Store
	err   error
}

func (s *defaultCredentialStore) Get(ctx context.Context, address string) (credentials.Credential, error) {
	s.once.Do(func() {
		var path string
		path, s.err = defaultCredentialPath()
		if s.err != nil || path == "" {
			return
		}
		s.store, s.err = credentials.NewStore(path, credentials.StoreOptions{})
		if s.err != nil {
			s.err = fmt.Errorf("loading default registry credentials from %s: %w", path, s.err)
		}
	})
	if s.err != nil {
		return credentials.EmptyCredential, s.err
	}
	if s.store == nil {
		return credentials.EmptyCredential, nil
	}
	return s.store.Get(ctx, address)
}

func (*defaultCredentialStore) Put(context.Context, string, credentials.Credential) error {
	return errors.New("default credential store is read-only")
}

func (*defaultCredentialStore) Delete(context.Context, string) error {
	return errors.New("default credential store is read-only")
}

func defaultCredentialPath() (string, error) {
	home, _ := os.UserHomeDir()
	dockerDir := os.Getenv("DOCKER_CONFIG")
	if dockerDir == "" && home != "" {
		dockerDir = filepath.Join(home, ".docker")
	}
	if dockerDir != "" {
		path := filepath.Join(dockerDir, "config.json")
		exists, err := credentialFileExists(path)
		if err != nil {
			return "", err
		}
		if exists {
			return path, nil
		}
	}

	paths := []string{os.Getenv("REGISTRY_AUTH_FILE")}
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		paths = append(paths, filepath.Join(runtimeDir, "containers", "auth.json"))
	}
	configDir := os.Getenv("XDG_CONFIG_HOME")
	if configDir == "" && home != "" {
		configDir = filepath.Join(home, ".config")
	}
	if configDir != "" {
		paths = append(paths, filepath.Join(configDir, "containers", "auth.json"))
	}
	for _, path := range paths {
		if path == "" {
			continue
		}
		exists, err := credentialFileExists(path)
		if err != nil {
			return "", err
		}
		if exists {
			return path, nil
		}
	}
	return "", nil
}

func credentialFileExists(path string) (bool, error) {
	// #nosec G703 -- credential paths are intentionally configurable via environment variables.
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking registry credentials at %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("registry credentials at %s are not a regular file", path)
	}
	return true, nil
}
