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

package pod

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/tektoncd/pipeline/pkg/apis/config"
	"github.com/tektoncd/pipeline/pkg/apis/pipeline"
	"github.com/tektoncd/pipeline/pkg/apis/pipeline/pod"
	v1 "github.com/tektoncd/pipeline/pkg/apis/pipeline/v1"
	tknreconciler "github.com/tektoncd/pipeline/pkg/reconciler"
	"github.com/tektoncd/pipeline/pkg/spire"
	"github.com/tektoncd/pipeline/test/diff"
	"github.com/tektoncd/pipeline/test/names"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	"knative.dev/pkg/apis"
	duckv1 "knative.dev/pkg/apis/duck/v1"
	"knative.dev/pkg/kmeta"
	logtesting "knative.dev/pkg/logging/testing"
	"knative.dev/pkg/system"
	_ "knative.dev/pkg/system/testing" // Setup system.Namespace()
)

var (
	images = pipeline.Images{
		EntrypointImage:        "entrypoint-image",
		ShellImage:             "busybox",
		ArtifactTransportImage: "artifact-transport-image",
	}

	ignoreReleaseAnnotation = func(k string, v string) bool {
		return k == ReleaseAnnotation
	}
	featureInjectedSidecar                   = "running-in-environment-with-injected-sidecars"
	featureAwaitSidecarReadiness             = "await-sidecar-readiness"
	featureFlagSetReadyAnnotationOnPodCreate = "enable-ready-annotation-on-pod-create"

	defaultActiveDeadlineSeconds = int64(config.DefaultTimeoutMinutes * 60 * deadlineFactor)

	resourceQuantityCmp = cmp.Comparer(func(x, y resource.Quantity) bool {
		return x.Cmp(y) == 0
	})
	volumeSort      = cmpopts.SortSlices(func(i, j corev1.Volume) bool { return i.Name < j.Name })
	volumeMountSort = cmpopts.SortSlices(func(i, j corev1.VolumeMount) bool { return i.Name < j.Name })
)

const fakeVersion = "a728ce3"

func init() {
	os.Setenv("KO_DATA_PATH", "./testdata/")
}

