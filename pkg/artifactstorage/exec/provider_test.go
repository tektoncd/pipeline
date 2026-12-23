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
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1types "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1/types"
	"github.com/tektoncd/pipeline/pkg/artifactstorage"
)

func TestMain(m *testing.M) {
	if os.Getenv("TEKTON_EXEC_PROVIDER_TEST_HELPER") == "1" {
		if len(os.Args) < 2 {
			fmt.Fprintln(os.Stderr, "missing command")
			os.Exit(2)
		}
		switch os.Getenv("TEKTON_EXEC_PROVIDER_TEST_MODE") {
		case "stall":
			if os.Args[1] != "store" {
				os.Exit(2)
			}
			if err := os.WriteFile(os.Getenv("TEKTON_EXEC_PROVIDER_TEST_MARKER"), []byte("started"), 0o600); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
			time.Sleep(time.Minute)
			os.Exit(2)
		case "fail":
			fmt.Fprintln(os.Stderr, "registry unavailable")
			os.Exit(23)
		case "crash":
			panic("helper crashed")
		case "fetch-fail":
			if os.Args[1] != "fetch-one" {
				os.Exit(2)
			}
			fmt.Fprint(os.Stdout, "partial content")
			fmt.Fprintln(os.Stderr, "registry fetch failed")
			os.Exit(1)
		case "fetch-stall":
			if os.Args[1] != "fetch-one" {
				os.Exit(2)
			}
			fmt.Fprint(os.Stdout, "started")
			time.Sleep(time.Minute)
			os.Exit(2)
		default:
			fmt.Fprintln(os.Stderr, "unknown test helper mode")
			os.Exit(2)
		}
	}
	os.Exit(m.Run())
}

func TestFetchSubprocessFailure(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEKTON_EXEC_PROVIDER_TEST_HELPER", "1")
	t.Setenv("TEKTON_EXEC_PROVIDER_TEST_MODE", "fetch-fail")
	reader, err := NewProvider(binary).Fetch(context.Background(), &v1types.ArtifactStorageRef{Location: "registry.example/artifacts@sha256:abc"})
	if err != nil {
		t.Fatal(err)
	}
	data, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if readErr != nil || string(data) != "partial content" {
		t.Fatalf("ReadAll = %q, %v", data, readErr)
	}
	if closeErr == nil || !strings.Contains(closeErr.Error(), "registry fetch failed") {
		t.Fatalf("Close = %v, want helper stderr", closeErr)
	}
}

func TestFetchSubprocessContext(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		want error
	}{
		{name: "canceled", want: context.Canceled},
		{name: "deadline exceeded", want: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEKTON_EXEC_PROVIDER_TEST_HELPER", "1")
			t.Setenv("TEKTON_EXEC_PROVIDER_TEST_MODE", "fetch-stall")

			var ctx context.Context
			var cancel context.CancelFunc
			if errors.Is(tc.want, context.DeadlineExceeded) {
				ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
			} else {
				ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
			}
			defer cancel()

			reader, err := NewProvider(binary).Fetch(ctx, &v1types.ArtifactStorageRef{Location: "registry.example/artifacts@sha256:abc"})
			if err != nil {
				t.Fatal(err)
			}
			started := make([]byte, len("started"))
			if _, err := io.ReadFull(reader, started); err != nil || string(started) != "started" {
				cancel()
				_ = reader.Close()
				t.Fatalf("helper startup = %q, %v", started, err)
			}
			if errors.Is(tc.want, context.Canceled) {
				cancel()
			}
			<-ctx.Done()
			_, _ = io.Copy(io.Discard, reader)
			if err := reader.Close(); !errors.Is(err, tc.want) {
				t.Fatalf("Close error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestStoreSubprocessContext(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		want error
	}{
		{name: "canceled", want: context.Canceled},
		{name: "deadline exceeded", want: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "started")
			t.Setenv("TEKTON_EXEC_PROVIDER_TEST_HELPER", "1")
			t.Setenv("TEKTON_EXEC_PROVIDER_TEST_MODE", "stall")
			t.Setenv("TEKTON_EXEC_PROVIDER_TEST_MARKER", marker)

			var ctx context.Context
			var cancel context.CancelFunc
			if errors.Is(tc.want, context.DeadlineExceeded) {
				ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
			} else {
				ctx, cancel = context.WithCancel(context.Background())
			}
			defer cancel()

			provider := NewProvider(binary)
			result := make(chan error, 1)
			go func() {
				_, err := provider.Store(ctx, artifactstorage.StoreOptions{
					ArtifactName: "data",
					Repository:   "registry.example/artifacts",
				}, strings.NewReader("content"))
				result <- err
			}()

			startupDeadline := time.NewTimer(2 * time.Second)
			defer startupDeadline.Stop()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
		waitForStart:
			for {
				select {
				case err := <-result:
					t.Fatalf("helper exited before starting: %v", err)
				case <-startupDeadline.C:
					t.Fatal("helper did not start in time")
				case <-ticker.C:
					if _, err := os.Stat(marker); err == nil {
						break waitForStart
					} else if !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("checking helper marker: %v", err)
					}
				}
			}
			if errors.Is(tc.want, context.Canceled) {
				cancel()
			}

			select {
			case err := <-result:
				if !errors.Is(err, tc.want) {
					t.Fatalf("Store error = %v, want %v", err, tc.want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Store did not return after context ended")
			}
		})
	}
}

func TestStoreSubprocessFailure(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEKTON_EXEC_PROVIDER_TEST_HELPER", "1")
	t.Setenv("TEKTON_EXEC_PROVIDER_TEST_MODE", "fail")

	provider := NewProvider(binary)
	_, err = provider.Store(context.Background(), artifactstorage.StoreOptions{
		ArtifactName: "data",
		Repository:   "registry.example/artifacts",
	}, strings.NewReader("content"))
	var exitErr *osexec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 23 {
		t.Fatalf("Store error = %v, want exit code 23", err)
	}
	if !strings.Contains(err.Error(), "registry unavailable") {
		t.Errorf("Store error does not include helper stderr: %v", err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("ordinary helper failure classified as context error: %v", err)
	}
}
