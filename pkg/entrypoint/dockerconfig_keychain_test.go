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

package entrypoint

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
)

func TestNewKeychainFromDockerConfig(t *testing.T) {
	cfg := map[string]interface{}{
		"auths": map[string]interface{}{
			"ghcr.io": map[string]string{
				"auth": base64.StdEncoding.EncodeToString([]byte("artifact-user:artifact-pass")),
			},
		},
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(configPath, data, 0600); err != nil {
		t.Fatal(err)
	}

	kc, err := NewKeychainFromDockerConfig(configPath)
	if err != nil {
		t.Fatalf("NewKeychainFromDockerConfig: %v", err)
	}

	reg, err := name.NewRegistry("ghcr.io")
	if err != nil {
		t.Fatal(err)
	}
	auth, err := kc.Resolve(reg)
	if err != nil {
		t.Fatalf("Resolve(ghcr.io): %v", err)
	}
	if auth == authn.Anonymous {
		t.Fatal("expected credentials for ghcr.io, got Anonymous")
	}
	got, err := auth.Authorization()
	if err != nil {
		t.Fatal(err)
	}
	if got.Username != "artifact-user" || got.Password != "artifact-pass" {
		t.Errorf("got user=%q pass=%q, want artifact-user/artifact-pass", got.Username, got.Password)
	}
}

func TestKeychainFromDockerConfig_UnknownRegistry(t *testing.T) {
	cfg := map[string]interface{}{
		"auths": map[string]interface{}{
			"ghcr.io": map[string]string{
				"auth": base64.StdEncoding.EncodeToString([]byte("user:pass")),
			},
		},
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), data, 0600); err != nil {
		t.Fatal(err)
	}

	kc, err := NewKeychainFromDockerConfig(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}

	reg, err := name.NewRegistry("gcr.io")
	if err != nil {
		t.Fatal(err)
	}
	auth, err := kc.Resolve(reg)
	if err != nil {
		t.Fatalf("Resolve(gcr.io): %v", err)
	}
	if auth != authn.Anonymous {
		t.Error("expected Anonymous for unregistered registry, got credentials")
	}
}

func TestKeychainFromDockerConfig_MultiKeychainFallback(t *testing.T) {
	artifactCfg := map[string]interface{}{
		"auths": map[string]interface{}{
			"ghcr.io": map[string]string{
				"auth": base64.StdEncoding.EncodeToString([]byte("artifact-user:artifact-pass")),
			},
		},
	}
	data, err := json.Marshal(artifactCfg)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), data, 0600); err != nil {
		t.Fatal(err)
	}

	artifactKC, err := NewKeychainFromDockerConfig(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}

	combined := authn.NewMultiKeychain(artifactKC, authn.DefaultKeychain)

	reg, err := name.NewRegistry("ghcr.io")
	if err != nil {
		t.Fatal(err)
	}
	auth, err := combined.Resolve(reg)
	if err != nil {
		t.Fatal(err)
	}
	if auth == authn.Anonymous {
		t.Fatal("expected artifact credentials for ghcr.io via multi-keychain")
	}
	got, err := auth.Authorization()
	if err != nil {
		t.Fatal(err)
	}
	if got.Username != "artifact-user" {
		t.Errorf("multi-keychain resolved user=%q, want artifact-user", got.Username)
	}
}

func TestNewKeychainFromDockerConfig_MissingFile(t *testing.T) {
	kc, err := NewKeychainFromDockerConfig("/nonexistent/path/config.json")
	if err != nil {
		t.Fatalf("unexpected error for missing file: %v", err)
	}
	reg, err := name.NewRegistry("ghcr.io")
	if err != nil {
		t.Fatal(err)
	}
	auth, err := kc.Resolve(reg)
	if err != nil {
		t.Fatal(err)
	}
	if auth != authn.Anonymous {
		t.Error("expected Anonymous for missing config file")
	}
}

