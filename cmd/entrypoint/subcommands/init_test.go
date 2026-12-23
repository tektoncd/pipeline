/*
Copyright 2023 The Tekton Authors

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

package subcommands

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tektoncd/pipeline/pkg/entrypoint"
	"github.com/tektoncd/pipeline/pkg/entrypoint/pipeline"
)

func TestEntrypointInit(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "foo.txt")
	dst := filepath.Join(tmp, "bar.txt")
	if err := os.WriteFile(src, []byte("hello world"), 0700); err != nil {
		t.Fatalf("error writing source file: %v", err)
	}

	t.Run("inline artifacts", func(t *testing.T) {
		var archive bytes.Buffer
		gz := gzip.NewWriter(&archive)
		tw := tar.NewWriter(gz)
		content := []byte("inline content")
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
		digest := sha256.Sum256(archive.Bytes())
		for _, tt := range []struct {
			name    string
			digest  string
			wantErr bool
		}{
			{name: "valid", digest: hex.EncodeToString(digest[:])},
			{name: "incorrect digest", digest: strings.Repeat("0", 64), wantErr: true},
		} {
			t.Run(tt.name, func(t *testing.T) {
				dir := t.TempDir()
				oldRoot := tektonRoot
				tektonRoot = dir
				t.Cleanup(func() { tektonRoot = oldRoot })
				if err := os.Mkdir(filepath.Join(dir, "steps"), 0o755); err != nil {
					t.Fatal(err)
				}
				src, dst := filepath.Join(dir, "entrypoint"), filepath.Join(dir, "copy")
				if err := os.WriteFile(src, []byte("binary"), 0o700); err != nil {
					t.Fatal(err)
				}
				inputs, err := json.Marshal([]entrypoint.ArtifactInput{
					{Name: "data", Path: filepath.Join(dir, "artifacts"), Inline: base64.StdEncoding.EncodeToString(archive.Bytes()), Digest: map[string]string{"sha256": tt.digest}},
					{Name: "ref", Reference: true},
				})
				if err != nil {
					t.Fatal(err)
				}
				t.Setenv(pipeline.InlineArtifactInputsEnv, string(inputs))
				err = Process([]string{InitCommand, src, dst, "step"})
				if tt.wantErr {
					if err == nil || !strings.Contains(err.Error(), "digest") {
						t.Fatalf("entrypointInit error = %v, want digest error", err)
					}
					return
				}
				var ok OK
				if !errors.As(err, &ok) {
					t.Fatalf("init result = %v, want success", err)
				}
				got, err := os.ReadFile(filepath.Join(dir, "artifacts", "data.txt"))
				if err != nil || !bytes.Equal(got, content) {
					t.Fatalf("inline content = %q, err = %v", got, err)
				}
			})
		}
	})

	// Override tektonRoot for testing.
	tektonRoot = tmp

	// Create step directory so that symlinks can be successfully created.
	// This is typically done by volume mounts, so it needs to be done manually
	// in tests.
	stepDir := filepath.Join(tmp, "steps")
	if err := os.Mkdir(stepDir, os.ModePerm); err != nil {
		t.Fatalf("error creating step directory: %v", err)
	}

	steps := []string{"a", "b"}
	if err := entrypointInit(src, dst, steps); err != nil {
		t.Fatalf("stepInit: %v", err)
	}

	info, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("error statting destination file: %v", err)
	}

	// os.OpenFile is subject to umasks, so the created permissions of the
	// created dst file might be more restrictive than dstPermissions.
	// excludePerm represents the value of permissions we do not want in the
	// resulting file - e.g. if dstPermissions is 0311, excludePerm should be
	// 0466.
	// This is done instead of trying to look up the system umask, since this
	// relies on syscalls that we are not sure will be portable across
	// environments.
	excludePerm := os.ModePerm ^ dstPermissions
	if p := info.Mode().Perm(); p&excludePerm != 0 {
		t.Errorf("expected permissions <= %#o for destination file but found %#o", dstPermissions, p)
	}

	// Call entrypointInit again to verify idempotency. If a container restarts
	// within a pod, the init entrypoint re-runs with symlinks already present.
	if err := entrypointInit(src, dst, steps); err != nil {
		t.Fatalf("entrypointInit (second call): %v", err)
	}

	// Map of symlinks to expected /tekton/run folders.
	// Expected format:
	// Key: /tekton/steps/<key>
	// Value: /tekton/run/<value>/status
	wantLinks := map[string]string{
		"a": "0",
		"0": "0",
		"b": "1",
		"1": "1",
	}

	direntry, err := os.ReadDir(stepDir)
	if err != nil {
		t.Fatalf("os.ReadDir: %v", err)
	}
	for _, de := range direntry {
		t.Run(de.Name(), func(t *testing.T) {
			l, err := os.Readlink(filepath.Join(stepDir, de.Name()))
			if err != nil {
				t.Fatal(err)
			}
			want, ok := wantLinks[de.Name()]
			if !ok {
				t.Fatalf("unexpected symlink: %s", de.Name())
			}
			if wantDir := filepath.Join(tmp, "run", want, "status"); l != wantDir {
				t.Errorf("want %s, got %s", wantDir, l)
			}
		})
	}
}
