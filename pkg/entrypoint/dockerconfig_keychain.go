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
	"fmt"
	"path/filepath"

	"github.com/docker/cli/cli/config"
	"github.com/docker/cli/cli/config/configfile"
	"github.com/docker/cli/cli/config/types"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
)

// configFileKeychain implements authn.Keychain by reading credentials from a
// specific Docker config file. Unlike authn.DefaultKeychain it never consults
// DOCKER_CONFIG or $HOME/.docker, so it can be composed with
// authn.NewMultiKeychain without side effects on the process environment.
type configFileKeychain struct {
	cf *configfile.ConfigFile
}

// NewKeychainFromDockerConfig loads the Docker config JSON at configPath and
// returns a Keychain that resolves credentials from it. The returned Keychain
// is safe to use alongside authn.DefaultKeychain via authn.NewMultiKeychain
// without mutating environment variables.
func NewKeychainFromDockerConfig(configPath string) (authn.Keychain, error) {
	cf, err := config.Load(filepath.Dir(configPath))
	if err != nil {
		return nil, fmt.Errorf("loading docker config from %s: %w", configPath, err)
	}
	return &configFileKeychain{cf: cf}, nil
}

func (k *configFileKeychain) Resolve(target authn.Resource) (authn.Authenticator, error) {
	var cfg, empty types.AuthConfig
	var err error
	for _, key := range []string{
		target.String(),
		target.RegistryStr(),
	} {
		if key == name.DefaultRegistry {
			key = authn.DefaultAuthKey
		}
		cfg, err = k.cf.GetAuthConfig(key)
		if err != nil {
			return nil, err
		}
		cfg.ServerAddress = ""
		if cfg != empty {
			break
		}
	}
	if cfg == empty {
		return authn.Anonymous, nil
	}
	return authn.FromConfig(authn.AuthConfig{
		Username:      cfg.Username,
		Password:      cfg.Password,
		Auth:          cfg.Auth,
		IdentityToken: cfg.IdentityToken,
		RegistryToken: cfg.RegistryToken,
	}), nil
}
