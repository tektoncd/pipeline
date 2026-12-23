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
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/oras-project/oras-go/v3/registry/remote/credentials"
	"github.com/tektoncd/pipeline/pkg/artifactstorage"
)

func credentialEnvironment(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, name := range []string{"DOCKER_CONFIG", "REGISTRY_AUTH_FILE", "XDG_RUNTIME_DIR", "XDG_CONFIG_HOME"} {
		t.Setenv(name, "")
	}
	return home
}

func writeCredentialFile(t *testing.T, path, host, user string) {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"auths": map[string]any{
			host: map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(user + ":password"))},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeCredentialData(t, path, data)
}

func writeCredentialData(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func lookupCredential(t *testing.T, explicit, host string) (credentials.Credential, error) {
	t.Helper()
	store, err := buildCredentialStore(explicit)
	if err != nil {
		return credentials.EmptyCredential, err
	}
	return store.Get(context.Background(), host)
}

func TestCredentialStorePrecedence(t *testing.T) {
	home := credentialEnvironment(t)
	defaultPath := filepath.Join(home, ".docker", "config.json")
	explicit := filepath.Join(t.TempDir(), "config.json")
	writeCredentialFile(t, defaultPath, "registry.example", "default")
	writeCredentialFile(t, explicit, "registry.example", "explicit")

	got, err := lookupCredential(t, explicit, "registry.example")
	if err != nil || got.Username != "explicit" {
		t.Fatalf("explicit credential = %+v, error = %v", got, err)
	}
	writeCredentialFile(t, explicit, "other.example", "other")
	got, err = lookupCredential(t, explicit, "registry.example")
	if err != nil || got.Username != "default" {
		t.Fatalf("fallback credential = %+v, error = %v", got, err)
	}

	dockerDir := t.TempDir()
	writeCredentialFile(t, filepath.Join(dockerDir, "config.json"), "registry.example", "docker-config")
	t.Setenv("DOCKER_CONFIG", dockerDir)
	got, err = lookupCredential(t, "", "registry.example")
	if err != nil || got.Username != "docker-config" {
		t.Fatalf("DOCKER_CONFIG credential = %+v, error = %v", got, err)
	}
}

func TestCredentialStorePodmanFallback(t *testing.T) {
	home := credentialEnvironment(t)
	registryPath := filepath.Join(t.TempDir(), "registry-auth.json")
	runtimeDir := t.TempDir()
	configDir := t.TempDir()
	writeCredentialFile(t, registryPath, "registry.example", "registry-file")
	writeCredentialFile(t, filepath.Join(runtimeDir, "containers", "auth.json"), "registry.example", "runtime")
	writeCredentialFile(t, filepath.Join(configDir, "containers", "auth.json"), "registry.example", "config")
	writeCredentialFile(t, filepath.Join(home, ".config", "containers", "auth.json"), "registry.example", "home")
	for _, tc := range []struct {
		name, expected, registryFile, runtime, config string
	}{
		{name: "registry auth file", expected: "registry-file", registryFile: registryPath, runtime: runtimeDir, config: configDir},
		{name: "runtime auth", expected: "runtime", runtime: runtimeDir, config: configDir},
		{name: "config auth", expected: "config", config: configDir},
		{name: "home config auth", expected: "home"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("REGISTRY_AUTH_FILE", tc.registryFile)
			t.Setenv("XDG_RUNTIME_DIR", tc.runtime)
			t.Setenv("XDG_CONFIG_HOME", tc.config)
			got, err := lookupCredential(t, "", "registry.example")
			if err != nil || got.Username != tc.expected {
				t.Fatalf("credential = %+v, error = %v; want %q", got, err, tc.expected)
			}
		})
	}
}