func TestPodBuild(t *testing.T) {
	secretsVolume := corev1.Volume{
		Name:         "tekton-creds-8e736f4e",
		VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "multi-creds"}},
	}
	runtimeClassName := "gvisor"
	automountServiceAccountToken := false
	dnsPolicy := corev1.DNSNone
	enableServiceLinks := false
	priorityClassName := "system-cluster-critical"
	hostUsers := false
	taskRunName := "taskrun-name"

	for _, c := range []struct {
		desc            string
		trs             v1.TaskRunSpec
		trAnnotation    map[string]string
		trStatus        v1.TaskRunStatus
		trName          string
		ts              v1.TaskSpec
		configDefaults  map[string]string
		featureFlags    map[string]string
		want            *corev1.PodSpec
		wantAnnotations map[string]string
		wantPodName     string
	}{
		{
			desc: "simple",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}, runMount(0, false), binROMount}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}, runVolume(0)),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "simple with breakpoint onFailure enabled, alpha api fields disabled",
			trs: v1.TaskRunSpec{
				Debug: &v1.TaskRunDebug{
					Breakpoints: &v1.TaskBreakpoints{
						OnFailure: "enabled",
					},
				},
			},
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "simple with running-in-environment-with-injected-sidecar set to false",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			featureFlags: map[string]string{
				featureInjectedSidecar: "false",
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
			wantAnnotations: map[string]string{
				readyAnnotation: readyAnnotationValue,
			},
		},
		{
			desc: "with service account",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			trs: v1.TaskRunSpec{
				ServiceAccountName: "service-account",
			},
			want: &corev1.PodSpec{
				ServiceAccountName: "service-account",
				RestartPolicy:      corev1.RestartPolicyNever,
				InitContainers:     []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-basic-docker=multi-creds=https://docker.io",
						"-basic-docker=multi-creds=https://us.gcr.io",
						"-basic-git=multi-creds=github.com",
						"-basic-git=multi-creds=gitlab.com",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, append(append([]corev1.VolumeMount{}, implicitVolumeMounts...), corev1.VolumeMount{
						Name:      "tekton-creds-8e736f4e",
						MountPath: "/tekton/creds-secrets/multi-creds",
					})...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, secretsVolume, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "with-pod-template",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			trs: v1.TaskRunSpec{
				PodTemplate: &pod.Template{
					SecurityContext: &corev1.PodSecurityContext{
						Sysctls: []corev1.Sysctl{
							{Name: "net.ipv4.tcp_syncookies", Value: "1"},
						},
					},
					RuntimeClassName:             &runtimeClassName,
					AutomountServiceAccountToken: &automountServiceAccountToken,
					DNSPolicy:                    &dnsPolicy,
					DNSConfig: &corev1.PodDNSConfig{
						Nameservers: []string{"8.8.8.8"},
						Searches:    []string{"tekton.local"},
					},
					EnableServiceLinks: &enableServiceLinks,
					PriorityClassName:  &priorityClassName,
				},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{
						binROMount, runMount(0, false),
						downwardMount,
						{Name: "tekton-creds-init-home-0", MountPath: "/tekton/creds"},
					}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				SecurityContext: &corev1.PodSecurityContext{
					Sysctls: []corev1.Sysctl{
						{Name: "net.ipv4.tcp_syncookies", Value: "1"},
					},
				},
				RuntimeClassName:             &runtimeClassName,
				AutomountServiceAccountToken: &automountServiceAccountToken,
				DNSPolicy:                    dnsPolicy,
				DNSConfig: &corev1.PodDNSConfig{
					Nameservers: []string{"8.8.8.8"},
					Searches:    []string{"tekton.local"},
				},
				EnableServiceLinks:    &enableServiceLinks,
				PriorityClassName:     priorityClassName,
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "very long step name",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "a-very-very-long-character-step-name-to-trigger-max-len----and-invalid-characters",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "a-very-very-long-character-step-name-to-trigger-max-len----and-invalid-characters"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-a-very-very-long-character-step-name-to-trigger-max-len", // step name trimmed.
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "step name ends with non alphanumeric",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "ends-with-invalid-%%__$$",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "ends-with-invalid-%%__$$"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-ends-with-invalid", // invalid suffix removed.
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "workingDir in workspace",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:       "name",
					Image:      "image",
					Command:    []string{"cmd"}, // avoid entrypoint lookup.
					WorkingDir: filepath.Join(pipeline.WorkspaceDir, "test"),
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{
					entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */),
					{
						Name:            "working-dir-initializer",
						Image:           images.WorkingDirInitImage,
						Command:         []string{"/ko-app/workingdirinit"},
						Args:            []string{filepath.Join(pipeline.WorkspaceDir, "test")},
						WorkingDir:      pipeline.WorkspaceDir,
						VolumeMounts:    implicitVolumeMounts,
						SecurityContext: SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}.GetSecurityContext(false),
					},
				},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					WorkingDir:             filepath.Join(pipeline.WorkspaceDir, "test"),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "sidecar container",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "primary-name",
					Image:   "primary-image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
				Sidecars: []v1.Sidecar{{
					Name:  "sc-name",
					Image: "sidecar-image",
				}},
			},
			wantAnnotations: map[string]string{},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "primary-name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-primary-name",
					Image:   "primary-image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}, {
					Name:  "sidecar-sc-name",
					Image: "sidecar-image",
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "sidecar container with script",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "primary-name",
					Image:   "primary-image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
				Sidecars: []v1.Sidecar{{
					Name:   "sc-name",
					Image:  "sidecar-image",
					Script: "#!/bin/sh\necho hello from sidecar",
				}},
			},
			wantAnnotations: map[string]string{},
			want: &corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{
					entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "primary-name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */),
					{
						Name:         "place-scripts",
						Image:        "busybox",
						Command:      []string{"sh"},
						VolumeMounts: []corev1.VolumeMount{writeScriptsVolumeMount, binMount},
						Args: []string{"-c", `scriptfile="/tekton/scripts/sidecar-script-0-9l9zj"
touch ${scriptfile} && chmod +x ${scriptfile}
cat > ${scriptfile} << '_EOF_'
IyEvYmluL3NoCmVjaG8gaGVsbG8gZnJvbSBzaWRlY2Fy
_EOF_
/tekton/bin/entrypoint decode-script "${scriptfile}"
`},
						SecurityContext: SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}.GetSecurityContext(false),
					},
				},
				Containers: []corev1.Container{{
					Name:    "step-primary-name",
					Image:   "primary-image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}, {
					Name:         "sidecar-sc-name",
					Image:        "sidecar-image",
					Command:      []string{"/tekton/scripts/sidecar-script-0-9l9zj"},
					VolumeMounts: []corev1.VolumeMount{scriptsVolumeMount},
				}},
				Volumes: append(implicitVolumes, scriptsVolume, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "sidecar container with enable-ready-annotation-on-pod-create",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "primary-name",
					Image:   "primary-image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
				Sidecars: []v1.Sidecar{{
					Name:  "sc-name",
					Image: "sidecar-image",
				}},
			},
			featureFlags: map[string]string{
				featureFlagSetReadyAnnotationOnPodCreate: "true",
			},
			wantAnnotations: map[string]string{}, // no ready annotations on pod create since sidecars are present
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "primary-name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-primary-name",
					Image:   "primary-image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}, {
					Name:  "sidecar-sc-name",
					Image: "sidecar-image",
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "resource request",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
					ComputeResources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("8"),
							corev1.ResourceMemory: resource.MustParse("10Gi"),
						},
					},
				}, {
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
					ComputeResources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("100Gi"),
						},
					},
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{
					{Name: "unnamed-0"},
					{Name: "unnamed-1"},
				}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-unnamed-0",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), runMount(1, true), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("8"),
							corev1.ResourceMemory: resource.MustParse("10Gi"),
						},
					},
					TerminationMessagePath: "/tekton/termination",
				}, {
					Name:    "step-unnamed-1",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/run/0/out",
						"-post_file",
						"/tekton/run/1/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/1/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, true), runMount(1, false), {
						Name:      "tekton-creds-init-home-1",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("1"),
							corev1.ResourceMemory: resource.MustParse("100Gi"),
						},
					},
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), runVolume(1), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}, corev1.Volume{
					Name:         "tekton-creds-init-home-1",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "with stepOverrides",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "step1",
					Image:   "image",
					Command: []string{"cmd"},
					ComputeResources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("8"),
							corev1.ResourceMemory: resource.MustParse("10Gi"),
						},
					},
				}},
			},
			trs: v1.TaskRunSpec{
				StepSpecs: []v1.TaskRunStepSpec{{
					Name: "step1",
					ComputeResources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("6"),
							corev1.ResourceMemory: resource.MustParse("5Gi"),
						},
					},
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{
					{Name: "step1"},
				}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-step1",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("6"),
							corev1.ResourceMemory: resource.MustParse("5Gi"),
						},
					},
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "with stepOverrides and stepTemplate",
			ts: v1.TaskSpec{
				StepTemplate: &v1.StepTemplate{
					ComputeResources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("8"),
							corev1.ResourceMemory: resource.MustParse("10Gi"),
						},
					},
				},
				Steps: []v1.Step{{
					Name:    "step1",
					Image:   "image",
					Command: []string{"cmd"},
				}},
			},
			trs: v1.TaskRunSpec{
				StepSpecs: []v1.TaskRunStepSpec{{
					Name: "step1",
					ComputeResources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("6"),
							corev1.ResourceMemory: resource.MustParse("5Gi"),
						},
					},
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{
					{Name: "step1"},
				}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-step1",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("6"),
							corev1.ResourceMemory: resource.MustParse("5Gi"),
						},
					},
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "with sidecarOverrides",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "primary-name",
					Image:   "primary-image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
				Sidecars: []v1.Sidecar{{
					Name:  "sc-name",
					Image: "sidecar-image",
					ComputeResources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("8"),
							corev1.ResourceMemory: resource.MustParse("10Gi"),
						},
					},
				}},
			},
			trs: v1.TaskRunSpec{
				SidecarSpecs: []v1.TaskRunSidecarSpec{{
					Name: "sc-name",
					ComputeResources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("6"),
							corev1.ResourceMemory: resource.MustParse("5Gi"),
						},
					},
				}},
			},
			wantAnnotations: map[string]string{},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "primary-name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-primary-name",
					Image:   "primary-image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}, {
					Name:  "sidecar-sc-name",
					Image: "sidecar-image",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("6"),
							corev1.ResourceMemory: resource.MustParse("5Gi"),
						},
					},
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "step with script and stepTemplate",
			ts: v1.TaskSpec{
				StepTemplate: &v1.StepTemplate{
					Env:  []corev1.EnvVar{{Name: "FOO", Value: "bar"}},
					Args: []string{"template", "args"},
				},
				Steps: []v1.Step{{
					Name:   "one",
					Image:  "image",
					Script: "#!/bin/sh\necho hello from step one",
				}, {
					Name:         "two",
					Image:        "image",
					VolumeMounts: []corev1.VolumeMount{{Name: "i-have-a-volume-mount"}},
					Script: `#!/usr/bin/env python
print("Hello from Python")`,
				}, {
					Name:    "regular-step",
					Image:   "image",
					Command: []string{"regular", "command"},
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{
					entrypointInitContainer(images.EntrypointImage, []v1.Step{
						{Name: "one"},
						{Name: "two"},
						{Name: "regular-step"},
					}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */),
					{
						Name:    "place-scripts",
						Image:   images.ShellImage,
						Command: []string{"sh"},
						Args: []string{"-c", `scriptfile="/tekton/scripts/script-0-9l9zj"
touch ${scriptfile} && chmod +x ${scriptfile}
cat > ${scriptfile} << '_EOF_'
IyEvYmluL3NoCmVjaG8gaGVsbG8gZnJvbSBzdGVwIG9uZQ==
_EOF_
/tekton/bin/entrypoint decode-script "${scriptfile}"
scriptfile="/tekton/scripts/script-1-mz4c7"
touch ${scriptfile} && chmod +x ${scriptfile}
cat > ${scriptfile} << '_EOF_'
IyEvdXNyL2Jpbi9lbnYgcHl0aG9uCnByaW50KCJIZWxsbyBmcm9tIFB5dGhvbiIp
_EOF_
/tekton/bin/entrypoint decode-script "${scriptfile}"
`},
						VolumeMounts:    []corev1.VolumeMount{writeScriptsVolumeMount, binMount},
						SecurityContext: SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}.GetSecurityContext(false),
					},
				},
				Containers: []corev1.Container{{
					Name:    "step-one",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"/tekton/scripts/script-0-9l9zj",
						"--",
						"template",
						"args",
					},
					Env: []corev1.EnvVar{{Name: "FOO", Value: "bar"}},
					VolumeMounts: append([]corev1.VolumeMount{scriptsVolumeMount, binROMount, runMount(0, false), runMount(1, true), runMount(2, true), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}, {
					Name:    "step-two",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/run/0/out",
						"-post_file",
						"/tekton/run/1/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/1/status",
						"-entrypoint",
						"/tekton/scripts/script-1-mz4c7",
						"--",
						"template",
						"args",
					},
					Env: []corev1.EnvVar{{Name: "FOO", Value: "bar"}},
					VolumeMounts: append([]corev1.VolumeMount{{Name: "i-have-a-volume-mount"}, scriptsVolumeMount, binROMount, runMount(0, true), runMount(1, false), runMount(2, true), {
						Name:      "tekton-creds-init-home-1",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}, {
					Name:    "step-regular-step",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/run/1/out",
						"-post_file",
						"/tekton/run/2/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/2/status",
						"-entrypoint",
						"regular",
						"--",
						"command",
						"template",
						"args",
					},
					Env: []corev1.EnvVar{{Name: "FOO", Value: "bar"}},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, true), runMount(1, true), runMount(2, false), {
						Name:      "tekton-creds-init-home-2",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, scriptsVolume, binVolume, runVolume(0), runVolume(1), runVolume(2), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}, corev1.Volume{
					Name:         "tekton-creds-init-home-1",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}, corev1.Volume{
					Name:         "tekton-creds-init-home-2",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "step with script that uses two dollar signs",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:   "one",
					Image:  "image",
					Script: "#!/bin/sh\n$$",
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{
					entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "one"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */),
					{
						Name:    "place-scripts",
						Image:   images.ShellImage,
						Command: []string{"sh"},
						Args: []string{"-c", `scriptfile="/tekton/scripts/script-0-9l9zj"
touch ${scriptfile} && chmod +x ${scriptfile}
cat > ${scriptfile} << '_EOF_'
IyEvYmluL3NoCiQk
_EOF_
/tekton/bin/entrypoint decode-script "${scriptfile}"
`},
						VolumeMounts:    []corev1.VolumeMount{writeScriptsVolumeMount, binMount},
						SecurityContext: SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}.GetSecurityContext(false),
					},
				},
				Containers: []corev1.Container{{
					Name:    "step-one",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"/tekton/scripts/script-0-9l9zj",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{scriptsVolumeMount, binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, scriptsVolume, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "using another scheduler",
			ts: v1.TaskSpec{
				Steps: []v1.Step{
					{
						Name:    "schedule-me",
						Image:   "image",
						Command: []string{"cmd"}, // avoid entrypoint lookup.
					},
				},
			},
			trs: v1.TaskRunSpec{
				PodTemplate: &pod.Template{
					SchedulerName: "there-scheduler",
				},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "schedule-me"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				SchedulerName:  "there-scheduler",
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				Containers: []corev1.Container{{
					Name:    "step-schedule-me",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),

					TerminationMessagePath: "/tekton/termination",
				}},
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "setting image pull secret",
			ts: v1.TaskSpec{
				Steps: []v1.Step{
					{
						Name:    "image-pull",
						Image:   "image",
						Command: []string{"cmd"}, // avoid entrypoint lookup.
					},
				},
			},
			trs: v1.TaskRunSpec{
				PodTemplate: &pod.Template{
					ImagePullSecrets: []corev1.LocalObjectReference{{Name: "imageSecret"}},
				},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "image-pull"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				Containers: []corev1.Container{{
					Name:    "step-image-pull",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				ImagePullSecrets:      []corev1.LocalObjectReference{{Name: "imageSecret"}},
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "setting host aliases",
			ts: v1.TaskSpec{
				Steps: []v1.Step{
					{
						Name:    "host-aliases",
						Image:   "image",
						Command: []string{"cmd"}, // avoid entrypoint lookup.
					},
				},
			},
			trs: v1.TaskRunSpec{
				PodTemplate: &pod.Template{
					HostAliases: []corev1.HostAlias{{IP: "127.0.0.1", Hostnames: []string{"foo.bar"}}},
				},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "host-aliases"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				Containers: []corev1.Container{{
					Name:    "step-host-aliases",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				HostAliases:           []corev1.HostAlias{{IP: "127.0.0.1", Hostnames: []string{"foo.bar"}}},
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "using hostNetwork",
			ts: v1.TaskSpec{
				Steps: []v1.Step{
					{
						Name:    "use-my-hostNetwork",
						Image:   "image",
						Command: []string{"cmd"}, // avoid entrypoint lookup.
					},
				},
			},
			trs: v1.TaskRunSpec{
				PodTemplate: &pod.Template{
					HostNetwork: true,
				},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "use-my-hostNetwork"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				HostNetwork:    true,
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				Containers: []corev1.Container{{
					Name:    "step-use-my-hostNetwork",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "using hostUsers false",
			ts: v1.TaskSpec{
				Steps: []v1.Step{
					{
						Name:    "use-my-hostUsers",
						Image:   "image",
						Command: []string{"cmd"}, // avoid entrypoint lookup.
					},
				},
			},
			trs: v1.TaskRunSpec{
				PodTemplate: &pod.Template{
					HostUsers: &hostUsers,
				},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "use-my-hostUsers"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				HostUsers:      &hostUsers,
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				Containers: []corev1.Container{{
					Name:    "step-use-my-hostUsers",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "step-with-timeout",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
					Timeout: &metav1.Duration{Duration: time.Second},
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-timeout",
						"1s",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "step-with-no-timeout-equivalent-to-0-second-timeout",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
					Timeout: &metav1.Duration{Duration: 0 * time.Second},
				}},
			},
			trs: v1.TaskRunSpec{
				Timeout: &metav1.Duration{Duration: 0 * time.Second},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-timeout",
						"0s",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &MaxActiveDeadlineSeconds,
			},
		},
		{
			desc: "task-with-creds-init-disabled",
			featureFlags: map[string]string{
				"disable-creds-init": "true",
			},
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts:           append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes:               append(implicitVolumes, binVolume, runVolume(0), downwardVolume),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "default-forbidden-env - disallowed via podTemplate.",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
					Env: []corev1.EnvVar{
						{Name: "SOME_ENV", Value: "some_val"},
						{Name: "FORBIDDEN_ENV", Value: "some_val"},
					},
				}},
			},
			configDefaults: map[string]string{"default-forbidden-env": "FORBIDDEN_ENV, TEST_ENV"},
			trs: v1.TaskRunSpec{
				PodTemplate: &pod.Template{
					Env: []corev1.EnvVar{
						{Name: "FORBIDDEN_ENV", Value: "overridden_val"},
						{Name: "TEST_ENV", Value: "new_val"},
					},
				},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
					Env: []corev1.EnvVar{
						{Name: "SOME_ENV", Value: "some_val"},
						{Name: "FORBIDDEN_ENV", Value: "some_val"},
					},
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "override env var using podTemplate",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
					Env:     []corev1.EnvVar{{Name: "SOME_ENV", Value: "some_val"}},
				}},
			},
			trs: v1.TaskRunSpec{
				PodTemplate: &pod.Template{
					Env: []corev1.EnvVar{
						{Name: "SOME_ENV", Value: "overridden_val"},
						{Name: "SOME_ENV2", Value: "new_val"},
					},
				},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
					Env: []corev1.EnvVar{
						{Name: "SOME_ENV", Value: "some_val"},
						{Name: "SOME_ENV", Value: "overridden_val"},
						{Name: "SOME_ENV2", Value: "new_val"},
					},
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc:         "hermetic env var",
			featureFlags: map[string]string{"enable-api-fields": "alpha"},
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			trAnnotation: map[string]string{
				"experimental.tekton.dev/execution-mode": "hermetic",
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
					Env: []corev1.EnvVar{
						{Name: "TEKTON_HERMETIC", Value: "1"},
					},
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc:         "override hermetic env var",
			featureFlags: map[string]string{"enable-api-fields": "alpha"},
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
					Env:     []corev1.EnvVar{{Name: "TEKTON_HERMETIC", Value: "something_else"}},
				}},
			},
			trAnnotation: map[string]string{
				"experimental.tekton.dev/execution-mode": "hermetic",
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
					Env: []corev1.EnvVar{
						{Name: "TEKTON_HERMETIC", Value: "something_else"},
						// this value must be second to override the first
						{Name: "TEKTON_HERMETIC", Value: "1"},
					},
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "pod for a taskRun with retries",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			trStatus: v1.TaskRunStatus{
				TaskRunStatusFields: v1.TaskRunStatusFields{
					RetriesStatus: []v1.TaskRunStatus{{
						Status: duckv1.Status{
							Conditions: []apis.Condition{{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionFalse,
							}},
						},
					}, {
						Status: duckv1.Status{
							Conditions: []apis.Condition{{
								Type:   apis.ConditionSucceeded,
								Status: corev1.ConditionFalse,
							}},
						},
					}},
				},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
			wantPodName: taskRunName + "-pod-retry2",
		},
		{
			desc: "long-taskrun-name",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			trName:      "task-run-0123456789-0123456789-0123456789-0123456789-0123456789-0123456789",
			wantPodName: "task-run-0123456789-01234560d38957287bb0283c59440df14069f59-pod",
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}, runMount(0, false), binROMount}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}, runVolume(0)),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "using TopologySpreadConstraints",
			ts: v1.TaskSpec{
				Steps: []v1.Step{
					{
						Name:    "use-topologySpreadConstraints",
						Image:   "image",
						Command: []string{"cmd"}, // avoid entrypoint lookup.
					},
				},
			},
			trs: v1.TaskRunSpec{
				PodTemplate: &pod.Template{
					TopologySpreadConstraints: []corev1.TopologySpreadConstraint{
						{
							MaxSkew:           1,
							TopologyKey:       "zone",
							WhenUnsatisfiable: corev1.DoNotSchedule,
							LabelSelector: &metav1.LabelSelector{
								MatchLabels: map[string]string{
									"foo": "bar",
								},
							},
						},
					},
				},
			},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "use-topologySpreadConstraints"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)},
				TopologySpreadConstraints: []corev1.TopologySpreadConstraint{
					{
						MaxSkew:           1,
						TopologyKey:       "zone",
						WhenUnsatisfiable: corev1.DoNotSchedule,
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								"foo": "bar",
							},
						},
					},
				},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				Containers: []corev1.Container{{
					Name:    "step-use-topologySpreadConstraints",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc:         "sidecar logs enabled, artifacts not enabled",
			featureFlags: map[string]string{"results-from": "sidecar-logs"},
			ts: v1.TaskSpec{
				Results: []v1.TaskResult{{
					Name: "foo",
					Type: v1.ResultsTypeString,
				}},
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{
					entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */),
				},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-result_from",
						"sidecar-logs",
						"-results",
						"foo",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}, {
					Name:  pipeline.ReservedResultsSidecarContainerName,
					Image: "",
					Command: []string{
						"/ko-app/sidecarlogresults",
						"-results-dir",
						"/tekton/results",
						"-result-names",
						"foo",
						"-step-names",
						"",
						"-step-results",
						"{}",
					},
					VolumeMounts: append([]corev1.VolumeMount{
						{Name: "tekton-internal-bin", ReadOnly: true, MountPath: "/tekton/bin"},
						{Name: "tekton-internal-run-0", ReadOnly: true, MountPath: "/tekton/run/0"},
					}, implicitVolumeMounts...),
					SecurityContext: SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}.GetSecurityContext(false),
					Env:             []corev1.EnvVar{{Name: "SIDECAR_LOG_POLLING_INTERVAL", Value: "100ms"}},
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc:         "sidecar logs enabled with step results and security context disabled",
			featureFlags: map[string]string{"results-from": "sidecar-logs", "set-security-context": "false"},
			ts: v1.TaskSpec{
				Results: []v1.TaskResult{{
					Name: "foo",
					Type: v1.ResultsTypeString,
				}},
				Steps: []v1.Step{{
					Name: "name",
					Results: []v1.StepResult{{
						Name: "step-foo",
						Type: v1.ResultsTypeString,
					}},
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{
					entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: false, SetReadOnlyRootFilesystem: false}, false /* windows */),
				},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-result_from",
						"sidecar-logs",
						"-step_results",
						"step-foo",
						"-results",
						"foo",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}, {
					Name:  pipeline.ReservedResultsSidecarContainerName,
					Image: "",
					Command: []string{
						"/ko-app/sidecarlogresults",
						"-results-dir",
						"/tekton/results",
						"-result-names",
						"foo",
						"-step-names",
						"",
						"-step-results",
						"{\"step-name\":[\"step-foo\"]}",
					},
					VolumeMounts: append([]corev1.VolumeMount{
						{Name: "tekton-internal-bin", ReadOnly: true, MountPath: "/tekton/bin"},
						{Name: "tekton-internal-run-0", ReadOnly: true, MountPath: "/tekton/run/0"},
					}, implicitVolumeMounts...),
					Env: []corev1.EnvVar{{Name: "SIDECAR_LOG_POLLING_INTERVAL", Value: "100ms"}},
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc:         "sidecar logs enabled and artifacts not enabled, set security context is true",
			featureFlags: map[string]string{"results-from": "sidecar-logs", "set-security-context": "true", "set-security-context-read-only-root-filesystem": "true"},
			ts: v1.TaskSpec{
				Results: []v1.TaskResult{{
					Name: "foo",
					Type: v1.ResultsTypeString,
				}},
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{
					entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: true}, false /* windows */),
				},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-result_from",
						"sidecar-logs",
						"-results",
						"foo",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}, {
					Name:  pipeline.ReservedResultsSidecarContainerName,
					Image: "",
					Command: []string{
						"/ko-app/sidecarlogresults",
						"-results-dir",
						"/tekton/results",
						"-result-names",
						"foo",
						"-step-names",
						"",
						"-step-results",
						"{}",
					},
					VolumeMounts: append([]corev1.VolumeMount{
						{Name: "tekton-internal-bin", ReadOnly: true, MountPath: "/tekton/bin"},
						{Name: "tekton-internal-run-0", ReadOnly: true, MountPath: "/tekton/run/0"},
					}, implicitVolumeMounts...),
					SecurityContext: SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: true}.GetSecurityContext(false),
					Env:             []corev1.EnvVar{{Name: "SIDECAR_LOG_POLLING_INTERVAL", Value: "100ms"}},
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc:         "sidecar logs enabled and artifacts referenced",
			featureFlags: map[string]string{"results-from": "sidecar-logs", "enable-artifacts": "true"},
			ts: v1.TaskSpec{
				Results: []v1.TaskResult{{
					Name: "foo",
					Type: v1.ResultsTypeString,
				}},
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"echo", "aaa", ">>>", "/tekton/steps/step-name/artifacts/provenance.json"}, // avoid entrypoint lookup.
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{
					entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */),
				},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-result_from",
						"sidecar-logs",
						"-results",
						"foo",
						"-entrypoint",
						"echo",
						"--",
						"aaa",
						">>>",
						"/tekton/steps/step-name/artifacts/provenance.json",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}, {
					Name:  pipeline.ReservedResultsSidecarContainerName,
					Image: "",
					Command: []string{
						"/ko-app/sidecarlogresults",
						"-results-dir",
						"/tekton/results",
						"-result-names",
						"foo",
						"-step-names",
						"step-name",
						"-step-results",
						"{}",
					},
					VolumeMounts: append([]corev1.VolumeMount{
						{Name: "tekton-internal-bin", ReadOnly: true, MountPath: "/tekton/bin"},
						{Name: "tekton-internal-run-0", ReadOnly: true, MountPath: "/tekton/run/0"},
					}, implicitVolumeMounts...),
					SecurityContext: SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}.GetSecurityContext(false),
					Env:             []corev1.EnvVar{{Name: "SIDECAR_LOG_POLLING_INTERVAL", Value: "100ms"}},
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc:         "sidecar logs enabled with step results, artifacts referenced",
			featureFlags: map[string]string{"results-from": "sidecar-logs", "enable-artifacts": "true"},
			ts: v1.TaskSpec{
				Results: []v1.TaskResult{{
					Name: "foo",
					Type: v1.ResultsTypeString,
				}},
				Steps: []v1.Step{{
					Name: "name",
					Results: []v1.StepResult{{
						Name: "step-foo",
						Type: v1.ResultsTypeString,
					}},
					Image:   "image",
					Command: []string{"echo", "aaa", ">>>", "/tekton/steps/step-name/artifacts/provenance.json"}, //
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{
					entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */),
				},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-result_from",
						"sidecar-logs",
						"-step_results",
						"step-foo",
						"-results",
						"foo",
						"-entrypoint",
						"echo",
						"--",
						"aaa",
						">>>",
						"/tekton/steps/step-name/artifacts/provenance.json",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}, {
					Name:  pipeline.ReservedResultsSidecarContainerName,
					Image: "",
					Command: []string{
						"/ko-app/sidecarlogresults",
						"-results-dir",
						"/tekton/results",
						"-result-names",
						"foo",
						"-step-names",
						"step-name",
						"-step-results",
						"{\"step-name\":[\"step-foo\"]}",
					},
					VolumeMounts: append([]corev1.VolumeMount{
						{Name: "tekton-internal-bin", ReadOnly: true, MountPath: "/tekton/bin"},
						{Name: "tekton-internal-run-0", ReadOnly: true, MountPath: "/tekton/run/0"},
					}, implicitVolumeMounts...),
					SecurityContext: SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}.GetSecurityContext(false),
					Env:             []corev1.EnvVar{{Name: "SIDECAR_LOG_POLLING_INTERVAL", Value: "100ms"}},
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc:         "sidecar logs enabled, artifacts referenced and security context set ",
			featureFlags: map[string]string{"results-from": "sidecar-logs", "set-security-context": "true", "set-security-context-read-only-root-filesystem": "true", "enable-artifacts": "true"},
			ts: v1.TaskSpec{
				Results: []v1.TaskResult{{
					Name: "foo",
					Type: v1.ResultsTypeString,
				}},
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"echo", "aaa", ">>>", "/tekton/steps/step-name/artifacts/provenance.json"},
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{
					entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: true}, false /* windows */),
				},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-result_from",
						"sidecar-logs",
						"-results",
						"foo",
						"-entrypoint",
						"echo",
						"--",
						"aaa",
						">>>",
						"/tekton/steps/step-name/artifacts/provenance.json",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}, {
					Name:  pipeline.ReservedResultsSidecarContainerName,
					Image: "",
					Command: []string{
						"/ko-app/sidecarlogresults",
						"-results-dir",
						"/tekton/results",
						"-result-names",
						"foo",
						"-step-names",
						"step-name",
						"-step-results",
						"{}",
					},
					VolumeMounts: append([]corev1.VolumeMount{
						{Name: "tekton-internal-bin", ReadOnly: true, MountPath: "/tekton/bin"},
						{Name: "tekton-internal-run-0", ReadOnly: true, MountPath: "/tekton/run/0"},
					}, implicitVolumeMounts...),
					SecurityContext: SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: true}.GetSecurityContext(false),
					Env:             []corev1.EnvVar{{Name: "SIDECAR_LOG_POLLING_INTERVAL", Value: "100ms"}},
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc: "simple with security context",
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			featureFlags: map[string]string{"set-security-context": "true", "set-security-context-read-only-root-filesystem": "true"},
			want: &corev1.PodSpec{
				RestartPolicy:  corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: true}, false /* windows */)},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}, runMount(0, false), binROMount}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, downwardVolume, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}, runVolume(0)),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc:         "keep pod on cancel enabled",
			featureFlags: map[string]string{"keep-pod-on-cancel": "true", "enable-api-fields": "alpha"},
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{
					entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */),
				},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), corev1.Volume{
					Name: downwardVolumeName,
					VolumeSource: corev1.VolumeSource{
						DownwardAPI: &corev1.DownwardAPIVolumeSource{
							Items: []corev1.DownwardAPIVolumeFile{{
								Path: downwardMountReadyFile,
								FieldRef: &corev1.ObjectFieldSelector{
									FieldPath: fmt.Sprintf("metadata.annotations['%s']", readyAnnotation),
								},
							}, downwardCancelVolumeItem},
						},
					},
				}, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
		{
			desc:         "keep pod on cancel enabled but not alpha",
			featureFlags: map[string]string{"keep-pod-on-cancel": "true"},
			ts: v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			},
			want: &corev1.PodSpec{
				RestartPolicy: corev1.RestartPolicyNever,
				InitContainers: []corev1.Container{
					entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false),
				},
				Containers: []corev1.Container{{
					Name:    "step-name",
					Image:   "image",
					Command: []string{"/tekton/bin/entrypoint"},
					Args: []string{
						"-wait_file",
						"/tekton/downward/ready",
						"-wait_file_content",
						"-post_file",
						"/tekton/run/0/out",
						"-termination_path",
						"/tekton/termination",
						"-step_metadata_dir",
						"/tekton/run/0/status",
						"-entrypoint",
						"cmd",
						"--",
					},
					VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
						Name:      "tekton-creds-init-home-0",
						MountPath: "/tekton/creds",
					}}, implicitVolumeMounts...),
					TerminationMessagePath: "/tekton/termination",
				}},
				Volumes: append(implicitVolumes, binVolume, runVolume(0), corev1.Volume{
					Name: downwardVolumeName,
					VolumeSource: corev1.VolumeSource{
						DownwardAPI: &corev1.DownwardAPIVolumeSource{
							Items: []corev1.DownwardAPIVolumeFile{{
								Path: downwardMountReadyFile,
								FieldRef: &corev1.ObjectFieldSelector{
									FieldPath: fmt.Sprintf("metadata.annotations['%s']", readyAnnotation),
								},
							}, downwardCancelVolumeItem},
						},
					},
				}, corev1.Volume{
					Name:         "tekton-creds-init-home-0",
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				}),
				ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
			},
		},
	} {
		t.Run(c.desc, func(t *testing.T) {
			names.TestingSeed()
			store := config.NewStore(logtesting.TestLogger(t))
			store.OnConfigChanged(
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
					Data:       c.featureFlags,
				},
			)
			store.OnConfigChanged(
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
					Data:       c.configDefaults,
				},
			)
			kubeclient := fakek8s.NewSimpleClientset(
				&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}},
				&corev1.ServiceAccount{
					ObjectMeta: metav1.ObjectMeta{Name: "service-account", Namespace: "default"},
					Secrets: []corev1.ObjectReference{{
						Name: "multi-creds",
					}},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "multi-creds",
						Namespace: "default",
						Annotations: map[string]string{
							"tekton.dev/docker-0": "https://us.gcr.io",
							"tekton.dev/docker-1": "https://docker.io",
							"tekton.dev/git-0":    "github.com",
							"tekton.dev/git-1":    "gitlab.com",
						},
					},
					Type: "kubernetes.io/basic-auth",
					Data: map[string][]byte{
						"username": []byte("foo"),
						"password": []byte("BestEver"),
					},
				},
			)
			var trAnnotations map[string]string
			if c.trAnnotation == nil {
				trAnnotations = map[string]string{
					ReleaseAnnotation: fakeVersion,
				}
			} else {
				trAnnotations = c.trAnnotation
				trAnnotations[ReleaseAnnotation] = fakeVersion
			}
			testTaskRunName := taskRunName
			if c.trName != "" {
				testTaskRunName = c.trName
			}
			tr := &v1.TaskRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:        testTaskRunName,
					Namespace:   "default",
					Annotations: trAnnotations,
				},
				Spec:   c.trs,
				Status: c.trStatus,
			}

			// No entrypoints should be looked up.
			entrypointCache := fakeCache{}

			builder := Builder{
				Images:          images,
				KubeClient:      kubeclient,
				EntrypointCache: entrypointCache,
			}
			got, err := builder.Build(store.ToContext(t.Context()), tr, c.ts)
			if err != nil {
				t.Fatalf("builder.Build: %v", err)
			}
			expectedName := testTaskRunName + "-pod"
			if c.wantPodName != "" {
				expectedName = c.wantPodName
			}
			if d := cmp.Diff(expectedName, got.Name); d != "" {
				t.Errorf("Pod name does not match: %s", diff.PrintWantGot(d))
			}

			if d := cmp.Diff(c.want, &got.Spec, resourceQuantityCmp, volumeSort, volumeMountSort); d != "" {
				t.Errorf("Diff %s", diff.PrintWantGot(d))
			}

			if c.wantAnnotations != nil {
				if d := cmp.Diff(c.wantAnnotations, got.ObjectMeta.Annotations, cmpopts.IgnoreMapEntries(ignoreReleaseAnnotation)); d != "" {
					t.Errorf("Annotation Diff(-want, +got):\n%s", d)
				}
			}
		})
	}
}

