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
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// withZot deploys an in-cluster Zot registry in the given namespace and
// waits for it to become ready. Zot is a lightweight OCI registry
// implementing the full OCI distribution spec v1.1 — including the
// referrers API — which the plain docker registry used by withRegistry
// does not support. It serves plain HTTP on port 5000 using the default
// configuration baked into the image, so content stored here must be
// accessed with insecure: "true" in config-artifact-storage.
//
// Zot publishes per-architecture images only; when adding tests that
// depend on it, list them in initExcludedTests for architectures
// without a published Zot image (currently s390x and ppc64le).
func withZot(ctx context.Context, t *testing.T, c *clients, namespace string) {
	t.Helper()

	deployment := getZotDeployment(namespace)
	if _, err := c.KubeClient.AppsV1().Deployments(namespace).Create(ctx, deployment, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create the Zot registry deployment: %v", err)
	}
	if err := WaitForDeploymentState(ctx, c, deployment.Name, namespace, func(d *appsv1.Deployment) (bool, error) {
		var replicas int32 = 1
		if d.Spec.Replicas != nil {
			replicas = *d.Spec.Replicas
		}
		return d.Status.ReadyReplicas == replicas, nil
	}, "DeploymentPodRunning"); err != nil {
		t.Fatalf("Error waiting for Deployment %q to be ready: %v", deployment.Name, err)
	}

	service := getZotService(namespace)
	if _, err := c.KubeClient.CoreV1().Services(namespace).Create(ctx, service, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create the Zot registry service: %v", err)
	}
}

func getZotDeployment(namespace string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      "zot",
		},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					"app": "zot",
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app": "zot",
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:  "zot",
						Image: getTestImage(zotImage),
						Ports: []corev1.ContainerPort{{
							Name:          "zot",
							ContainerPort: 5000,
						}},
						// Zot is ready to serve as soon as the OCI
						// distribution endpoint responds; depending on
						// pod availability alone would let a
						// crash-looping registry count as ready.
						ReadinessProbe: &corev1.Probe{
							ProbeHandler: corev1.ProbeHandler{
								HTTPGet: &corev1.HTTPGetAction{
									Path: "/v2/",
									Port: intstr.FromInt32(5000),
								},
							},
						},
					}},
				},
			},
		},
	}
}

func getZotService(namespace string) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      "zot",
		},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{
				{Name: "zot", Port: 5000},
			},
			Selector: map[string]string{
				"app": "zot",
			},
		},
	}
}
