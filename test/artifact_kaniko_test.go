//go:build e2e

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

package test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/tektoncd/pipeline/pkg/apis/config"
	"github.com/tektoncd/pipeline/test/parse"

	"golang.org/x/crypto/bcrypt"

	knativetest "knative.dev/pkg/test"
	"knative.dev/pkg/test/helpers"

	"knative.dev/pkg/system"
)

// The push registry requires basic auth; kaniko receives these credentials
// through the TaskRun's dockerconfig secret (creds-init), NOT through the
// artifact-registry credentials.
const (
	kanikoRegistryUser     = "build-user"
	kanikoRegistryPassword = "build-password"
)

// TestArtifactKanikoPushWithCredentials covers the interaction between the
// artifact transport and step-level docker credentials:
//
// The entrypoint authenticates the artifact transport by pointing
// DOCKER_CONFIG at a config holding only the artifact registry's
// credentials. That environment is inherited by the user's step, and
// DOCKER_CONFIG takes precedence over $HOME/.docker for tools like kaniko
// and ko. The contract under test: a kaniko step that receives its build
// context as a content artifact input, and authenticates its own image
// push with a dockerconfig secret, must build and push successfully while
// the same step's artifacts are uploaded to a different registry.
//
// Registry A (the artifact storage, anonymous) is configured through
// oci.credentialsSecret so the artifact transport authenticates with its
// own config; registry B (the push target) requires basic auth and its
// credentials reach the step only via creds-init ($HOME/.docker). If the
// artifact-transport DOCKER_CONFIG leaks into the step, kaniko cannot find
// registry B's credentials and the push fails.
//
// @test:execution=serial
// @test:reason=modifies config-artifact-storage and feature-flags ConfigMaps
func TestArtifactKanikoPushWithCredentials(t *testing.T) {
	ctx := t.Context()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	c, namespace := setup(ctx, t)
	knativetest.CleanupOnInterrupt(func() { tearDown(ctx, t, c, namespace) }, t.Logf)
	defer tearDown(ctx, t, c, namespace)

	// Registry A: artifact storage target, deployed by the family helper.
	restore := withArtifactStorage(ctx, t, c, namespace)
	defer restore()

	// Give the artifact transport its own credentials: a dockerconfigjson
	// Secret in the system namespace, referenced through
	// oci.credentialsSecret. Registry A is anonymous, so any credentials
	// work for the uploads; what matters is that the entrypoint now writes
	// this config and points DOCKER_CONFIG at it — and that it contains
	// credentials for registry A only.
	artifactCreds := createArtifactRegistryCredentials(ctx, t, c, namespace)
	if err := updateConfigMap(ctx, c.KubeClient, system.Namespace(), config.GetArtifactStorageConfigName(), map[string]string{
		"oci.credentialsSecret": artifactCreds,
	}); err != nil {
		t.Fatalf("Failed to set oci.credentialsSecret: %v", err)
	}

	// Registry B: kaniko's push target, enforcing basic auth. Its
	// credentials are attached to the TaskRun below as a dockerconfig
	// secret; creds-init writes them and the entrypoint copies them into
	// the step's $HOME/.docker.
	pushHost := withAuthRegistry(ctx, t, c, namespace)
	createKanikoPushCredentials(ctx, t, c, namespace, pushHost)

	checkFlagsEnabled := requireAllGates(requireEnableArtifactsGate)
	checkFlagsEnabled(ctx, t, c, namespace)

	produce := parse.MustParseV1Task(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  artifacts:
    outputs:
      - name: source
        type: content
  steps:
    - name: write
      image: %s
      script: |
        mkdir -p $(outputs.source.path)
        cat > $(outputs.source.path)/Dockerfile <<'EOF'
        FROM scratch
        COPY hello.txt /
        EOF
        printf 'hello from a kaniko build' > $(outputs.source.path)/hello.txt
`, helpers.ObjectNameForTest(t), namespace, getTestImage(busyboxImage)))
	if _, err := c.V1TaskClient.Create(ctx, produce, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create producer Task: %v", err)
	}

	build := parse.MustParseV1Task(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  artifacts:
    inputs:
      - name: source
  steps:
    - name: build-and-push
      image: %s
      # kaniko's image ships DOCKER_CONFIG=/kaniko/.docker, which it expects
      # the user to populate. Point it at the directory where the entrypoint
      # copies the TaskRun's dockerconfig credentials (creds-init ->
      # $HOME/.docker): the step's own DOCKER_CONFIG must keep working while
      # the artifact transport authenticates with its own config.
      env:
        - name: DOCKER_CONFIG
          value: /root/.docker
      args:
        - --dockerfile=$(inputs.source.path)/Dockerfile
        - --context=$(inputs.source.path)
        - --destination=%s/kaniko-built:latest
        - --insecure
        # kaniko's container detection does not recognise cgroup v2 nodes
        # and refuses to run without --force.
        - --force
`, helpers.ObjectNameForTest(t), namespace, getTestImage(kanikoImage), pushHost))
	if _, err := c.V1TaskClient.Create(ctx, build, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create kaniko Task: %v", err)
	}

	pipeline := parse.MustParseV1Pipeline(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  tasks:
    - name: produce
      taskRef:
        name: %s
    - name: build
      taskRef:
        name: %s
      artifacts:
        inputs:
          - name: source
            from: tasks.produce.outputs.source
`, helpers.ObjectNameForTest(t), namespace, produce.Name, build.Name))
	if _, err := c.V1PipelineClient.Create(ctx, pipeline, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create Pipeline: %v", err)
	}

	prName := helpers.ObjectNameForTest(t)
	pr := parse.MustParseV1PipelineRun(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  pipelineRef:
    name: %s
`, prName, namespace, pipeline.Name))
	if _, err := c.V1PipelineRunClient.Create(ctx, pr, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create PipelineRun: %v", err)
	}

	if err := WaitForPipelineRunState(ctx, c, prName, timeout, PipelineRunSucceed(prName), "PipelineRunSucceeded", v1Version); err != nil {
		t.Fatalf("Error waiting for PipelineRun to finish: %v", err)
	}

	// The producer's TaskRun status must record the source artifact,
	// uploaded to the OCI backend and digest-addressed.
	prodTRs, err := c.V1TaskRunClient.List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("tekton.dev/pipelineRun=%s,tekton.dev/pipelineTask=produce", prName),
	})
	if err != nil {
		t.Fatalf("Failed to list produce TaskRuns: %v", err)
	}
	if len(prodTRs.Items) != 1 {
		t.Fatalf("expected exactly one produce TaskRun, got %d", len(prodTRs.Items))
	}
	if prodTRs.Items[0].Status.Artifacts == nil || len(prodTRs.Items[0].Status.Artifacts.Outputs) == 0 {
		t.Fatalf("expected the producer TaskRun to record an output artifact, got none")
	}
	if gotURI := prodTRs.Items[0].Status.Artifacts.Outputs[0].Values[0].Uri; !strings.Contains(gotURI, "@sha256:") {
		t.Errorf("expected the recorded artifact URI to be digest-addressed, got %q", gotURI)
	}
}