func TestPodBuildwithAlphaAPIEnabled(t *testing.T) {
	placeScriptsContainer := corev1.Container{
		Name:         "place-scripts",
		Image:        "busybox",
		Command:      []string{"sh"},
		VolumeMounts: []corev1.VolumeMount{writeScriptsVolumeMount, binMount, writeDebugScriptsVolumeMount},
		Args: []string{"-c", `tmpfile="/tekton/debug/scripts/debug-continue"
touch ${tmpfile} && chmod +x ${tmpfile}
cat > ${tmpfile} << 'debug-continue-heredoc-randomly-generated-9l9zj'
#!/bin/sh
set -e

numberOfSteps=1
debugInfo=/tekton/debug/info
tektonRun=/tekton/run

postFile="$(ls ${debugInfo} | grep -E '[0-9]+' | tail -1)"
stepNumber="$(echo ${postFile} | sed 's/[^0-9]*//g')"

if [ $stepNumber -lt $numberOfSteps ]; then
	touch ${tektonRun}/${stepNumber}/out # Mark step as success
	echo "0" > ${tektonRun}/${stepNumber}/out.breakpointexit
	echo "Executing step $stepNumber..."
else
	echo "Last step (no. $stepNumber) has already been executed, breakpoint exiting !"
	exit 0
fi
debug-continue-heredoc-randomly-generated-9l9zj
tmpfile="/tekton/debug/scripts/debug-fail-continue"
touch ${tmpfile} && chmod +x ${tmpfile}
cat > ${tmpfile} << 'debug-fail-continue-heredoc-randomly-generated-mz4c7'
#!/bin/sh
set -e

numberOfSteps=1
debugInfo=/tekton/debug/info
tektonRun=/tekton/run

postFile="$(ls ${debugInfo} | grep -E '[0-9]+' | tail -1)"
stepNumber="$(echo ${postFile} | sed 's/[^0-9]*//g')"

if [ $stepNumber -lt $numberOfSteps ]; then
	touch ${tektonRun}/${stepNumber}/out.err # Mark step as a failure
	echo "1" > ${tektonRun}/${stepNumber}/out.breakpointexit
	echo "Executing step $stepNumber..."
else
	echo "Last step (no. $stepNumber) has already been executed, breakpoint exiting !"
	exit 0
fi
debug-fail-continue-heredoc-randomly-generated-mz4c7
`},
		SecurityContext: SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}.GetSecurityContext(false),
	}

	containersVolumeMounts := append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
		Name:      "tekton-creds-init-home-0",
		MountPath: "/tekton/creds",
	}}, implicitVolumeMounts...)
	containersVolumeMounts = append(containersVolumeMounts, debugScriptsVolumeMount)
	containersVolumeMounts = append(containersVolumeMounts, corev1.VolumeMount{
		Name:      debugInfoVolumeName,
		MountPath: filepath.Join(debugInfoDir, strconv.Itoa(0)),
	})

	for _, c := range []struct {
		desc            string
		trs             v1.TaskRunSpec
		trAnnotation    map[string]string
		ts              v1.TaskSpec
		want            *corev1.PodSpec
		wantAnnotations map[string]string
	}{{
		desc: "simple with debug breakpoint onFailure",
		trs: v1.TaskRunSpec{
			Debug: &v1.TaskRunDebug{
				Breakpoints: &v1.TaskBreakpoints{
					OnFailure: "enabled",
				},
			},
		},
		ts: v1.TaskSpec{
			Steps: []v1.Step{{
				Name:    "name",
				Image:   "image",
				Command: []string{"cmd"}, // avoid entrypoint lookup.
			}},
		},
		want: &corev1.PodSpec{
			RestartPolicy:  corev1.RestartPolicyNever,
			InitContainers: []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */), placeScriptsContainer},
			Containers: []corev1.Container{{
				Name:    "step-name",
				Image:   "image",
				Command: []string{"/tekton/bin/entrypoint"},
				Args: []string{
					"-wait_file",
					"/tekton/downward/ready",
					"-wait_file_content",
					"-post_file",
					"/tekton/run/0/out",
					"-termination_path",
					"/tekton/termination",
					"-step_metadata_dir",
					"/tekton/run/0/status",
					"-breakpoint_on_failure",
					"-entrypoint",
					"cmd",
					"--",
				},
				VolumeMounts:           containersVolumeMounts,
				TerminationMessagePath: "/tekton/termination",
			}},
			Volumes: append(implicitVolumes, debugScriptsVolume, debugInfoVolume, binVolume, scriptsVolume, runVolume(0), downwardVolume, corev1.Volume{
				Name:         "tekton-creds-init-home-0",
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
			}),
			ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
		},
	}} {
		t.Run(c.desc, func(t *testing.T) {
			featureFlags := map[string]string{
				"enable-api-fields": "alpha",
			}
			names.TestingSeed()
			store := config.NewStore(logtesting.TestLogger(t))
			store.OnConfigChanged(
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
					Data:       featureFlags,
				},
			)
			kubeclient := fakek8s.NewSimpleClientset(
				&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}},
				&corev1.ServiceAccount{
					ObjectMeta: metav1.ObjectMeta{Name: "service-account", Namespace: "default"},
					Secrets: []corev1.ObjectReference{{
						Name: "multi-creds",
					}},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "multi-creds",
						Namespace: "default",
						Annotations: map[string]string{
							"tekton.dev/docker-0": "https://us.gcr.io",
							"tekton.dev/docker-1": "https://docker.io",
							"tekton.dev/git-0":    "github.com",
							"tekton.dev/git-1":    "gitlab.com",
						},
					},
					Type: "kubernetes.io/basic-auth",
					Data: map[string][]byte{
						"username": []byte("foo"),
						"password": []byte("BestEver"),
					},
				},
			)
			var trAnnotations map[string]string
			if c.trAnnotation == nil {
				trAnnotations = map[string]string{
					ReleaseAnnotation: fakeVersion,
				}
			} else {
				trAnnotations = c.trAnnotation
				trAnnotations[ReleaseAnnotation] = fakeVersion
			}
			tr := &v1.TaskRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "taskrun-name",
					Namespace:   "default",
					Annotations: trAnnotations,
				},
				Spec: c.trs,
			}

			// No entrypoints should be looked up.
			entrypointCache := fakeCache{}
			builder := Builder{
				Images:          images,
				KubeClient:      kubeclient,
				EntrypointCache: entrypointCache,
			}

			got, err := builder.Build(store.ToContext(t.Context()), tr, c.ts)
			if err != nil {
				t.Fatalf("builder.Build: %v", err)
			}

			expectedName := kmeta.ChildName(tr.Name, "-pod")
			if d := cmp.Diff(expectedName, got.Name); d != "" {
				t.Errorf("Pod name does not match: %q", d)
			}

			if d := cmp.Diff(c.want, &got.Spec, resourceQuantityCmp, volumeSort, volumeMountSort); d != "" {
				t.Errorf("Diff %s", diff.PrintWantGot(d))
			}

			if c.wantAnnotations != nil {
				if d := cmp.Diff(c.wantAnnotations, got.ObjectMeta.Annotations, cmpopts.IgnoreMapEntries(ignoreReleaseAnnotation)); d != "" {
					t.Errorf("Annotation Diff(-want, +got):\n%s", d)
				}
			}
		})
	}
}