// TestKanikoScenario_MultiKeychainPreservesUserCreds simulates the kaniko
// scenario: artifact creds are for ghcr.io, user (kaniko) creds are for
// gcr.io. The multi-keychain must resolve both without overriding
// DOCKER_CONFIG.
func TestKanikoScenario_MultiKeychainPreservesUserCreds(t *testing.T) {
	// Artifact registry config (ghcr.io) — mounted at /tekton/artifacts/.docker/
	artifactCfg := map[string]interface{}{
		"auths": map[string]interface{}{
			"ghcr.io": map[string]string{
				"auth": base64.StdEncoding.EncodeToString([]byte("artifact-user:artifact-pass")),
			},
		},
	}
	artifactData, err := json.Marshal(artifactCfg)
	if err != nil {
		t.Fatal(err)
	}
	artifactDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(artifactDir, "config.json"), artifactData, 0600); err != nil {
		t.Fatal(err)
	}

	// User registry config (gcr.io) — what creds-init writes to $HOME/.docker/
	userCfg := map[string]interface{}{
		"auths": map[string]interface{}{
			"gcr.io": map[string]string{
				"auth": base64.StdEncoding.EncodeToString([]byte("kaniko-user:kaniko-pass")),
			},
		},
	}
	userData, err := json.Marshal(userCfg)
	if err != nil {
		t.Fatal(err)
	}
	userDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(userDir, "config.json"), userData, 0600); err != nil {
		t.Fatal(err)
	}

	// Build the artifact keychain from the artifact config file
	artifactKC, err := NewKeychainFromDockerConfig(filepath.Join(artifactDir, "config.json"))
	if err != nil {
		t.Fatalf("NewKeychainFromDockerConfig: %v", err)
	}

	// Build the user keychain (simulates what DefaultKeychain would do)
	userKC, err := NewKeychainFromDockerConfig(filepath.Join(userDir, "config.json"))
	if err != nil {
		t.Fatalf("NewKeychainFromDockerConfig for user: %v", err)
	}

	// Compose: artifact first, user second (matches the production code)
	combined := authn.NewMultiKeychain(artifactKC, userKC)

	// Test 1: ghcr.io should resolve to artifact credentials
	t.Run("artifact registry resolves", func(t *testing.T) {
		reg, _ := name.NewRegistry("ghcr.io")
		auth, err := combined.Resolve(reg)
		if err != nil {
			t.Fatal(err)
		}
		if auth == authn.Anonymous {
			t.Fatal("expected artifact creds for ghcr.io, got Anonymous")
		}
		got, _ := auth.Authorization()
		if got.Username != "artifact-user" {
			t.Errorf("ghcr.io: got user=%q, want artifact-user", got.Username)
		}
	})

	// Test 2: gcr.io should resolve to user (kaniko) credentials
	// This is the critical test — with the old os.Setenv approach, this
	// would fail because DOCKER_CONFIG would point only to the artifact dir.
	t.Run("user registry resolves", func(t *testing.T) {
		reg, _ := name.NewRegistry("gcr.io")
		auth, err := combined.Resolve(reg)
		if err != nil {
			t.Fatal(err)
		}
		if auth == authn.Anonymous {
			t.Fatal("expected kaniko creds for gcr.io, got Anonymous — " +
				"this is the bug: DOCKER_CONFIG override hides user creds")
		}
		got, _ := auth.Authorization()
		if got.Username != "kaniko-user" {
			t.Errorf("gcr.io: got user=%q, want kaniko-user", got.Username)
		}
	})

	// Test 3: unknown registry should be Anonymous
	t.Run("unknown registry is anonymous", func(t *testing.T) {
		reg, _ := name.NewRegistry("quay.io")
		auth, err := combined.Resolve(reg)
		if err != nil {
			t.Fatal(err)
		}
		if auth != authn.Anonymous {
			t.Error("expected Anonymous for quay.io")
		}
	})

	// Test 4: DOCKER_CONFIG env var must NOT have been mutated
	t.Run("DOCKER_CONFIG not mutated", func(t *testing.T) {
		val := os.Getenv("DOCKER_CONFIG")
		if val == artifactDir {
			t.Errorf("DOCKER_CONFIG was set to artifact dir %q — "+
				"this would break kaniko/ko/buildah", artifactDir)
		}
	})
}