// createArtifactRegistryCredentials creates a dockerconfigjson Secret in
// the system namespace holding credentials for the artifact registry
// (registry A), and returns its name.
func createArtifactRegistryCredentials(ctx context.Context, t *testing.T, c *clients, namespace string) string {
	t.Helper()

	host := fmt.Sprintf("registry.%s.svc.cluster.local:5000", namespace)
	name := "artifact-registry-creds-" + helpers.AppendRandomString("5")
	data := dockerConfigJSON(t, host, "artifact-user", "artifact-pass")

	if _, err := c.KubeClient.CoreV1().Secrets(system.Namespace()).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: name},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: data},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create artifact registry credentials secret: %v", err)
	}
	return name
}

// createKanikoPushCredentials creates the dockerconfigjson Secret carrying
// registry B's credentials. Its tekton.dev/docker-0 annotation makes
// creds-init inject it into the TaskRun's pods; the entrypoint copies it
// into the step's $HOME/.docker, where kaniko finds it once DOCKER_CONFIG
// does not point elsewhere.
func createKanikoPushCredentials(ctx context.Context, t *testing.T, c *clients, namespace, host string) {
	t.Helper()

	data := dockerConfigJSON(t, host, kanikoRegistryUser, kanikoRegistryPassword)
	if _, err := c.KubeClient.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      "kaniko-push-creds",
			Annotations: map[string]string{
				"tekton.dev/docker-0": host,
			},
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: data},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create kaniko push credentials secret: %v", err)
	}

	// creds-init only reads secrets linked to the TaskRun's service account;
	// attach the secret to the namespace default account the TaskRuns use.
	sa, err := c.KubeClient.CoreV1().ServiceAccounts(namespace).Get(ctx, "default", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Failed to get the default ServiceAccount: %v", err)
	}
	sa.Secrets = append(sa.Secrets, corev1.ObjectReference{Name: "kaniko-push-creds"})
	if _, err := c.KubeClient.CoreV1().ServiceAccounts(namespace).Update(ctx, sa, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("Failed to link the push credentials to the default ServiceAccount: %v", err)
	}
}