type ExpectedComputeResources struct {
	name                 string
	ResourceRequirements corev1.ResourceRequirements
}

func TestPodBuild_TaskLevelResourceRequirements(t *testing.T) {
	testcases := []struct {
		desc                     string
		ts                       v1.TaskSpec
		trs                      v1.TaskRunSpec
		expectedComputeResources []ExpectedComputeResources
	}{{
		desc: "overwrite stepTemplate resources requirements",
		ts: v1.TaskSpec{
			Steps: []v1.Step{{
				Name:    "1st-step",
				Image:   "image",
				Command: []string{"cmd"},
			}, {
				Name:    "2nd-step",
				Image:   "image",
				Command: []string{"cmd"},
			}},
			StepTemplate: &v1.StepTemplate{
				ComputeResources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("500m"),
						corev1.ResourceMemory: resource.MustParse("500Mi"),
					},
				},
			},
		},
		trs: v1.TaskRunSpec{
			ComputeResources: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("2Gi"),
				},
			},
		},
		expectedComputeResources: []ExpectedComputeResources{{
			name: "step-1st-step",
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
				},
			},
		}, {
			name: "step-2nd-step",
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
				},
			},
		}},
	}, {
		desc: "overwrite step resources requirements",
		ts: v1.TaskSpec{
			Steps: []v1.Step{{
				Name:    "1st-step",
				Image:   "image",
				Command: []string{"cmd"},
				ComputeResources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("250m"),
						corev1.ResourceMemory: resource.MustParse("500Mi"),
					},
				},
			}, {
				Name:    "2nd-step",
				Image:   "image",
				Command: []string{"cmd"},
				ComputeResources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("300m"),
						corev1.ResourceMemory: resource.MustParse("500Mi"),
					},
				},
			}},
		},
		trs: v1.TaskRunSpec{
			ComputeResources: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("2Gi"),
				},
			},
		},
		expectedComputeResources: []ExpectedComputeResources{{
			name: "step-1st-step",
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
				},
			},
		}, {
			name: "step-2nd-step",
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("1"),
					corev1.ResourceMemory: resource.MustParse("1Gi"),
				},
			},
		}},
	}, {
		desc: "with sidecar resource requirements",
		ts: v1.TaskSpec{
			Steps: []v1.Step{{
				Name:    "1st-step",
				Image:   "image",
				Command: []string{"cmd"},
			}},
			Sidecars: []v1.Sidecar{{
				Name: "sidecar",
				ComputeResources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("750m"),
					},
					Limits: corev1.ResourceList{
						corev1.ResourceCPU: resource.MustParse("1.5"),
					},
				},
			}},
		},
		trs: v1.TaskRunSpec{
			ComputeResources: &corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("2Gi"),
				},
			},
		},
		expectedComputeResources: []ExpectedComputeResources{{
			name: "step-1st-step",
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("2"),
					corev1.ResourceMemory: resource.MustParse("2Gi"),
				},
			},
		}, {
			name: "sidecar-sidecar",
			ResourceRequirements: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("750m"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU: resource.MustParse("1.5"),
				},
			},
		}},
	}}

	for _, tc := range testcases {
		t.Run(tc.desc, func(t *testing.T) {
			names.TestingSeed()
			store := config.NewStore(logtesting.TestLogger(t))
			enableAlphaAPI := map[string]string{"enable-api-fields": "alpha"}
			store.OnConfigChanged(
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
					Data:       enableAlphaAPI,
				},
			)

			kubeclient := fakek8s.NewSimpleClientset(
				&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}},
			)
			builder := Builder{
				Images:     images,
				KubeClient: kubeclient,
			}
			tr := &v1.TaskRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "foo-taskrun",
					Namespace: "default",
				},
				Spec: tc.trs,
			}

			gotPod, err := builder.Build(store.ToContext(t.Context()), tr, tc.ts)
			if err != nil {
				t.Fatalf("builder.Build: %v", err)
			}

			if err := verifyTaskLevelComputeResources(tc.expectedComputeResources, gotPod.Spec.Containers); err != nil {
				t.Errorf("verifyTaskLevelComputeResources: %v", err)
			}
		})
	}
}