func TestCredentialStoreErrorsAndAnonymous(t *testing.T) {
	home := credentialEnvironment(t)
	defaultPath := filepath.Join(home, ".docker", "config.json")
	explicit := filepath.Join(t.TempDir(), "config.json")
	got, err := lookupCredential(t, "", "registry.example")
	if err != nil || got != credentials.EmptyCredential {
		t.Fatalf("missing config = %+v, error = %v", got, err)
	}

	writeCredentialData(t, defaultPath, []byte("{invalid"))
	if _, err := lookupCredential(t, "", "registry.example"); err == nil {
		t.Error("malformed default config should fail")
	}
	writeCredentialFile(t, explicit, "registry.example", "explicit")
	got, err = lookupCredential(t, explicit, "registry.example")
	if err != nil || got.Username != "explicit" {
		t.Fatalf("explicit credential with invalid default = %+v, error = %v", got, err)
	}
	if _, err := lookupCredential(t, explicit, "other.example"); err == nil {
		t.Error("malformed fallback config should fail")
	}
	writeCredentialData(t, explicit, []byte("{invalid"))
	if _, err := lookupCredential(t, explicit, "registry.example"); err == nil {
		t.Error("malformed explicit config should fail")
	}
}

func TestCredentialStoreExplicitHelper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test credential helper is a shell script")
	}
	home := credentialEnvironment(t)
	binDir := t.TempDir()
	helper := filepath.Join(binDir, "docker-credential-test")
	writeCredentialData(t, helper, []byte("#!/bin/sh\nprintf '%s\\n' '{\"Username\":\"helper\",\"Secret\":\"password\"}'\n"))
	if err := os.Chmod(helper, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	explicit := filepath.Join(t.TempDir(), "config.json")
	writeCredentialData(t, explicit, []byte(`{"credHelpers":{"registry.example":"test"}}`))
	writeCredentialFile(t, filepath.Join(home, ".docker", "config.json"), "registry.example", "default")
	got, err := lookupCredential(t, explicit, "registry.example")
	if err != nil || got.Username != "helper" {
		t.Fatalf("helper credential = %+v, error = %v", got, err)
	}
	writeCredentialData(t, explicit, []byte(`{"credsStore":"missing"}`))
	if _, err := lookupCredential(t, explicit, "registry.example"); err == nil {
		t.Error("missing configured helper should fail instead of using the default credentials")
	}
}

func TestCredentialStoreEmptyExplicitDoesNotDetectHelper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test credential helpers are shell scripts")
	}
	home := credentialEnvironment(t)
	binDir := t.TempDir()
	for _, name := range []string{"pass", "secretservice", "osxkeychain"} {
		path := filepath.Join(binDir, "docker-credential-"+name)
		writeCredentialData(t, path, []byte("#!/bin/sh\nexit 1\n"))
		if err := os.Chmod(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir)
	explicit := filepath.Join(t.TempDir(), "config.json")
	writeCredentialData(t, explicit, []byte(`{}`))
	writeCredentialFile(t, filepath.Join(home, ".docker", "config.json"), "registry.example", "default")
	got, err := lookupCredential(t, explicit, "registry.example")
	if err != nil || got.Username != "default" {
		t.Fatalf("fallback credential = %+v, error = %v", got, err)
	}
}

func TestProviderAuthenticatesWithDefaultDockerConfig(t *testing.T) {
	home := credentialEnvironment(t)
	handler := registry.New()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		if !ok || user != "user" || password != "password" {
			w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	writeCredentialFile(t, filepath.Join(home, ".docker", "config.json"), host, "user")

	provider, err := buildProvider("oci", true, "")
	if err != nil {
		t.Fatal(err)
	}
	ref, err := provider.Store(context.Background(), artifactstorage.StoreOptions{
		ArtifactName: "test",
		Repository:   host + "/artifacts/test",
	}, strings.NewReader("content"))
	if err != nil {
		t.Fatal(err)
	}
	reader, err := provider.Fetch(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil || string(data) != "content" {
		t.Fatalf("fetch = %q, error = %v", data, err)
	}
}