// dockerConfigJSON renders a dockerconfigjson payload for one registry.
func dockerConfigJSON(t *testing.T, host, username, password string) []byte {
	t.Helper()

	cfg := map[string]any{
		"auths": map[string]any{
			host: map[string]string{
				"username": username,
				"password": password,
				"auth":     base64.StdEncoding.EncodeToString([]byte(username + ":" + password)),
			},
		},
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("Failed to render dockerconfigjson: %v", err)
	}
	return data
}

// withAuthRegistry deploys a registry:2 requiring basic auth (htpasswd) in
// the given namespace and returns its in-cluster host. Only the user
// declared above can push to or pull from it, so a step without those
// credentials fails its push with 401.
func withAuthRegistry(ctx context.Context, t *testing.T, c *clients, namespace string) string {
	t.Helper()

	hash, err := bcrypt.GenerateFromPassword([]byte(kanikoRegistryPassword), bcrypt.DefaultCost)
	if err != nil {
		t.Fatalf("Failed to hash the registry password: %v", err)
	}
	if _, err := c.KubeClient.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "kaniko-registry-auth"},
		Data:       map[string][]byte{"htpasswd": []byte(kanikoRegistryUser + ":" + string(hash))},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create the auth registry htpasswd secret: %v", err)
	}

	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "kaniko-registry"},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "kaniko-registry"},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": "kaniko-registry"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "kaniko-registry",
						Image: getTestImage(registryImage),
						Env: []corev1.EnvVar{
							{Name: "REGISTRY_AUTH", Value: "htpasswd"},
							{Name: "REGISTRY_AUTH_HTPASSWD_REALM", Value: "Registry Realm"},
							{Name: "REGISTRY_AUTH_HTPASSWD_PATH", Value: "/auth/htpasswd"},
						},
						VolumeMounts: []corev1.VolumeMount{{
							Name:      "auth",
							MountPath: "/auth",
							ReadOnly:  true,
						}},
					}},
					Volumes: []corev1.Volume{{
						Name: "auth",
						VolumeSource: corev1.VolumeSource{
							Secret: &corev1.SecretVolumeSource{
								SecretName: "kaniko-registry-auth",
							},
						},
					}},
				},
			},
		},
	}
	if _, err := c.KubeClient.AppsV1().Deployments(namespace).Create(ctx, deployment, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create the auth registry deployment: %v", err)
	}
	if err := WaitForDeploymentState(ctx, c, deployment.Name, namespace, func(d *appsv1.Deployment) (bool, error) {
		var replicas int32 = 1
		if d.Spec.Replicas != nil {
			replicas = *d.Spec.Replicas
		}
		return d.Status.ReadyReplicas == replicas, nil
	}, "DeploymentPodRunning"); err != nil {
		t.Fatalf("Error waiting for the auth registry Deployment to be ready: %v", err)
	}

	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "kaniko-registry"},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{Name: "registry", Port: 5000}},
			Selector: map[string]string{
				"app": "kaniko-registry",
			},
		},
	}
	if _, err := c.KubeClient.CoreV1().Services(namespace).Create(ctx, service, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create the auth registry service: %v", err)
	}

	return fmt.Sprintf("kaniko-registry.%s.svc.cluster.local:5000", namespace)
}