func TestPodBuildwithSpireEnabled(t *testing.T) {
	initContainers := []corev1.Container{entrypointInitContainer(images.EntrypointImage, []v1.Step{{Name: "name"}}, SecurityContextConfig{SetSecurityContext: true, SetReadOnlyRootFilesystem: false}, false /* windows */)}
	readonly := true
	for i := range initContainers {
		c := &initContainers[i]
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{
			Name:      spire.WorkloadAPI,
			MountPath: spire.VolumeMountPath,
			ReadOnly:  true,
		})
	}

	for _, c := range []struct {
		desc            string
		trs             v1.TaskRunSpec
		trAnnotation    map[string]string
		ts              v1.TaskSpec
		want            *corev1.PodSpec
		wantAnnotations map[string]string
	}{{
		desc: "simple",
		ts: v1.TaskSpec{
			Steps: []v1.Step{{
				Name:    "name",
				Image:   "image",
				Command: []string{"cmd"}, // avoid entrypoint lookup.
			}},
		},
		want: &corev1.PodSpec{
			RestartPolicy:  corev1.RestartPolicyNever,
			InitContainers: initContainers,
			Containers: []corev1.Container{{
				Name:    "step-name",
				Image:   "image",
				Command: []string{"/tekton/bin/entrypoint"},
				Args: []string{
					"-wait_file",
					"/tekton/downward/ready",
					"-wait_file_content",
					"-post_file",
					"/tekton/run/0/out",
					"-termination_path",
					"/tekton/termination",
					"-step_metadata_dir",
					"/tekton/run/0/status",
					"-enable_spire",
					"-entrypoint",
					"cmd",
					"--",
				},
				VolumeMounts: append([]corev1.VolumeMount{binROMount, runMount(0, false), downwardMount, {
					Name:      "tekton-creds-init-home-0",
					MountPath: "/tekton/creds",
				}, {
					Name:      spire.WorkloadAPI,
					MountPath: spire.VolumeMountPath,
					ReadOnly:  true,
				}}, implicitVolumeMounts...),
				TerminationMessagePath: "/tekton/termination",
			}},
			Volumes: append(implicitVolumes, binVolume, runVolume(0), downwardVolume, corev1.Volume{
				Name:         "tekton-creds-init-home-0",
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
			}, corev1.Volume{
				Name: spire.WorkloadAPI,
				VolumeSource: corev1.VolumeSource{
					CSI: &corev1.CSIVolumeSource{
						Driver:   "csi.spiffe.io",
						ReadOnly: &readonly,
					},
				},
			}),
			ActiveDeadlineSeconds: &defaultActiveDeadlineSeconds,
		},
	}} {
		t.Run(c.desc, func(t *testing.T) {
			featureFlags := map[string]string{
				"enable-api-fields":         "alpha",
				"enforce-nonfalsifiability": "spire",
			}
			names.TestingSeed()
			store := config.NewStore(logtesting.TestLogger(t))
			store.OnConfigChanged(
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
					Data:       featureFlags,
				},
			)
			kubeclient := fakek8s.NewSimpleClientset(
				&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}},
				&corev1.ServiceAccount{
					ObjectMeta: metav1.ObjectMeta{Name: "service-account", Namespace: "default"},
					Secrets: []corev1.ObjectReference{{
						Name: "multi-creds",
					}},
				},
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "multi-creds",
						Namespace: "default",
						Annotations: map[string]string{
							"tekton.dev/docker-0": "https://us.gcr.io",
							"tekton.dev/docker-1": "https://docker.io",
							"tekton.dev/git-0":    "github.com",
							"tekton.dev/git-1":    "gitlab.com",
						},
					},
					Type: "kubernetes.io/basic-auth",
					Data: map[string][]byte{
						"username": []byte("foo"),
						"password": []byte("BestEver"),
					},
				},
			)
			var trAnnotations map[string]string
			if c.trAnnotation == nil {
				trAnnotations = map[string]string{
					ReleaseAnnotation: fakeVersion,
				}
			} else {
				trAnnotations = c.trAnnotation
				trAnnotations[ReleaseAnnotation] = fakeVersion
			}
			tr := &v1.TaskRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "taskrun-name",
					Namespace:   "default",
					Annotations: trAnnotations,
				},
				Spec: c.trs,
			}

			// No entrypoints should be looked up.
			entrypointCache := fakeCache{}
			builder := Builder{
				Images:          images,
				KubeClient:      kubeclient,
				EntrypointCache: entrypointCache,
			}

			got, err := builder.Build(store.ToContext(t.Context()), tr, c.ts)
			if err != nil {
				t.Fatalf("builder.Build: %v", err)
			}

			want := kmeta.ChildName(tr.Name, "-pod")
			if d := cmp.Diff(want, got.Name); d != "" {
				t.Errorf("Unexpected pod name, diff=%s", diff.PrintWantGot(d))
			}

			if d := cmp.Diff(c.want, &got.Spec, resourceQuantityCmp, volumeSort, volumeMountSort); d != "" {
				t.Errorf("Diff %s", diff.PrintWantGot(d))
			}

			if c.wantAnnotations != nil {
				if d := cmp.Diff(c.wantAnnotations, got.ObjectMeta.Annotations, cmpopts.IgnoreMapEntries(ignoreReleaseAnnotation)); d != "" {
					t.Errorf("Annotation not expected, diff=%s", diff.PrintWantGot(d))
				}
			}
		})
	}
}

// verifyTaskLevelComputeResources verifies that the given TaskRun's containers have the expected compute resources.
func verifyTaskLevelComputeResources(expectedComputeResources []ExpectedComputeResources, containers []corev1.Container) error {
	if len(expectedComputeResources) != len(containers) {
		return fmt.Errorf("expected %d compute resource requirements, got %d", len(expectedComputeResources), len(containers))
	}
	for i, r := range expectedComputeResources {
		if r.name != containers[i].Name {
			return fmt.Errorf("expected container name %s, got %s", r.name, containers[i].Name)
		}
		if d := cmp.Diff(r.ResourceRequirements, containers[i].Resources); d != "" {
			return fmt.Errorf("container \"#%d\" resource requirements don't match %s", i, diff.PrintWantGot(d))
		}
	}
	return nil
}

func TestMakeLabels(t *testing.T) {
	taskRunName := "task-run-name"
	taskRunUID := types.UID("taskrunuid")
	want := map[string]string{
		pipeline.TaskRunLabelKey:    taskRunName,
		"foo":                       "bar",
		"hello":                     "world",
		pipeline.TaskRunUIDLabelKey: string(taskRunUID),
		tknreconciler.KubernetesManagedByAnnotationKey: "foo",
	}
	got := makeLabels(&v1.TaskRun{
		ObjectMeta: metav1.ObjectMeta{
			Name: taskRunName,
			UID:  taskRunUID,
			Labels: map[string]string{
				"foo":   "bar",
				"hello": "world",
			},
		},
	}, "foo")
	if d := cmp.Diff(want, got); d != "" {
		t.Errorf("Diff labels %s", diff.PrintWantGot(d))
	}
}

func TestIsPodReadyImmediately(t *testing.T) {
	sd := v1.Sidecar{
		Name: "a-sidecar",
	}

	getFeatureFlags := func(cfg map[string]string) *config.FeatureFlags {
		flags, err := config.NewFeatureFlagsFromMap(cfg)
		if err != nil {
			t.Fatalf("Error building feature flags for testingL %s", err)
		}
		return flags
	}

	tcs := []struct {
		description  string
		sidecars     []v1.Sidecar
		featureFlags *config.FeatureFlags
		expected     bool
	}{{
		description:  "Default behavior with sidecars present: Pod is not ready on create",
		sidecars:     []v1.Sidecar{sd},
		featureFlags: getFeatureFlags(map[string]string{}),
		expected:     false,
	}, {
		description:  "Default behavior with no sidecars present: Pod is not ready on create",
		sidecars:     []v1.Sidecar{},
		featureFlags: getFeatureFlags(map[string]string{}),
		expected:     false,
	}, {
		description: "Setting await-sidecar-readiness to true and running-in-environment-with-injected-sidecars to true with sidecars present results in false",
		sidecars:    []v1.Sidecar{sd},
		featureFlags: getFeatureFlags(map[string]string{
			featureAwaitSidecarReadiness: "true",
			featureInjectedSidecar:       "true",
		}),
		expected: false,
	}, {
		description: "Setting await-sidecar-readiness to true and running-in-environment-with-injected-sidecars to true with no sidecars present results in false",
		sidecars:    []v1.Sidecar{},
		featureFlags: getFeatureFlags(map[string]string{
			featureAwaitSidecarReadiness: "true",
			featureInjectedSidecar:       "true",
		}),
		expected: false,
	}, {
		description: "Setting await-sidecar-readiness to true and running-in-environment-with-injected-sidecars to false with sidecars present results in false",
		sidecars:    []v1.Sidecar{sd},
		featureFlags: getFeatureFlags(map[string]string{
			featureAwaitSidecarReadiness: "true",
			featureInjectedSidecar:       "false",
		}),
		expected: false,
	}, {
		description: "Setting await-sidecar-readiness to true and running-in-environment-with-injected-sidecars to false with no sidecars present results in true",
		sidecars:    []v1.Sidecar{},
		featureFlags: getFeatureFlags(map[string]string{
			featureAwaitSidecarReadiness: "true",
			featureInjectedSidecar:       "false",
		}),
		expected: true,
	}, {
		description: "Setting await-sidecar-readiness to false and running-in-environment-with-injected-sidecars to true with sidecars present results in true",
		sidecars:    []v1.Sidecar{sd},
		featureFlags: getFeatureFlags(map[string]string{
			featureAwaitSidecarReadiness: "false",
			featureInjectedSidecar:       "true",
		}),
		expected: true,
	}, {
		description: "Setting await-sidecar-readiness to false and running-in-environment-with-injected-sidecars to true with no sidecars present results in true",
		sidecars:    []v1.Sidecar{},
		featureFlags: getFeatureFlags(map[string]string{
			featureAwaitSidecarReadiness: "false",
			featureInjectedSidecar:       "true",
		}),
		expected: true,
	}, {
		description: "Setting await-sidecar-readiness to false and running-in-environment-with-injected-sidecars to false with sidecars present results in true",
		sidecars:    []v1.Sidecar{sd},
		featureFlags: getFeatureFlags(map[string]string{
			featureAwaitSidecarReadiness: "false",
			featureInjectedSidecar:       "false",
		}),
		expected: true,
	}, {
		description: "Setting await-sidecar-readiness to false and running-in-environment-with-injected-sidecars to false with no sidecars present results in true",
		sidecars:    []v1.Sidecar{},
		featureFlags: getFeatureFlags(map[string]string{
			featureAwaitSidecarReadiness: "false",
			featureInjectedSidecar:       "false",
		}),
		expected: true,
	}}

	for _, tc := range tcs {
		t.Run(tc.description, func(t *testing.T) {
			if result := isPodReadyImmediately(*tc.featureFlags, tc.sidecars); result != tc.expected {
				t.Errorf("expected: %t Received: %t", tc.expected, result)
			}
		})
	}
}

