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
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"knative.dev/pkg/network"
	"sigs.k8s.io/yaml"
)

// TestTerminationGracePeriodOutlastsDrainWindow pins the termination budget the
// Deployment ships against the drain window the webhook actually runs with.
// cmd/webhook/main.go leaves webhook.Options.GracePeriod unset, so knative.dev/pkg
// drains for network.DefaultDrainTimeout. The kubelet SIGKILLs the container once
// terminationGracePeriodSeconds runs out, so a budget that is not strictly larger
// cuts in-flight admission requests and the kube-apiserver reports "EOF" (#11152).
func TestTerminationGracePeriodOutlastsDrainWindow(t *testing.T) {
	manifest, err := os.ReadFile(filepath.Join("..", "..", "config", "webhook.yaml"))
	if err != nil {
		t.Fatalf("reading config/webhook.yaml: %v", err)
	}

	deployment := findWebhookDeployment(t, manifest)
	if deployment.Spec.Template.Spec.TerminationGracePeriodSeconds == nil {
		t.Fatalf("config/webhook.yaml does not set terminationGracePeriodSeconds; the kubelet would "+
			"apply the %v API default and cut the %v drain window short",
			defaultTerminationGracePeriod, network.DefaultDrainTimeout)
	}

	terminationGrace := time.Duration(*deployment.Spec.Template.Spec.TerminationGracePeriodSeconds) * time.Second
	if terminationGrace <= network.DefaultDrainTimeout {
		t.Errorf("terminationGracePeriodSeconds = %v, want greater than the %v drain window; "+
			"the container would be SIGKILLed mid-drain", terminationGrace, network.DefaultDrainTimeout)
	}
}

// defaultTerminationGracePeriod is the value the kubelet applies when a Pod does
// not set terminationGracePeriodSeconds.
const defaultTerminationGracePeriod = 30 * time.Second

func findWebhookDeployment(t *testing.T, manifest []byte) *appsv1.Deployment {
	t.Helper()

	for _, document := range bytes.Split(manifest, []byte("\n---")) {
		if len(bytes.TrimSpace(document)) == 0 {
			continue
		}

		var deployment appsv1.Deployment
		if err := yaml.Unmarshal(document, &deployment); err != nil {
			t.Fatalf("decoding a document from config/webhook.yaml: %v", err)
		}

		if deployment.Kind == "Deployment" && deployment.Name == "tekton-pipelines-webhook" {
			return &deployment
		}
	}

	t.Fatal("config/webhook.yaml does not define the tekton-pipelines-webhook Deployment")
	return nil
}
