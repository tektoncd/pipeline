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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/tektoncd/pipeline/pkg/apis/config"
	"github.com/tektoncd/pipeline/pkg/apis/pipeline/pod"
	test "github.com/tektoncd/pipeline/pkg/reconciler/testing"
	"github.com/tektoncd/pipeline/test/diff"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func TestNewDefaultsFromConfigMap(t *testing.T) {
	type testCase struct {
		expectedConfig *config.Defaults
		expectedError  bool
		fileName       string
	}

	testCases := []testCase{
		{
			expectedConfig: &config.Defaults{
				DefaultTimeoutMinutes:              50,
				DefaultServiceAccount:              "tekton",
				DefaultManagedByLabelValue:         "something-else",
				DefaultMaxMatrixCombinationsCount:  256,
				DefaultResolverType:                "git",
				DefaultImagePullBackOffTimeout:     time.Duration(5) * time.Second,
				DefaultCreateContainerErrorTimeout: 0,
				DefaultMaximumResolutionTimeout:    1 * time.Minute,
				DefaultSidecarLogPollingInterval:   100 * time.Millisecond,
				DefaultStepRefConcurrencyLimit:     5,
			},
			fileName: config.GetDefaultsConfigName(),
		},
		{
			expectedConfig: &config.Defaults{
				DefaultTimeoutMinutes:      50,
				DefaultServiceAccount:      "tekton",
				DefaultManagedByLabelValue: config.DefaultManagedByLabelValue,
				DefaultPodTemplate: &pod.Template{
					NodeSelector: map[string]string{
						"label": "value1",
					},
				},
				DefaultAAPodTemplate: &pod.AffinityAssistantTemplate{
					NodeSelector: map[string]string{
						"label": "value2",
					},
				},
				DefaultMaxMatrixCombinationsCount:  256,
				DefaultImagePullBackOffTimeout:     0,
				DefaultCreateContainerErrorTimeout: 0,
				DefaultMaximumResolutionTimeout:    1 * time.Minute,
				DefaultSidecarLogPollingInterval:   100 * time.Millisecond,
				DefaultStepRefConcurrencyLimit:     5,
			},
			fileName: "config-defaults-with-pod-template",
		},
		{
			expectedError: true,
			fileName:      "config-defaults-timeout-err",
		}, {
			expectedError: true,
			fileName:      "config-defaults-imagepullbackoff-timeout-err",
		},
		// Previously the yaml package did not support UnmarshalStrict, though
		// it's supported now however it may introduce incompatibility, so we decide
		// to keep the old behavior for now.
		{
			expectedError: false,
			fileName:      "config-defaults-pod-template-err",
			expectedConfig: &config.Defaults{
				DefaultTimeoutMinutes:              50,
				DefaultServiceAccount:              "tekton",
				DefaultManagedByLabelValue:         config.DefaultManagedByLabelValue,
				DefaultPodTemplate:                 &pod.Template{},
				DefaultMaxMatrixCombinationsCount:  256,
				DefaultImagePullBackOffTimeout:     0,
				DefaultCreateContainerErrorTimeout: 0,
				DefaultMaximumResolutionTimeout:    1 * time.Minute,
				DefaultSidecarLogPollingInterval:   100 * time.Millisecond,
				DefaultStepRefConcurrencyLimit:     5,
			},
		},
		{
			expectedError: false,
			fileName:      "config-defaults-aa-pod-template-err",
			expectedConfig: &config.Defaults{
				DefaultTimeoutMinutes:              50,
				DefaultServiceAccount:              "tekton",
				DefaultManagedByLabelValue:         config.DefaultManagedByLabelValue,
				DefaultAAPodTemplate:               &pod.AffinityAssistantTemplate{},
				DefaultMaxMatrixCombinationsCount:  256,
				DefaultImagePullBackOffTimeout:     0,
				DefaultCreateContainerErrorTimeout: 0,
				DefaultMaximumResolutionTimeout:    1 * time.Minute,
				DefaultSidecarLogPollingInterval:   100 * time.Millisecond,
				DefaultStepRefConcurrencyLimit:     5,
			},
		},
		{
			expectedError: true,
			fileName:      "config-defaults-matrix-err",
		},
		{
			expectedError: false,
			fileName:      "config-defaults-matrix",
			expectedConfig: &config.Defaults{
				DefaultMaxMatrixCombinationsCount:  1024,
				DefaultTimeoutMinutes:              60,
				DefaultServiceAccount:              "default",
				DefaultManagedByLabelValue:         config.DefaultManagedByLabelValue,
				DefaultImagePullBackOffTimeout:     0,
				DefaultCreateContainerErrorTimeout: 0,
				DefaultMaximumResolutionTimeout:    1 * time.Minute,
				DefaultSidecarLogPollingInterval:   100 * time.Millisecond,
				DefaultStepRefConcurrencyLimit:     5,
			},
		},
		{
			expectedError: false,
			fileName:      "config-defaults-forbidden-env",
			expectedConfig: &config.Defaults{
				DefaultTimeoutMinutes:              50,
				DefaultServiceAccount:              "tekton",
				DefaultMaxMatrixCombinationsCount:  256,
				DefaultManagedByLabelValue:         "tekton-pipelines",
				DefaultForbiddenEnv:                []string{"TEKTON_POWER_MODE", "TEST_ENV", "TEST_TEKTON"},
				DefaultImagePullBackOffTimeout:     time.Duration(15) * time.Second,
				DefaultCreateContainerErrorTimeout: 0,
				DefaultMaximumResolutionTimeout:    1 * time.Minute,
				DefaultSidecarLogPollingInterval:   100 * time.Millisecond,
				DefaultStepRefConcurrencyLimit:     5,
			},
		},
		{
			expectedError: false,
			fileName:      "config-defaults-container-resource-requirements-empty",
			expectedConfig: &config.Defaults{
				DefaultTimeoutMinutes:                60,
				DefaultServiceAccount:                "default",
				DefaultManagedByLabelValue:           "tekton-pipelines",
				DefaultMaxMatrixCombinationsCount:    256,
				DefaultContainerResourceRequirements: map[string]corev1.ResourceRequirements{},
				DefaultImagePullBackOffTimeout:       0,
				DefaultCreateContainerErrorTimeout:   0,
				DefaultMaximumResolutionTimeout:      1 * time.Minute,
				DefaultSidecarLogPollingInterval:     100 * time.Millisecond,
				DefaultStepRefConcurrencyLimit:       5,
			},
		},
		{
			expectedError: true,
			fileName:      "config-defaults-container-resource-requirements-error",
		},
		{
			expectedError: false,
			fileName:      "config-defaults-container-resource-requirements-with-values",
			expectedConfig: &config.Defaults{
				DefaultTimeoutMinutes:              60,
				DefaultServiceAccount:              "default",
				DefaultManagedByLabelValue:         "tekton-pipelines",
				DefaultMaxMatrixCombinationsCount:  256,
				DefaultImagePullBackOffTimeout:     0,
				DefaultCreateContainerErrorTimeout: 0,
				DefaultMaximumResolutionTimeout:    1 * time.Minute,
				DefaultSidecarLogPollingInterval:   100 * time.Millisecond,
				DefaultContainerResourceRequirements: map[string]corev1.ResourceRequirements{
					config.ResourceRequirementDefaultContainerKey: {
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("64Mi"),
							corev1.ResourceCPU:    resource.MustParse("250m"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("128Mi"),
							corev1.ResourceCPU:    resource.MustParse("500m"),
						},
					},
					"prepare": {
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("128Mi"),
							corev1.ResourceCPU:    resource.MustParse("500m"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("256Mi"),
							corev1.ResourceCPU:    resource.MustParse("1"),
						},
					},
					"prefix-scripts": {
						Requests: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("512Mi"),
							corev1.ResourceCPU:    resource.MustParse("1010m"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceMemory: resource.MustParse("1Gi"),
							corev1.ResourceCPU:    resource.MustParse("2500m"),
						},
					},
					"test": {},
				},
				DefaultStepRefConcurrencyLimit: 5,
			},
		},
		{
			expectedError: true,
			fileName:      "config-defaults-step-ref-concurrency-limit-err",
		},
		{
			expectedError: false,
			fileName:      "config-defaults-step-ref-concurrency-limit",
			expectedConfig: &config.Defaults{
				DefaultStepRefConcurrencyLimit:     10,
				DefaultTimeoutMinutes:              60,
				DefaultServiceAccount:              "default",
				DefaultManagedByLabelValue:         config.DefaultManagedByLabelValue,
				DefaultMaxMatrixCombinationsCount:  256,
				DefaultImagePullBackOffTimeout:     0,
				DefaultCreateContainerErrorTimeout: 0,
				DefaultMaximumResolutionTimeout:    1 * time.Minute,
				DefaultSidecarLogPollingInterval:   100 * time.Millisecond,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.fileName, func(t *testing.T) {
			if tc.expectedError {
				verifyConfigFileWithExpectedError(t, tc.fileName)
			} else {
				verifyConfigFileWithExpectedConfig(t, tc.fileName, tc.expectedConfig)
			}
		})
	}
}

func TestNewDefaultsFromMapValidatesTimeoutAndWorkspace(t *testing.T) {
	maxTimeout := int64((1<<63 - 1) / time.Minute)
	tests := []struct {
		name    string
		data    map[string]string
		wantErr bool
	}{
		{name: "zero timeout", data: map[string]string{"default-timeout-minutes": "0"}},
		{name: "maximum timeout", data: map[string]string{"default-timeout-minutes": strconv.FormatInt(maxTimeout, 10)}},
		{name: "negative timeout", data: map[string]string{"default-timeout-minutes": "-1"}, wantErr: true},
		{name: "overflowing timeout", data: map[string]string{"default-timeout-minutes": strconv.FormatInt(maxTimeout+1, 10)}, wantErr: true},
		{name: "empty workspace", data: map[string]string{"default-task-run-workspace-binding": ""}},
		{name: "emptyDir workspace", data: map[string]string{"default-task-run-workspace-binding": "emptyDir: {}"}},
		{name: "claim template workspace", data: map[string]string{"default-task-run-workspace-binding": "volumeClaimTemplate:\n  spec:\n    accessModes: [ReadWriteOnce]"}},
		{name: "unknown workspace field", data: map[string]string{"default-task-run-workspace-binding": "emptyDir: {}\nunknown: ignored"}},
		{name: "malformed workspace", data: map[string]string{"default-task-run-workspace-binding": "["}, wantErr: true},
		{name: "workspace scalar", data: map[string]string{"default-task-run-workspace-binding": "emptyDir == {}"}, wantErr: true},
		{name: "invalid workspace field type", data: map[string]string{"default-task-run-workspace-binding": "emptyDir: []"}, wantErr: true},
		{name: "invalid workspace subpath type", data: map[string]string{"default-task-run-workspace-binding": "subPath: []"}, wantErr: true},
		{name: "invalid claim template type", data: map[string]string{"default-task-run-workspace-binding": "volumeClaimTemplate: []"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := config.NewDefaultsFromMap(tt.data)
			if tt.wantErr {
				if err == nil || got != nil {
					t.Fatalf("NewDefaultsFromMap() = %#v, %v, want nil config and error", got, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := config.DefaultConfig.DeepCopy()
			if timeout, ok := tt.data["default-timeout-minutes"]; ok {
				value, err := strconv.Atoi(timeout)
				if err != nil {
					t.Fatal(err)
				}
				want.DefaultTimeoutMinutes = value
			}
			want.DefaultTaskRunWorkspaceBinding = tt.data["default-task-run-workspace-binding"]
			if d := cmp.Diff(want, got); d != "" {
				t.Errorf("config mismatch (-want +got):\n%s", d)
			}
		})
	}
}

func TestNewDefaultsFromEmptyConfigMap(t *testing.T) {
	DefaultsConfigEmptyName := "config-defaults-empty"
	expectedConfig := &config.Defaults{
		DefaultTimeoutMinutes:              60,
		DefaultManagedByLabelValue:         "tekton-pipelines",
		DefaultServiceAccount:              "default",
		DefaultMaxMatrixCombinationsCount:  256,
		DefaultImagePullBackOffTimeout:     0,
		DefaultCreateContainerErrorTimeout: 0,
		DefaultMaximumResolutionTimeout:    1 * time.Minute,
		DefaultSidecarLogPollingInterval:   100 * time.Millisecond,
		DefaultStepRefConcurrencyLimit:     5,
	}
	verifyConfigFileWithExpectedConfig(t, DefaultsConfigEmptyName, expectedConfig)
}

func TestEquals(t *testing.T) {
	testCases := []struct {
		name     string
		left     *config.Defaults
		right    *config.Defaults
		expected bool
	}{
		{
			name:     "left and right nil",
			left:     nil,
			right:    nil,
			expected: true,
		},
		{
			name:     "left nil",
			left:     nil,
			right:    &config.Defaults{},
			expected: false,
		},
		{
			name:     "right nil",
			left:     &config.Defaults{},
			right:    nil,
			expected: false,
		},
		{
			name:     "right and right default",
			left:     &config.Defaults{},
			right:    &config.Defaults{},
			expected: true,
		},
		{
			name: "different default timeout",
			left: &config.Defaults{
				DefaultTimeoutMinutes: 10,
			},
			right: &config.Defaults{
				DefaultTimeoutMinutes: 20,
			},
			expected: false,
		},
		{
			name: "same default timeout",
			left: &config.Defaults{
				DefaultTimeoutMinutes: 20,
			},
			right: &config.Defaults{
				DefaultTimeoutMinutes: 20,
			},
			expected: true,
		},
		{
			name: "different default pod template",
			left: &config.Defaults{
				DefaultPodTemplate: &pod.Template{
					NodeSelector: map[string]string{
						"label": "value",
					},
				},
			},
			right: &config.Defaults{
				DefaultPodTemplate: &pod.Template{
					NodeSelector: map[string]string{
						"label2": "value",
					},
				},
			},
			expected: false,
		},
		{
			name: "same default pod template",
			left: &config.Defaults{
				DefaultPodTemplate: &pod.Template{
					NodeSelector: map[string]string{
						"label": "value",
					},
				},
			},
			right: &config.Defaults{
				DefaultPodTemplate: &pod.Template{
					NodeSelector: map[string]string{
						"label": "value",
					},
				},
			},
			expected: true,
		},
		{
			name: "different default affinity assistant pod template",
			left: &config.Defaults{
				DefaultAAPodTemplate: &pod.AffinityAssistantTemplate{
					NodeSelector: map[string]string{
						"label": "value",
					},
				},
			},
			right: &config.Defaults{
				DefaultAAPodTemplate: &pod.AffinityAssistantTemplate{
					NodeSelector: map[string]string{
						"label": "value",
					},
				},
			},
			expected: true,
		},
		{
			name: "different default workspace",
			left: &config.Defaults{
				DefaultTaskRunWorkspaceBinding: "emptyDir: {}",
			},
			right: &config.Defaults{
				DefaultTaskRunWorkspaceBinding: "source",
			},
			expected: false,
		},
		{
			name: "same default workspace",
			left: &config.Defaults{
				DefaultTaskRunWorkspaceBinding: "emptyDir: {}",
			},
			right: &config.Defaults{
				DefaultTaskRunWorkspaceBinding: "emptyDir: {}",
			},
			expected: true,
		},
		{
			name: "different forbidden env",
			left: &config.Defaults{
				DefaultForbiddenEnv: []string{"TEST_ENV", "TEKTON_POWER_MODE"},
			},
			right: &config.Defaults{
				DefaultForbiddenEnv: []string{"TEST_ENV"},
			},
			expected: false,
		},
		{
			name: "same forbidden env",
			left: &config.Defaults{
				DefaultForbiddenEnv: []string{"TEST_ENV", "TEKTON_POWER_MODE"},
			},
			right: &config.Defaults{
				DefaultForbiddenEnv: []string{"TEST_ENV", "TEKTON_POWER_MODE"},
			},
			expected: true,
		}, {
			name: "different default ImagePullBackOff timeout",
			left: &config.Defaults{
				DefaultImagePullBackOffTimeout: 10,
			},
			right: &config.Defaults{
				DefaultImagePullBackOffTimeout: 20,
			},
			expected: false,
		}, {
			name: "same default ImagePullBackOff timeout",
			left: &config.Defaults{
				DefaultImagePullBackOffTimeout: 20,
			},
			right: &config.Defaults{
				DefaultImagePullBackOffTimeout: 20,
			},
			expected: true,
		}, {
			name: "different default CreateContainerError timeout",
			left: &config.Defaults{
				DefaultCreateContainerErrorTimeout: 10,
			},
			right: &config.Defaults{
				DefaultCreateContainerErrorTimeout: 20,
			},
			expected: false,
		}, {
			name: "same default CreateContainerError timeout",
			left: &config.Defaults{
				DefaultCreateContainerErrorTimeout: 20,
			},
			right: &config.Defaults{
				DefaultCreateContainerErrorTimeout: 20,
			},
			expected: true,
		},
		{
			name: "different default maximum resolution timeout",
			left: &config.Defaults{
				DefaultMaximumResolutionTimeout: 10 * time.Minute,
			},
			right: &config.Defaults{
				DefaultMaximumResolutionTimeout: 20 * time.Minute,
			},
			expected: false,
		}, {
			name: "same default maximum resolution timeout",
			left: &config.Defaults{
				DefaultMaximumResolutionTimeout: 10 * time.Minute,
			},
			right: &config.Defaults{
				DefaultMaximumResolutionTimeout: 10 * time.Minute,
			},
			expected: true,
		},
		{
			name: "different default step ref concurrency limit",
			left: &config.Defaults{
				DefaultStepRefConcurrencyLimit: 5,
			},
			right: &config.Defaults{
				DefaultStepRefConcurrencyLimit: 10,
			},
			expected: false,
		}, {
			name: "same default step ref concurrency limit",
			left: &config.Defaults{
				DefaultStepRefConcurrencyLimit: 5,
			},
			right: &config.Defaults{
				DefaultStepRefConcurrencyLimit: 5,
			},
			expected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := tc.left.Equals(tc.right)
			if actual != tc.expected {
				t.Errorf("Comparison failed expected: %t, actual: %t", tc.expected, actual)
			}
		})
	}
}

func TestSidecarLogPollingIntervalParsing(t *testing.T) {
	cases := []struct {
		name     string
		data     map[string]string
		expected time.Duration
		wantErr  bool
	}{
		{
			name:     "valid interval",
			data:     map[string]string{"default-sidecar-log-polling-interval": "42ms"},
			expected: 42 * time.Millisecond,
			wantErr:  false,
		},
		{
			name:     "invalid interval",
			data:     map[string]string{"default-sidecar-log-polling-interval": "notaduration"},
			expected: 0,
			wantErr:  true,
		},
		{
			name:     "not set (default)",
			data:     map[string]string{},
			expected: 100 * time.Millisecond,
			wantErr:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.NewDefaultsFromMap(tc.data)
			if tc.wantErr {
				if err == nil {
					t.Errorf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cfg.DefaultSidecarLogPollingInterval != tc.expected {
				t.Errorf("got %v, want %v", cfg.DefaultSidecarLogPollingInterval, tc.expected)
			}
		})
	}
}

func TestNewDefaultsFromMapValidation(t *testing.T) {
	cases := []struct {
		name    string
		data    map[string]string
		wantErr bool
	}{
		{name: "negative timeout minutes", data: map[string]string{"default-timeout-minutes": "-1"}, wantErr: true},
		{name: "timeout minutes overflowing time.Duration", data: map[string]string{"default-timeout-minutes": "153722868"}, wantErr: true},
		{name: "zero timeout minutes", data: map[string]string{"default-timeout-minutes": "0"}},
		{name: "largest timeout minutes", data: map[string]string{"default-timeout-minutes": "153722867"}},
		{name: "invalid workspace binding", data: map[string]string{"default-task-run-workspace-binding": "emptyDir: {"}, wantErr: true},
		{name: "workspace binding that is not a mapping", data: map[string]string{"default-task-run-workspace-binding": "- emptyDir: {}"}, wantErr: true},
		{name: "valid workspace binding", data: map[string]string{"default-task-run-workspace-binding": "emptyDir: {}"}},
		{name: "workspace binding with a wrongly typed field", data: map[string]string{"default-task-run-workspace-binding": "emptyDir: invalid"}, wantErr: true},
		{name: "workspace binding with a wrongly typed nested field", data: map[string]string{"default-task-run-workspace-binding": "persistentVolumeClaim:\n  claimName: [a]"}, wantErr: true},
		{name: "valid persistent volume claim workspace binding", data: map[string]string{"default-task-run-workspace-binding": "persistentVolumeClaim:\n  claimName: my-pvc\nsubPath: data"}},
		{name: "empty workspace binding", data: map[string]string{"default-task-run-workspace-binding": ""}},
		{name: "negative step ref concurrency limit", data: map[string]string{"default-step-ref-concurrency-limit": "-1"}, wantErr: true},
		{name: "zero step ref concurrency limit", data: map[string]string{"default-step-ref-concurrency-limit": "0"}, wantErr: true},
		{name: "negative max matrix combinations count", data: map[string]string{"default-max-matrix-combinations-count": "-1"}, wantErr: true},
		{name: "zero max matrix combinations count", data: map[string]string{"default-max-matrix-combinations-count": "0"}},
		{name: "negative imagepullbackoff timeout", data: map[string]string{"default-imagepullbackoff-timeout": "-5m"}, wantErr: true},
		{name: "zero imagepullbackoff timeout", data: map[string]string{"default-imagepullbackoff-timeout": "0"}},
		{name: "negative create container error timeout", data: map[string]string{"default-create-container-error-timeout": "-5m"}, wantErr: true},
		{name: "zero create container error timeout", data: map[string]string{"default-create-container-error-timeout": "0"}},
		{name: "negative maximum resolution timeout", data: map[string]string{"default-maximum-resolution-timeout": "-1m"}, wantErr: true},
		{name: "zero maximum resolution timeout", data: map[string]string{"default-maximum-resolution-timeout": "0"}, wantErr: true},
		{name: "negative sidecar log polling interval", data: map[string]string{"default-sidecar-log-polling-interval": "-100ms"}, wantErr: true},
		{name: "zero sidecar log polling interval", data: map[string]string{"default-sidecar-log-polling-interval": "0"}},
		{name: "invalid managed-by label value", data: map[string]string{"default-managed-by-label-value": "not a label!"}, wantErr: true},
		{name: "empty managed-by label value", data: map[string]string{"default-managed-by-label-value": ""}},
		{name: "invalid cloud events sink", data: map[string]string{"default-cloud-events-sink": "http://[::1"}, wantErr: true},
		{name: "valid cloud events sink", data: map[string]string{"default-cloud-events-sink": "http://sink.example.com:8080/events"}},
		{name: "empty cloud events sink", data: map[string]string{"default-cloud-events-sink": ""}},
		{name: "invalid pod template", data: map[string]string{"default-pod-template": "nodeSelector: [a]"}, wantErr: true},
		{name: "invalid affinity assistant pod template", data: map[string]string{"default-affinity-assistant-pod-template": "nodeSelector: [a]"}, wantErr: true},
		{name: "invalid container resource requirements", data: map[string]string{"default-container-resource-requirements": "default: [a]"}, wantErr: true},
		{name: "unparseable maximum resolution timeout", data: map[string]string{"default-maximum-resolution-timeout": "abc"}, wantErr: true},
		{name: "unparseable sidecar log polling interval", data: map[string]string{"default-sidecar-log-polling-interval": "abc"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.NewDefaultsFromMap(tc.data)
			if tc.wantErr && err == nil {
				t.Errorf("expected error for %v, got nil", tc.data)
			}
			if tc.wantErr && err != nil {
				for key := range tc.data {
					if !strings.Contains(err.Error(), key) {
						t.Errorf("expected error to name %q, got: %v", key, err)
					}
				}
			}
			if !tc.wantErr && err != nil {
				t.Errorf("unexpected error for %v: %v", tc.data, err)
			}
		})
	}
}

func verifyConfigFileWithExpectedConfig(t *testing.T, fileName string, expectedConfig *config.Defaults) {
	t.Helper()
	cm := test.ConfigMapFromTestFile(t, fileName)
	if Defaults, err := config.NewDefaultsFromConfigMap(cm); err == nil {
		if d := cmp.Diff(expectedConfig, Defaults); d != "" {
			t.Errorf("Diff:\n%s", diff.PrintWantGot(d))
		}
	} else {
		t.Errorf("NewDefaultsFromConfigMap(actual) = %v", err)
	}
}

func verifyConfigFileWithExpectedError(t *testing.T, fileName string) {
	t.Helper()
	cm := test.ConfigMapFromTestFile(t, fileName)
	if _, err := config.NewDefaultsFromConfigMap(cm); err == nil {
		t.Errorf("NewDefaultsFromConfigMap(actual) was expected to return an error")
	}
}