func TestPrepareInitContainers(t *testing.T) {
	tcs := []struct {
		name                                     string
		steps                                    []v1.Step
		windows                                  bool
		setSecurityContext                       bool
		setSecurityContextReadOnlyRootFilesystem bool
		want                                     corev1.Container
		featureFlags                             map[string]string
	}{{
		name: "nothing-special",
		steps: []v1.Step{{
			Name: "foo",
		}},
		want: corev1.Container{
			Name:         "prepare",
			Image:        images.EntrypointImage,
			WorkingDir:   "/",
			Command:      []string{"/ko-app/entrypoint", "init", "/ko-app/entrypoint", entrypointBinary, "step-foo"},
			VolumeMounts: []corev1.VolumeMount{binMount, internalStepsMount},
		},
	}, {
		name: "nothing-special-two-steps",
		steps: []v1.Step{{
			Name: "foo",
		}, {
			Name: "bar",
		}},
		want: corev1.Container{
			Name:         "prepare",
			Image:        images.EntrypointImage,
			WorkingDir:   "/",
			Command:      []string{"/ko-app/entrypoint", "init", "/ko-app/entrypoint", entrypointBinary, "step-foo", "step-bar"},
			VolumeMounts: []corev1.VolumeMount{binMount, internalStepsMount},
		},
	}, {
		name: "nothing-special-two-steps-security-context",
		steps: []v1.Step{{
			Name: "foo",
		}, {
			Name: "bar",
		}},
		setSecurityContext:                       true,
		setSecurityContextReadOnlyRootFilesystem: true,
		want: corev1.Container{
			Name:         "prepare",
			Image:        images.EntrypointImage,
			WorkingDir:   "/",
			Command:      []string{"/ko-app/entrypoint", "init", "/ko-app/entrypoint", entrypointBinary, "step-foo", "step-bar"},
			VolumeMounts: []corev1.VolumeMount{binMount, internalStepsMount},
			SecurityContext: SecurityContextConfig{
				SetSecurityContext:        true,
				SetReadOnlyRootFilesystem: true,
			}.GetSecurityContext(false),
		},
	}, {
		name: "nothing-special-two-steps-windows",
		steps: []v1.Step{{
			Name: "foo",
		}, {
			Name: "bar",
		}},
		windows: true,
		want: corev1.Container{
			Name:         "prepare",
			Image:        images.EntrypointImage,
			WorkingDir:   "/",
			Command:      []string{"/ko-app/entrypoint", "init", "/ko-app/entrypoint", entrypointBinary, "step-foo", "step-bar"},
			VolumeMounts: []corev1.VolumeMount{binMount, internalStepsMount},
		},
	}, {
		name: "nothing-special-two-steps-windows-security-context",
		steps: []v1.Step{{
			Name: "foo",
		}, {
			Name: "bar",
		}},
		setSecurityContext:                       true,
		setSecurityContextReadOnlyRootFilesystem: true,
		windows:                                  true,
		want: corev1.Container{
			Name:            "prepare",
			Image:           images.EntrypointImage,
			WorkingDir:      "/",
			Command:         []string{"/ko-app/entrypoint", "init", "/ko-app/entrypoint", entrypointBinary, "step-foo", "step-bar"},
			VolumeMounts:    []corev1.VolumeMount{binMount, internalStepsMount},
			SecurityContext: WindowsSecurityContext,
		},
	}}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			securityContextConfig := SecurityContextConfig{
				SetSecurityContext:        tc.setSecurityContext,
				SetReadOnlyRootFilesystem: tc.setSecurityContextReadOnlyRootFilesystem,
			}
			container := entrypointInitContainer(images.EntrypointImage, tc.steps, securityContextConfig, tc.windows)
			if d := cmp.Diff(tc.want, container); d != "" {
				t.Errorf("Diff %s", diff.PrintWantGot(d))
			}
		})
	}
}

func TestUsesWindows(t *testing.T) {
	tcs := []struct {
		name    string
		taskRun *v1.TaskRun
		want    bool
	}{{
		name:    "no pod template",
		taskRun: &v1.TaskRun{Spec: v1.TaskRunSpec{}},
		want:    false,
	}, {
		name:    "pod template w/out node selector",
		taskRun: &v1.TaskRun{Spec: v1.TaskRunSpec{PodTemplate: &pod.Template{Env: []corev1.EnvVar{{Name: "foo", Value: "bar"}}}}},
		want:    false,
	}, {
		name: "uses linux",
		taskRun: &v1.TaskRun{Spec: v1.TaskRunSpec{PodTemplate: &pod.Template{NodeSelector: map[string]string{
			OsSelectorLabel: "linux",
		}}}},
		want: false,
	}, {
		name: "uses windows",
		taskRun: &v1.TaskRun{Spec: v1.TaskRunSpec{PodTemplate: &pod.Template{NodeSelector: map[string]string{
			OsSelectorLabel: "windows",
		}}}},
		want: true,
	}}
	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			got := usesWindows(tc.taskRun)
			if tc.want != got {
				t.Errorf("wanted usesWindows to be %t but was %t", tc.want, got)
			}
		})
	}
}

func Test_artifactsPathReferenced(t *testing.T) {
	tests := []struct {
		name  string
		steps []v1.Step
		want  bool
	}{
		{
			name:  "No Steps",
			steps: []v1.Step{},
			want:  false,
		},
		{
			name: "No Reference",
			steps: []v1.Step{
				{
					Name:    "name",
					Script:  "echo hello",
					Command: []string{"echo", "hello"},
				},
			},
			want: false,
		},
		{
			name: "Reference in Script",
			steps: []v1.Step{
				{
					Name:   "name",
					Script: "echo aaa >> /tekton/steps/step-name/artifacts/provenance.json",
				},
			},
			want: true,
		},
		{
			name: "Reference in Args",
			steps: []v1.Step{
				{
					Name:    "name",
					Command: []string{"cat"},
					Args:    []string{"/tekton/steps/step-name/artifacts/provenance.json"},
				},
			},
			want: true,
		},
		{
			name: "Reference in Command",
			steps: []v1.Step{
				{
					Name:    "name",
					Command: []string{"cat", "/tekton/steps/step-name/artifacts/provenance.json"},
				},
			},
			want: true,
		},
		{
			name: "Reference in Env",
			steps: []v1.Step{
				{
					Name: "name",
					Env: []corev1.EnvVar{
						{
							Name:  "MY_VAR",
							Value: "/tekton/steps/step-name/artifacts/provenance.json",
						},
					},
				},
			},
			want: true,
		},
		{
			name: "Unresolved reference in Script",
			steps: []v1.Step{
				{
					Name:   "name",
					Script: "echo aaa >> $(step.artifacts.path)",
				},
			},
			want: true,
		},
		{
			name: "Unresolved reference in Args",
			steps: []v1.Step{
				{
					Name:    "name",
					Command: []string{"cat"},
					Args:    []string{"$(step.artifacts.path)"},
				},
			},
			want: true,
		},
		{
			name: "Unresolved reference in Command",
			steps: []v1.Step{
				{
					Name:    "name",
					Command: []string{"cat", "$(step.artifacts.path)"},
				},
			},
			want: true,
		},
		{
			name: "Unresolved reference in Env",
			steps: []v1.Step{
				{
					Name: "name",
					Env: []corev1.EnvVar{
						{
							Name:  "MY_VAR",
							Value: "$(step.artifacts.path)",
						},
					},
				},
			},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := artifactsPathReferenced(tt.steps)
			if d := cmp.Diff(tt.want, got); d != "" {
				t.Errorf("Diff %s", diff.PrintWantGot(d))
			}
		})
	}
}

