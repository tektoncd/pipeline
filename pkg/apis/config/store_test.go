/*
Copyright 2019 The Tekton Authors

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

package config_test

import (
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/tektoncd/pipeline/pkg/apis/config"
	test "github.com/tektoncd/pipeline/pkg/reconciler/testing"
	"github.com/tektoncd/pipeline/test/diff"
	logtesting "knative.dev/pkg/logging/testing"
)

func TestStoreLoadWithContext(t *testing.T) {
	defaultConfig := test.ConfigMapFromTestFile(t, "config-defaults")
	featuresConfig := test.ConfigMapFromTestFile(t, "feature-flags-all-flags-set")
	metricsConfig := test.ConfigMapFromTestFile(t, "config-observability")
	spireConfig := test.ConfigMapFromTestFile(t, "config-spire")
	eventsConfig := test.ConfigMapFromTestFile(t, "config-events")
	tracingConfig := test.ConfigMapFromTestFile(t, "config-tracing")
	waitExponentialBackoffConfig := test.ConfigMapFromTestFile(t, "config-wait-exponential-backoff")
	artifactStorageConfig := test.ConfigMapFromTestFile(t, "config-artifact-storage")

	expectedDefaults, _ := config.NewDefaultsFromConfigMap(defaultConfig)
	expectedFeatures, _ := config.NewFeatureFlagsFromConfigMap(featuresConfig)
	metrics, _ := config.NewMetricsFromConfigMap(metricsConfig)
	expectedSpireConfig, _ := config.NewSpireConfigFromConfigMap(spireConfig)
	expectedEventsConfig, _ := config.NewEventsFromConfigMap(eventsConfig)
	expectedTracingConfig, _ := config.NewTracingFromConfigMap(tracingConfig)
	expectedWaitExponentialBackoffConfig, _ := config.NewWaitExponentialBackoffFromConfigMap(waitExponentialBackoffConfig)
	expectedArtifactStorageConfig, _ := config.NewArtifactStorageFromConfigMap(artifactStorageConfig)

	expected := &config.Config{
		Defaults:               expectedDefaults,
		FeatureFlags:           expectedFeatures,
		Metrics:                metrics,
		SpireConfig:            expectedSpireConfig,
		Events:                 expectedEventsConfig,
		Tracing:                expectedTracingConfig,
		WaitExponentialBackoff: expectedWaitExponentialBackoffConfig,
		ArtifactStorage:        expectedArtifactStorageConfig,
	}

	store := config.NewStore(logtesting.TestLogger(t))
	store.OnConfigChanged(defaultConfig)
	store.OnConfigChanged(featuresConfig)
	store.OnConfigChanged(metricsConfig)
	store.OnConfigChanged(spireConfig)
	store.OnConfigChanged(eventsConfig)
	store.OnConfigChanged(tracingConfig)
	store.OnConfigChanged(waitExponentialBackoffConfig)
	store.OnConfigChanged(artifactStorageConfig)

	cfg := config.FromContext(store.ToContext(t.Context()))

	if d := cmp.Diff(expected, cfg); d != "" {
		t.Errorf("Unexpected config %s", diff.PrintWantGot(d))
	}
}

func TestStoreLoadWithContext_Empty(t *testing.T) {
	want := &config.Config{
		Defaults:               config.DefaultConfig.DeepCopy(),
		FeatureFlags:           config.DefaultFeatureFlags.DeepCopy(),
		Metrics:                config.DefaultMetrics.DeepCopy(),
		SpireConfig:            config.DefaultSpire.DeepCopy(),
		Events:                 config.DefaultEvents.DeepCopy(),
		Tracing:                config.DefaultTracing.DeepCopy(),
		WaitExponentialBackoff: config.DefaultWaitExponentialBackoff.DeepCopy(),
		ArtifactStorage: &config.ArtifactStorage{
			Backend:            config.DefaultBackend,
			InlineThreshold:    config.DefaultInlineThreshold,
			OCIAttachReferrers: true,
			OCITagPattern:      config.DefaultTagPattern,
		},
	}

	store := config.NewStore(logtesting.TestLogger(t))

	got := config.FromContext(store.ToContext(t.Context()))

	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("Unexpected config %s", diff.PrintWantGot(d))
	}
}

func TestStoreKeepsDefaultsOnInvalidTimeoutOrWorkspaceUpdate(t *testing.T) {
	for key, value := range map[string]string{
		"default-timeout-minutes":            "-1",
		"default-task-run-workspace-binding": "[",
	} {
		t.Run(key, func(t *testing.T) {
			valid := test.ConfigMapFromTestFile(t, "config-defaults")
			store := config.NewStore(logtesting.TestLogger(t))
			store.OnConfigChanged(valid)
			want := store.Load().Defaults.DeepCopy()
			invalid := valid.DeepCopy()
			invalid.Data[key] = value

			store.OnConfigChanged(invalid)

			if d := cmp.Diff(want, store.Load().Defaults); d != "" {
				t.Errorf("invalid update changed defaults (-want +got):\n%s", d)
			}
		})
	}
}

func TestConfigDeepCopy(t *testing.T) {
	if got := (*config.Config)(nil).DeepCopy(); got != nil {
		t.Fatalf("nil.DeepCopy() = %#v, want nil", got)
	}
	if d := cmp.Diff(&config.Config{}, (&config.Config{}).DeepCopy()); d != "" {
		t.Errorf("empty DeepCopy() mismatch (-want +got):\n%s", d)
	}

	original := config.FromContextOrDefaults(t.Context())
	got := original.DeepCopy()
	if d := cmp.Diff(original, got); d != "" {
		t.Errorf("DeepCopy() mismatch (-want +got):\n%s", d)
	}
	if original.Defaults == got.Defaults ||
		original.FeatureFlags == got.FeatureFlags ||
		original.Metrics == got.Metrics ||
		original.SpireConfig == got.SpireConfig ||
		original.Events == got.Events ||
		original.Tracing == got.Tracing ||
		original.WaitExponentialBackoff == got.WaitExponentialBackoff ||
		original.ArtifactStorage == got.ArtifactStorage {
		t.Error("DeepCopy() retained a nested config pointer")
	}
}