func TestPodBuildWithK8s129(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	ts := v1.TaskSpec{
		Steps: []v1.Step{{
			Name:    "name",
			Image:   "image",
			Command: []string{"cmd"}, // avoid entrypoint lookup.
		}},
		Sidecars: []v1.Sidecar{{
			Name:    "name",
			Image:   "image",
			Command: []string{"cmd"},
		}},
	}
	want := &corev1.PodSpec{
		RestartPolicy: corev1.RestartPolicyNever,
		InitContainers: []corev1.Container{
			entrypointInitContainer(
				images.EntrypointImage,
				[]v1.Step{{Name: "name"}},
				SecurityContextConfig{
					SetSecurityContext:        false,
					SetReadOnlyRootFilesystem: false,
				},
				false /* windows */),
			{
				Name:    "sidecar-name",
				Image:   "image",
				Command: []string{"/tekton/bin/entrypoint"},
				Args: []string{
					"-wait_file",
					"/tekton/downward/ready",
					"-wait_file_content",
					"-post_file",
					"/tekton/run/0/out",
					"-termination_path",
					"/tekton/termination",
					"-step_metadata_dir",
					"/tekton/run/0/status",
					"-entrypoint",
					"cmd",
					"--",
				},
				RestartPolicy: &always,
			},
		},
		Containers: []corev1.Container{{
			Name:    "step-name",
			Image:   "image",
			Command: []string{"/tekton/bin/entrypoint"},
			Args: []string{
				"-wait_file",
				"/tekton/downward/ready",
				"-wait_file_content",
				"-post_file",
				"/tekton/run/0/out",
				"-termination_path",
				"/tekton/termination",
				"-step_metadata_dir",
				"/tekton/run/0/status",
				"-entrypoint",
				"cmd",
				"--",
			},
		}},
	}
	featureFlags := map[string]string{
		"enable-kubernetes-sidecar": "true",
	}
	store := config.NewStore(logtesting.TestLogger(t))
	store.OnConfigChanged(
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
			Data:       featureFlags,
		},
	)
	kubeclient := fakek8s.NewSimpleClientset(
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}},
		&corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{Name: "service-account", Namespace: "default"},
			Secrets: []corev1.ObjectReference{{
				Name: "multi-creds",
			}},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "multi-creds",
				Namespace: "default",
				Annotations: map[string]string{
					"tekton.dev/docker-0": "https://us.gcr.io",
					"tekton.dev/docker-1": "https://docker.io",
					"tekton.dev/git-0":    "github.com",
					"tekton.dev/git-1":    "gitlab.com",
				},
			},
			Type: "kubernetes.io/basic-auth",
			Data: map[string][]byte{
				"username": []byte("foo"),
				"password": []byte("BestEver"),
			},
		},
	)
	fakeDisc, _ := kubeclient.Discovery().(*fakediscovery.FakeDiscovery)
	fakeDisc.FakedServerVersion = &version.Info{
		Major: "1",
		Minor: "29",
	}

	trs := v1.TaskRunSpec{
		TaskSpec: &ts,
	}

	tr := &v1.TaskRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "taskrunName",
			Namespace: "default",
		},
		Spec: trs,
	}

	// No entrypoints should be looked up.
	entrypointCache := fakeCache{}

	builder := Builder{
		Images:          images,
		KubeClient:      kubeclient,
		EntrypointCache: entrypointCache,
	}
	got, err := builder.Build(store.ToContext(t.Context()), tr, ts)
	if err != nil {
		t.Errorf("Pod build failed: %s", err)
	}
	if d := cmp.Diff(want.InitContainers[1].Name, got.Spec.InitContainers[1].Name); d != "" {
		t.Errorf("Pod does not have sidecar in init list: %s", diff.PrintWantGot(d))
	}

	if d := cmp.Diff(want.InitContainers[1].RestartPolicy, got.Spec.InitContainers[1].RestartPolicy); d != "" {
		t.Errorf("Sidecar does not have RestartPolicy Always: %s", diff.PrintWantGot(d))
	}
}
func TestIsNativeSidecarSupport(t *testing.T) {
	tests := []struct {
		name          string
		serverVersion *version.Info
		want          bool
	}{
		{
			name: "Kubernetes version 1.29",
			serverVersion: &version.Info{
				Major: "1",
				Minor: "29",
			},
			want: true,
		},
		{
			name: "Kubernetes version 1.30",
			serverVersion: &version.Info{
				Major: "1",
				Minor: "30",
			},
			want: true,
		},
		{
			name: "Kubernetes version 2.0",
			serverVersion: &version.Info{
				Major: "2",
				Minor: "0",
			},
			want: true,
		},
		{
			name: "Kubernetes version 1.28",
			serverVersion: &version.Info{
				Major: "1",
				Minor: "28",
			},
			want: false,
		},
		{
			name: "Kubernetes version 1.29+",
			serverVersion: &version.Info{
				Major: "1",
				Minor: "29+",
			},
			want: true,
		},
		{
			name: "Kubernetes version 1.28+",
			serverVersion: &version.Info{
				Major: "1",
				Minor: "28+",
			},
			want: false,
		},
		{
			name: "Kubernetes version 0.29",
			serverVersion: &version.Info{
				Major: "0",
				Minor: "29",
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsNativeSidecarSupport(tt.serverVersion); got != tt.want {
				t.Errorf("IsNativeSidecarSupport() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCreateResultsSidecarWithWaitForever(t *testing.T) {
	tests := []struct {
		name                    string
		enableKubernetesSidecar bool
		wantWaitForeverFlag     bool
	}{
		{
			name:                    "Kubernetes sidecar disabled",
			enableKubernetesSidecar: false,
			wantWaitForeverFlag:     false,
		},
		{
			name:                    "Kubernetes sidecar enabled",
			enableKubernetesSidecar: true,
			wantWaitForeverFlag:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Setup test context with feature flags
			store := config.NewStore(logtesting.TestLogger(t))
			featureFlags := map[string]string{
				"results-from": "sidecar-logs",
			}
			if tt.enableKubernetesSidecar {
				featureFlags["enable-kubernetes-sidecar"] = "true"
			}
			store.OnConfigChanged(
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
					Data:       featureFlags,
				},
			)
			always := corev1.ContainerRestartPolicyAlways
			ts := v1.TaskSpec{
				Results: []v1.TaskResult{{
					Name: "result1",
					Type: v1.ResultsTypeString,
				}},
				Steps: []v1.Step{{
					Name:    "name",
					Image:   "image",
					Command: []string{"cmd"}, // avoid entrypoint lookup.
				}},
			}

			// Set up test images
			testImages := pipeline.Images{
				EntrypointImage:        "entrypoint-image",
				ShellImage:             "busybox",
				SidecarLogResultsImage: "sidecar-log-results-image",
				ArtifactTransportImage: "artifact-transport-image",
			}

			kubeclient := fakek8s.NewSimpleClientset(
				&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}},
			)
			fakeDisc, _ := kubeclient.Discovery().(*fakediscovery.FakeDiscovery)
			fakeDisc.FakedServerVersion = &version.Info{
				Major: "1",
				Minor: "29",
			}

			trs := v1.TaskRunSpec{
				TaskSpec: &ts,
			}

			tr := &v1.TaskRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "taskrunName",
					Namespace: "default",
				},
				Spec: trs,
			}

			// No entrypoints should be looked up.
			entrypointCache := fakeCache{}

			builder := Builder{
				Images:          testImages,
				KubeClient:      kubeclient,
				EntrypointCache: entrypointCache,
			}
			got, err := builder.Build(store.ToContext(t.Context()), tr, ts)
			if err != nil {
				t.Errorf("Pod build failed: %s", err)
			}

			// Find the results sidecar container in the appropriate location
			var resultsSidecar *corev1.Container

			// When Kubernetes sidecar is enabled, the sidecar should be in init containers
			// When disabled, it should be in regular containers
			if tt.enableKubernetesSidecar {
				for i, container := range got.Spec.InitContainers {
					if strings.HasPrefix(container.Name, "sidecar-"+pipeline.ReservedResultsSidecarName) {
						resultsSidecar = &got.Spec.InitContainers[i]
						break
					}
				}

				if resultsSidecar == nil {
					t.Fatalf("Results sidecar not found in init containers")
				}

				// Check that the sidecar has RestartPolicy Always
				if resultsSidecar.RestartPolicy == nil || *resultsSidecar.RestartPolicy != always {
					t.Errorf("Results sidecar does not have RestartPolicy Always")
				}
			} else {
				for i, container := range got.Spec.Containers {
					if container.Name == pipeline.ReservedResultsSidecarContainerName {
						resultsSidecar = &got.Spec.Containers[i]
						break
					}
				}

				if resultsSidecar == nil {
					t.Fatalf("Results sidecar not found in containers")
				}

				// When Kubernetes sidecar is disabled, the container shouldn't have a RestartPolicy
				if resultsSidecar.RestartPolicy != nil {
					t.Errorf("Results sidecar should not have RestartPolicy when Kubernetes sidecar is disabled")
				}
			}

			// Check for the kubernetes-sidecar-mode flag
			hasKubernetesSidecarModeFlag := false
			for i := range len(resultsSidecar.Command) - 1 {
				if resultsSidecar.Command[i] == "-kubernetes-sidecar-mode" && resultsSidecar.Command[i+1] == "true" {
					hasKubernetesSidecarModeFlag = true
					break
				}
			}

			// Only check for the flag when it's expected to be present
			if tt.wantWaitForeverFlag {
				if !hasKubernetesSidecarModeFlag {
					t.Errorf("Results sidecar does not have -kubernetes-sidecar-mode flag set")
				}
			} else {
				if hasKubernetesSidecarModeFlag {
					t.Errorf("Results sidecar should not have -kubernetes-sidecar-mode flag set")
				}
			}
		})
	}
}

func TestPodBuild_CompressTerminationMessage(t *testing.T) {
	for _, tc := range []struct {
		desc         string
		featureFlags map[string]string
		wantFlag     bool
	}{
		{
			desc:         "compression enabled with termination-message extraction",
			featureFlags: map[string]string{"enable-termination-message-compression": "true"},
			wantFlag:     true,
		},
		{
			desc:         "compression enabled but sidecar-logs active",
			featureFlags: map[string]string{"enable-termination-message-compression": "true", "results-from": "sidecar-logs"},
			wantFlag:     false,
		},
		{
			desc:         "compression disabled",
			featureFlags: map[string]string{},
			wantFlag:     false,
		},
	} {
		t.Run(tc.desc, func(t *testing.T) {
			names.TestingSeed()
			store := config.NewStore(logtesting.TestLogger(t))
			store.OnConfigChanged(
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
					Data:       tc.featureFlags,
				},
			)
			store.OnConfigChanged(
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
				},
			)
			kubeclient := fakek8s.NewSimpleClientset(
				&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}},
			)
			tr := &v1.TaskRun{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "taskrun-compress",
					Namespace:   "default",
					Annotations: map[string]string{ReleaseAnnotation: fakeVersion},
				},
			}
			ts := v1.TaskSpec{
				Steps: []v1.Step{{
					Name:    "step",
					Image:   "image",
					Command: []string{"cmd"},
				}},
			}

			builder := Builder{
				Images:          images,
				KubeClient:      kubeclient,
				EntrypointCache: fakeCache{},
			}
			got, err := builder.Build(store.ToContext(t.Context()), tr, ts)
			if err != nil {
				t.Fatalf("builder.Build: %v", err)
			}

			stepContainer := got.Spec.Containers[0]
			hasFlag := false
			for _, arg := range stepContainer.Args {
				if arg == "-compress_termination_message=true" {
					hasFlag = true
					break
				}
			}
			if hasFlag != tc.wantFlag {
				t.Errorf("compress_termination_message flag: got %v, want %v; args: %v", hasFlag, tc.wantFlag, stepContainer.Args)
			}
		})
	}
}

func TestReadArtifactCredentials_DockerConfigJSON(t *testing.T) {
	dockerCfg := []byte(`{"auths":{"quay.io":{"auth":"dXNlcjpwYXNz"}}}`)
	kubeclient := fakek8s.NewSimpleClientset(
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      config.ArtifactRegistryCredentialsSecret,
				Namespace: system.Namespace(),
			},
			Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{
				corev1.DockerConfigJsonKey: dockerCfg,
			},
		},
	)

	got, err := readArtifactCredentials(t.Context(), kubeclient)
	if err != nil {
		t.Fatalf("readArtifactCredentials: %v", err)
	}
	if string(got) != string(dockerCfg) {
		t.Errorf("got %q, want %q", string(got), string(dockerCfg))
	}
}

func TestReadArtifactCredentials_LegacyDockerCfg(t *testing.T) {
	dockerCfg := []byte(`{"quay.io":{"auth":"dXNlcjpwYXNz"}}`)
	kubeclient := fakek8s.NewSimpleClientset(
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      config.ArtifactRegistryCredentialsSecret,
				Namespace: system.Namespace(),
			},
			Type: corev1.SecretTypeDockercfg,
			Data: map[string][]byte{
				corev1.DockerConfigKey: dockerCfg,
			},
		},
	)

	got, err := readArtifactCredentials(t.Context(), kubeclient)
	if err != nil {
		t.Fatalf("readArtifactCredentials: %v", err)
	}
	if string(got) != string(dockerCfg) {
		t.Errorf("got %q, want %q", string(got), string(dockerCfg))
	}
}

func TestReadArtifactCredentials_SecretNotFound(t *testing.T) {
	kubeclient := fakek8s.NewSimpleClientset()

	_, err := readArtifactCredentials(t.Context(), kubeclient)
	if err == nil {
		t.Error("expected error for missing secret")
	}
}

func TestReadArtifactCredentials_EmptyData(t *testing.T) {
	kubeclient := fakek8s.NewSimpleClientset(
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      config.ArtifactRegistryCredentialsSecret,
				Namespace: system.Namespace(),
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{},
		},
	)

	_, err := readArtifactCredentials(t.Context(), kubeclient)
	if err == nil {
		t.Error("expected error for secret with no docker config data")
	}
}

func TestPodBuild_ArtifactDockerConfig(t *testing.T) {
	dockerCfg := []byte(`{"auths":{"quay.io":{"auth":"dXNlcjpwYXNz"}}}`)
	kubeclient := fakek8s.NewSimpleClientset(
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      config.ArtifactRegistryCredentialsSecret,
				Namespace: system.Namespace(),
			},
			Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{
				corev1.DockerConfigJsonKey: dockerCfg,
			},
		},
	)

	store := config.NewStore(logtesting.TestLogger(t))
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
		Data: map[string]string{
			"enable-artifacts": "true",
		},
	})
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
	})
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetArtifactStorageConfigName(), Namespace: system.Namespace()},
		Data: map[string]string{
			"enabled":        "true",
			"oci-repository": "quay.io/test/artifacts",
		},
	})

	names.TestingSeed()
	tr := &v1.TaskRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-taskrun",
			Namespace:   "default",
			Annotations: map[string]string{ReleaseAnnotation: fakeVersion},
		},
	}
	ts := v1.TaskSpec{
		Steps: []v1.Step{{
			Name:    "write",
			Image:   "bash",
			Command: []string{"echo", "hello"},
		}},
		Artifacts: &v1.ArtifactDeclarations{
			Outputs: []v1.ArtifactDeclaration{
				{Name: "data", Type: v1.ArtifactTypeContent},
			},
		},
	}

	builder := Builder{
		Images:          images,
		KubeClient:      kubeclient,
		EntrypointCache: fakeCache{},
	}
	got, err := builder.Build(store.ToContext(t.Context()), tr, ts)
	if err != nil {
		t.Fatalf("builder.Build: %v", err)
	}

	foundDockerConfig := false
	for _, c := range got.Spec.Containers {
		if !strings.HasPrefix(c.Name, "step-") {
			continue
		}
		for i, arg := range c.Args {
			if arg == "-artifact_docker_config" && i+1 < len(c.Args) {
				foundDockerConfig = true
				if c.Args[i+1] != pipeline.ArtifactDockerConfigFile {
					t.Errorf("artifact_docker_config value = %q, want file path %q", c.Args[i+1], pipeline.ArtifactDockerConfigFile)
				}
			}
		}
		// Verify creds volume is mounted on step containers.
		foundMount := false
		for _, vm := range c.VolumeMounts {
			if vm.Name == artifactCredsVolumeName {
				foundMount = true
				if !vm.ReadOnly {
					t.Error("artifact creds volume mount should be read-only")
				}
			}
		}
		if !foundMount {
			t.Errorf("expected %s volume mount on container %s", artifactCredsVolumeName, c.Name)
		}
	}
	if !foundDockerConfig {
		t.Error("expected -artifact_docker_config in step args but not found")
	}

	// Verify credentials Secret was created in TaskRun's namespace.
	secretName := artifactCredsSecretPrefix + tr.Name
	secret, err := kubeclient.CoreV1().Secrets(tr.Namespace).Get(t.Context(), secretName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("expected Secret %s to be created: %v", secretName, err)
	}
	if string(secret.Data[artifactCredsKey]) != string(dockerCfg) {
		t.Errorf("secret data = %q, want %q", string(secret.Data[artifactCredsKey]), string(dockerCfg))
	}
	if len(secret.OwnerReferences) == 0 {
		t.Error("expected OwnerReference on credentials Secret")
	}

	// Verify Secret volume exists on the pod.
	foundVolume := false
	for _, v := range got.Spec.Volumes {
		if v.Name == artifactCredsVolumeName {
			foundVolume = true
			if v.Secret == nil || v.Secret.SecretName != secretName {
				t.Errorf("expected Secret volume referencing %s", secretName)
			}
		}
	}
	if !foundVolume {
		t.Errorf("expected %s volume on pod", artifactCredsVolumeName)
	}
}

func TestPodBuild_ArtifactCredsOnlyOnOutputSteps(t *testing.T) {
	dockerCfg := []byte(`{"auths":{"quay.io":{"auth":"dXNlcjpwYXNz"}}}`)
	kubeclient := fakek8s.NewSimpleClientset(
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      config.ArtifactRegistryCredentialsSecret,
				Namespace: system.Namespace(),
			},
			Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{
				corev1.DockerConfigJsonKey: dockerCfg,
			},
		},
	)

	store := config.NewStore(logtesting.TestLogger(t))
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
		Data: map[string]string{
			"enable-artifacts": "true",
		},
	})
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
	})
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetArtifactStorageConfigName(), Namespace: system.Namespace()},
		Data: map[string]string{
			"enabled":        "true",
			"oci-repository": "quay.io/test/artifacts",
		},
	})

	names.TestingSeed()
	tr := &v1.TaskRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-taskrun",
			Namespace:   "default",
			Annotations: map[string]string{ReleaseAnnotation: fakeVersion},
		},
	}
	ts := v1.TaskSpec{
		Steps: []v1.Step{
			{
				Name:    "build",
				Image:   "golang",
				Command: []string{"go", "build"},
			},
			{
				Name:    "push-artifact",
				Image:   "bash",
				Command: []string{"echo", "artifact"},
				Artifacts: &v1.StepArtifacts{
					Outputs: []v1.ArtifactDeclaration{
						{Name: "image", Type: v1.ArtifactTypeContent},
					},
				},
			},
			{
				Name:    "notify",
				Image:   "bash",
				Command: []string{"echo", "done"},
			},
		},
		Artifacts: &v1.ArtifactDeclarations{
			Outputs: []v1.ArtifactDeclaration{
				{Name: "image", Type: v1.ArtifactTypeContent},
			},
		},
	}

	builder := Builder{
		Images:          images,
		KubeClient:      kubeclient,
		EntrypointCache: fakeCache{},
	}
	got, err := builder.Build(store.ToContext(t.Context()), tr, ts)
	if err != nil {
		t.Fatalf("builder.Build: %v", err)
	}

	for _, c := range got.Spec.Containers {
		if !strings.HasPrefix(c.Name, "step-") {
			continue
		}
		hasCredsMount := false
		for _, vm := range c.VolumeMounts {
			if vm.Name == artifactCredsVolumeName {
				hasCredsMount = true
			}
		}
		hasDockerConfigArg := false
		for _, arg := range c.Args {
			if arg == "-artifact_docker_config" {
				hasDockerConfigArg = true
			}
		}
		switch c.Name {
		case "step-push-artifact":
			if !hasCredsMount {
				t.Errorf("step %s should have artifact creds volume mount", c.Name)
			}
			if !hasDockerConfigArg {
				t.Errorf("step %s should have -artifact_docker_config arg", c.Name)
			}
		case "step-build", "step-notify":
			if hasCredsMount {
				t.Errorf("step %s should NOT have artifact creds volume mount", c.Name)
			}
			if hasDockerConfigArg {
				t.Errorf("step %s should NOT have -artifact_docker_config arg", c.Name)
			}
		}
	}
}

func TestPodBuild_ArtifactCredsOnlyOnScriptReferencingOutputPath(t *testing.T) {
	dockerCfg := []byte(`{"auths":{"quay.io":{"auth":"dXNlcjpwYXNz"}}}`)
	kubeclient := fakek8s.NewSimpleClientset(
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      config.ArtifactRegistryCredentialsSecret,
				Namespace: system.Namespace(),
			},
			Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{
				corev1.DockerConfigJsonKey: dockerCfg,
			},
		},
	)

	store := config.NewStore(logtesting.TestLogger(t))
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
		Data:       map[string]string{"enable-artifacts": "true"},
	})
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
	})
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetArtifactStorageConfigName(), Namespace: system.Namespace()},
		Data:       map[string]string{"enabled": "true", "oci-repository": "quay.io/test/artifacts"},
	})

	names.TestingSeed()
	tr := &v1.TaskRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-taskrun",
			Namespace:   "default",
			Annotations: map[string]string{ReleaseAnnotation: fakeVersion},
		},
	}
	ts := v1.TaskSpec{
		Steps: []v1.Step{
			{
				Name:    "prepare",
				Image:   "bash",
				Command: []string{"echo", "setup"},
			},
			{
				Name:   "write",
				Image:  "bash",
				Script: "echo hello > /tekton/artifacts/outputs/data/message.txt",
			},
			{
				Name:    "cleanup",
				Image:   "bash",
				Command: []string{"echo", "done"},
			},
		},
		Artifacts: &v1.ArtifactDeclarations{
			Outputs: []v1.ArtifactDeclaration{
				{Name: "data", Type: v1.ArtifactTypeContent},
			},
		},
	}

	builder := Builder{
		Images:          images,
		KubeClient:      kubeclient,
		EntrypointCache: fakeCache{},
	}
	got, err := builder.Build(store.ToContext(t.Context()), tr, ts)
	if err != nil {
		t.Fatalf("builder.Build: %v", err)
	}

	for _, c := range got.Spec.Containers {
		if !strings.HasPrefix(c.Name, "step-") {
			continue
		}
		hasCredsMount := false
		for _, vm := range c.VolumeMounts {
			if vm.Name == artifactCredsVolumeName {
				hasCredsMount = true
			}
		}
		switch c.Name {
		case "step-write":
			if !hasCredsMount {
				t.Errorf("step %s references output path and should have creds mount", c.Name)
			}
		case "step-prepare", "step-cleanup":
			if hasCredsMount {
				t.Errorf("step %s does NOT reference output path and should NOT have creds mount", c.Name)
			}
		}
	}
}

func TestPodBuild_ArtifactCredsSecretAlreadyExists(t *testing.T) {
	dockerCfg := []byte(`{"auths":{"quay.io":{"auth":"dXNlcjpwYXNz"}}}`)
	secretName := artifactCredsSecretPrefix + "test-taskrun"
	kubeclient := fakek8s.NewSimpleClientset(
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      config.ArtifactRegistryCredentialsSecret,
				Namespace: system.Namespace(),
			},
			Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{
				corev1.DockerConfigJsonKey: dockerCfg,
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      secretName,
				Namespace: "default",
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{
				artifactCredsKey: dockerCfg,
			},
		},
	)

	store := config.NewStore(logtesting.TestLogger(t))
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
		Data: map[string]string{
			"enable-artifacts": "true",
		},
	})
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
	})
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetArtifactStorageConfigName(), Namespace: system.Namespace()},
		Data: map[string]string{
			"enabled":        "true",
			"oci-repository": "quay.io/test/artifacts",
		},
	})

	names.TestingSeed()
	tr := &v1.TaskRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-taskrun",
			Namespace:   "default",
			Annotations: map[string]string{ReleaseAnnotation: fakeVersion},
		},
	}
	ts := v1.TaskSpec{
		Steps: []v1.Step{{
			Name:    "write",
			Image:   "bash",
			Command: []string{"echo", "hello"},
		}},
		Artifacts: &v1.ArtifactDeclarations{
			Outputs: []v1.ArtifactDeclaration{
				{Name: "data", Type: v1.ArtifactTypeContent},
			},
		},
	}

	builder := Builder{
		Images:          images,
		KubeClient:      kubeclient,
		EntrypointCache: fakeCache{},
	}
	got, err := builder.Build(store.ToContext(t.Context()), tr, ts)
	if err != nil {
		t.Fatalf("builder.Build should succeed when Secret already exists: %v", err)
	}

	foundVolume := false
	for _, v := range got.Spec.Volumes {
		if v.Name == artifactCredsVolumeName {
			foundVolume = true
		}
	}
	if !foundVolume {
		t.Errorf("expected %s volume on pod even when Secret already exists", artifactCredsVolumeName)
	}
}

func TestPodBuild_ArtifactNoCredentialsSecret(t *testing.T) {
	kubeclient := fakek8s.NewSimpleClientset(
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}},
	)

	store := config.NewStore(logtesting.TestLogger(t))
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
		Data: map[string]string{
			"enable-artifacts": "true",
		},
	})
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
	})
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetArtifactStorageConfigName(), Namespace: system.Namespace()},
		Data: map[string]string{
			"enabled":        "true",
			"oci-repository": "quay.io/test/artifacts",
		},
	})

	names.TestingSeed()
	tr := &v1.TaskRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-taskrun",
			Namespace:   "default",
			Annotations: map[string]string{ReleaseAnnotation: fakeVersion},
		},
	}
	ts := v1.TaskSpec{
		Steps: []v1.Step{{
			Name:    "write",
			Image:   "bash",
			Command: []string{"echo", "hello"},
		}},
		Artifacts: &v1.ArtifactDeclarations{
			Outputs: []v1.ArtifactDeclaration{
				{Name: "data", Type: v1.ArtifactTypeContent},
			},
		},
	}

	builder := Builder{
		Images:          images,
		KubeClient:      kubeclient,
		EntrypointCache: fakeCache{},
	}
	got, err := builder.Build(store.ToContext(t.Context()), tr, ts)
	if err != nil {
		t.Fatalf("builder.Build: %v", err)
	}

	for _, c := range got.Spec.Containers {
		if !strings.HasPrefix(c.Name, "step-") {
			continue
		}
		for _, arg := range c.Args {
			if arg == "-artifact_docker_config" {
				t.Error("unexpected -artifact_docker_config in step args when no credentials secret configured")
			}
		}
	}
}

func TestPodBuild_ArtifactInlineThresholdWithStorageDisabled(t *testing.T) {
	kubeclient := fakek8s.NewSimpleClientset(
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "default"}},
	)

	store := config.NewStore(logtesting.TestLogger(t))
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetFeatureFlagsConfigName(), Namespace: system.Namespace()},
		Data: map[string]string{
			"enable-artifacts": "true",
		},
	})
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetDefaultsConfigName(), Namespace: system.Namespace()},
	})
	store.OnConfigChanged(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: config.GetArtifactStorageConfigName(), Namespace: system.Namespace()},
		Data: map[string]string{
			"enabled":          "false",
			"inline-threshold": "256",
		},
	})

	names.TestingSeed()
	tr := &v1.TaskRun{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "test-taskrun",
			Namespace:   "default",
			Annotations: map[string]string{ReleaseAnnotation: fakeVersion},
		},
	}
	ts := v1.TaskSpec{
		Steps: []v1.Step{{
			Name:    "write",
			Image:   "bash",
			Command: []string{"echo", "hello"},
		}},
		Artifacts: &v1.ArtifactDeclarations{
			Outputs: []v1.ArtifactDeclaration{
				{Name: "data", Type: v1.ArtifactTypeContent},
			},
		},
	}

	builder := Builder{
		Images:          images,
		KubeClient:      kubeclient,
		EntrypointCache: fakeCache{},
	}
	got, err := builder.Build(store.ToContext(t.Context()), tr, ts)
	if err != nil {
		t.Fatalf("builder.Build: %v", err)
	}

	foundThreshold := false
	for _, c := range got.Spec.Containers {
		if !strings.HasPrefix(c.Name, "step-") {
			continue
		}
		for i, arg := range c.Args {
			if arg == "-artifact_inline_threshold" && i+1 < len(c.Args) {
				foundThreshold = true
				if c.Args[i+1] != "256" {
					t.Errorf("inline threshold = %q, want 256", c.Args[i+1])
				}
			}
		}
	}
	if !foundThreshold {
		t.Error("expected -artifact_inline_threshold in step args when storage disabled but inline-threshold set")
	}
}
