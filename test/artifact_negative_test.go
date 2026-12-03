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

// This file covers the negative and assertion e2e cases for the declarative
// TEP-0192 Artifact API: admission gating by the enable-artifacts feature
// flag, behavior with artifact storage disabled, declared-output enforcement,
// inline-threshold routing, and digest verification on input fetch. It is a
// companion to artifact_declarations_test.go, which covers the positive
// transport paths.
package test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"

	"github.com/tektoncd/pipeline/pkg/apis/config"
	"github.com/tektoncd/pipeline/test/parse"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"knative.dev/pkg/system"
	knativetest "knative.dev/pkg/test"
	"knative.dev/pkg/test/helpers"
)

// withStorageDisabled turns artifact storage fully off while keeping the
// enable-artifacts feature flag on, and returns a restore function. It sets
// enabled=false, clears oci-repository and sets inline-threshold=0: the
// inline threshold works independently of `enabled`, so without zeroing the
// threshold, small artifacts are still delivered inline with storage
// "disabled" (see TestArtifactStorageDisabledInlineOnly). It never touches
// "insecure": setting it to an empty string fails strconv.ParseBool on
// config reload (see withArtifactStorage for the same caveat).
func withStorageDisabled(ctx context.Context, t *testing.T, c *clients) func() {
	t.Helper()

	if err := updateConfigMap(ctx, c.KubeClient, system.Namespace(), config.GetFeatureFlagsConfigName(), requireEnableArtifactsGate); err != nil {
		t.Fatalf("Failed to enable enable-artifacts: %v", err)
	}

	previous := map[string]string{}
	if cm, err := c.KubeClient.CoreV1().ConfigMaps(system.Namespace()).Get(ctx, config.GetArtifactStorageConfigName(), metav1.GetOptions{}); err == nil {
		for _, k := range []string{"enabled", "oci-repository", "inline-threshold"} {
			if v, ok := cm.Data[k]; ok {
				previous[k] = v
			}
		}
	}

	if err := updateConfigMap(ctx, c.KubeClient, system.Namespace(), config.GetArtifactStorageConfigName(), map[string]string{
		"enabled":          "false",
		"oci-repository":   "",
		"inline-threshold": "0",
	}); err != nil {
		t.Fatalf("Failed to disable artifact storage: %v", err)
	}

	return func() {
		restore := map[string]string{}
		for k, v := range previous {
			restore[k] = v
		}
		if _, ok := restore["enabled"]; !ok {
			restore["enabled"] = "false"
		}
		if _, ok := restore["oci-repository"]; !ok {
			restore["oci-repository"] = ""
		}
		if _, ok := restore["inline-threshold"]; !ok {
			restore["inline-threshold"] = "0"
		}
		if err := updateConfigMap(ctx, c.KubeClient, system.Namespace(), config.GetArtifactStorageConfigName(), restore); err != nil {
			t.Logf("Failed to restore artifact storage config: %v", err)
		}
	}
}

// TestArtifactInlineThresholdRouting asserts the storage routing decision
// that examples can only demonstrate: an artifact below the inline threshold
// is stored inline in the TaskRun status, while a larger, poorly
// compressible one is uploaded to the OCI backend.
//
// @test:execution=serial
// @test:reason=modifies config-artifact-storage and feature-flags ConfigMaps
func TestArtifactInlineThresholdRouting(t *testing.T) {
	ctx := t.Context()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	c, namespace := setup(ctx, t)
	knativetest.CleanupOnInterrupt(func() { tearDown(ctx, t, c, namespace) }, t.Logf)
	defer tearDown(ctx, t, c, namespace)

	restore := withArtifactStorage(ctx, t, c, namespace)
	defer restore()

	checkFlagsEnabled := requireAllGates(requireEnableArtifactsGate)
	checkFlagsEnabled(ctx, t, c, namespace)

	// withArtifactStorage sets inline-threshold to "5", which sends every
	// artifact to the registry; raise it so the small artifact inlines. The
	// withArtifactStorage restore reverts this override together with the
	// rest of the storage config.
	if err := updateConfigMap(ctx, c.KubeClient, system.Namespace(), config.GetArtifactStorageConfigName(), map[string]string{
		"inline-threshold": "1024",
	}); err != nil {
		t.Fatalf("Failed to raise inline-threshold: %v", err)
	}

	taskRunName := helpers.ObjectNameForTest(t)
	taskRun := parse.MustParseV1TaskRun(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  taskSpec:
    artifacts:
      outputs:
        - name: small
          type: content
        - name: large
          type: content
    steps:
      - name: write
        image: %s
        script: |
          #!/bin/sh
          set -e
          printf 'small artifact' > $(outputs.small.path)/small.txt
          # 4096 random bytes: poorly compressible, so the gzipped size
          # stays above the 1024-byte threshold
          head -c 4096 /dev/urandom > $(outputs.large.path)/large.bin
`, taskRunName, namespace, getTestImage(busyboxImage)))
	if _, err := c.V1TaskRunClient.Create(ctx, taskRun, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create TaskRun: %v", err)
	}

	if err := WaitForTaskRunState(ctx, c, taskRunName, TaskRunSucceed(taskRunName), "TaskRunSucceed", v1Version); err != nil {
		t.Fatalf("Error waiting for TaskRun to finish: %v", err)
	}

	tr, err := c.V1TaskRunClient.Get(ctx, taskRunName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Couldn't get expected TaskRun %s: %v", taskRunName, err)
	}
	if tr.Status.Artifacts == nil || len(tr.Status.Artifacts.Outputs) != 2 {
		t.Fatalf("expected 2 recorded artifact outputs, got %+v", tr.Status.Artifacts)
	}
	for _, out := range tr.Status.Artifacts.Outputs {
		if len(out.Values) == 0 {
			t.Fatalf("artifact %q recorded without values", out.Name)
		}
		switch out.Name {
		case "small":
			if out.Values[0].Inline == "" {
				t.Errorf("small artifact: expected inline storage in status, got values %+v", out.Values[0])
			}
			if out.Values[0].Ref != nil {
				t.Errorf("small artifact: expected no backend ref, got %+v", out.Values[0].Ref)
			}
		case "large":
			if out.Values[0].Ref == nil {
				t.Errorf("large artifact: expected OCI backend storage, got values %+v", out.Values[0])
			}
			if out.Values[0].Inline != "" {
				t.Errorf("large artifact: expected no inline content, got %d bytes", len(out.Values[0].Inline))
			}
		}
	}
}

// TestArtifactFlagDisabled verifies that artifacts declarations are rejected
// at admission while the enable-artifacts feature flag is off, both on
// create and on update of an already-existing object.
//
// @test:execution=serial
// @test:reason=modifies the feature-flags ConfigMap
func TestArtifactFlagDisabled(t *testing.T) {
	ctx := t.Context()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	c, namespace := setup(ctx, t)
	knativetest.CleanupOnInterrupt(func() { tearDown(ctx, t, c, namespace) }, t.Logf)
	defer tearDown(ctx, t, c, namespace)

	// capture the current flag value and restore it on exit
	previousFlag := "true"
	if cm, err := c.KubeClient.CoreV1().ConfigMaps(system.Namespace()).Get(ctx, config.GetFeatureFlagsConfigName(), metav1.GetOptions{}); err == nil {
		if v, ok := cm.Data["enable-artifacts"]; ok && v != "" {
			previousFlag = v
		}
	}
	defer func() {
		_ = updateConfigMap(ctx, c.KubeClient, system.Namespace(), config.GetFeatureFlagsConfigName(), map[string]string{"enable-artifacts": previousFlag})
	}()

	// start from a known state
	if err := updateConfigMap(ctx, c.KubeClient, system.Namespace(), config.GetFeatureFlagsConfigName(), requireEnableArtifactsGate); err != nil {
		t.Fatalf("Failed to enable enable-artifacts: %v", err)
	}

	// while the flag is on, a task with artifacts declarations is accepted
	existingName := helpers.ObjectNameForTest(t)
	existing := parse.MustParseV1Task(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  artifacts:
    outputs:
      - name: data
        type: content
  steps:
    - name: write
      image: %s
      script: |
        #!/bin/sh
        set -e
        printf 'hello' > $(outputs.data.path)/message.txt
`, existingName, namespace, getTestImage(busyboxImage)))
	created, err := c.V1TaskClient.Create(ctx, existing, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating a task with artifacts while the flag is on should succeed: %v", err)
	}

	// disable the flag
	if err := updateConfigMap(ctx, c.KubeClient, system.Namespace(), config.GetFeatureFlagsConfigName(), map[string]string{"enable-artifacts": "false"}); err != nil {
		t.Fatalf("Failed to disable enable-artifacts: %v", err)
	}

	// creating a new artifacts-declaring task must be rejected
	rejectedName := helpers.ObjectNameForTest(t)
	rejected := parse.MustParseV1Task(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  artifacts:
    outputs:
      - name: data
        type: content
  steps:
    - name: write
      image: %s
      script: |
        #!/bin/sh
        set -e
        printf 'hello' > $(outputs.data.path)/message.txt
`, rejectedName, namespace, getTestImage(busyboxImage)))
	if _, err := c.V1TaskClient.Create(ctx, rejected, metav1.CreateOptions{}); err == nil {
		t.Fatal("creating a task with artifacts while enable-artifacts is off should be rejected, but succeeded")
	} else if !strings.Contains(err.Error(), "enable-artifacts") {
		t.Fatalf("expected the rejection to mention enable-artifacts, got: %v", err)
	}

	// updating the existing task must also be rejected: the webhook
	// re-validates on update, not only on create
	created.Labels = map[string]string{"test.tekton.dev/flag-disabled": "true"}
	if _, err := c.V1TaskClient.Update(ctx, created, metav1.UpdateOptions{}); err == nil {
		t.Fatal("updating a task with artifacts while enable-artifacts is off should be rejected, but succeeded")
	} else if !strings.Contains(err.Error(), "enable-artifacts") {
		t.Fatalf("expected the update rejection to mention enable-artifacts, got: %v", err)
	}
}

// TestArtifactStorageDisabledBinding verifies the behavior of a pipeline
// that binds a content artifact while artifact storage is fully disabled
// (no registry, inline threshold zeroed).
// TEP-0192 specifies that the binding is rejected at admission ("binding is
// the point at which transport is genuinely required"). The admission check
// rejects content artifact bindings when storage is disabled (enabled=false
// and inline threshold zeroed) — for both pipeline-level and task-level;
// this test covers the task-level shape.
// @test:execution=serial
// @test:reason=modifies config-artifact-storage and feature-flags ConfigMaps
func TestArtifactStorageDisabledBinding(t *testing.T) {
	ctx := t.Context()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	c, namespace := setup(ctx, t)
	knativetest.CleanupOnInterrupt(func() { tearDown(ctx, t, c, namespace) }, t.Logf)
	defer tearDown(ctx, t, c, namespace)

	restore := withStorageDisabled(ctx, t, c)
	defer restore()

	pipelineName := helpers.ObjectNameForTest(t)
	pipeline := parse.MustParseV1Pipeline(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  tasks:
    - name: produce
      taskSpec:
        artifacts:
          outputs:
            - name: data
              type: content
        steps:
          - name: write
            image: %s
            script: |
              #!/bin/sh
              set -e
              printf 'hello' > $(outputs.data.path)/message.txt
    - name: consume
      taskSpec:
        artifacts:
          inputs:
            - name: data
        steps:
          - name: read
            image: %s
            script: |
              #!/bin/sh
              set -e
              cat $(inputs.data.path)/message.txt
      artifacts:
        inputs:
          - name: data
            from: tasks.produce.outputs.data
`, pipelineName, namespace, getTestImage(busyboxImage), getTestImage(busyboxImage)))

	// the task-level binding is rejected at admission with an error naming
	// the disabled storage
	_, err := c.V1PipelineClient.Create(ctx, pipeline, metav1.CreateOptions{})
	if err == nil {
		t.Fatalf("expected the task-level binding pipeline to be rejected at admission with storage disabled")
	}
	if !strings.Contains(err.Error(), "content storage is disabled") {
		t.Errorf("expected a storage-disabled admission error, got: %v", err)
	}
}

// TestArtifactStorageDisabledInlineOnly verifies the inline-only mode: with
// storage disabled (no OCI registry) but a nonzero inline threshold, small
// content artifacts are produced, delivered inline through the termination
// message, and recorded in status with no backend ref. The inline threshold
// works independently of the storage `enabled` flag — "storage disabled"
// means "no registry" — and admission accepts bindings in this mode (a
// nonzero inline threshold counts as content storage being available).
//
// @test:execution=serial
// @test:reason=modifies config-artifact-storage and feature-flags ConfigMaps
func TestArtifactStorageDisabledInlineOnly(t *testing.T) {
	ctx := t.Context()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	c, namespace := setup(ctx, t)
	knativetest.CleanupOnInterrupt(func() { tearDown(ctx, t, c, namespace) }, t.Logf)
	defer tearDown(ctx, t, c, namespace)

	restore := withStorageDisabled(ctx, t, c)
	defer restore()

	// re-enable inlining while storage stays disabled
	if err := updateConfigMap(ctx, c.KubeClient, system.Namespace(), config.GetArtifactStorageConfigName(), map[string]string{
		"inline-threshold": "1024",
	}); err != nil {
		t.Fatalf("Failed to set inline-threshold: %v", err)
	}

	taskRunName := helpers.ObjectNameForTest(t)
	taskRun := parse.MustParseV1TaskRun(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  taskSpec:
    artifacts:
      outputs:
        - name: data
          type: content
    steps:
      - name: write
        image: %s
        script: |
          #!/bin/sh
          set -e
          printf 'inline despite disabled storage' > $(outputs.data.path)/message.txt
`, taskRunName, namespace, getTestImage(busyboxImage)))
	if _, err := c.V1TaskRunClient.Create(ctx, taskRun, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create TaskRun: %v", err)
	}

	if err := WaitForTaskRunState(ctx, c, taskRunName, TaskRunSucceed(taskRunName), "TaskRunSucceed", v1Version); err != nil {
		t.Fatalf("Error waiting for TaskRun to succeed: %v", err)
	}

	tr, err := c.V1TaskRunClient.Get(ctx, taskRunName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Couldn't get TaskRun %s: %v", taskRunName, err)
	}
	if tr.Status.Artifacts == nil || len(tr.Status.Artifacts.Outputs) == 0 || len(tr.Status.Artifacts.Outputs[0].Values) == 0 {
		t.Fatalf("expected a recorded artifact output, got %+v", tr.Status.Artifacts)
	}
	if tr.Status.Artifacts.Outputs[0].Values[0].Inline == "" {
		t.Errorf("expected inline delivery with storage disabled, got values %+v", tr.Status.Artifacts.Outputs[0].Values[0])
	}
	if tr.Status.Artifacts.Outputs[0].Values[0].Ref != nil {
		t.Errorf("expected no backend ref with storage disabled, got %+v", tr.Status.Artifacts.Outputs[0].Values[0].Ref)
	}
}

// TestArtifactStorageDisabledProvenanceOnly verifies the TEP-0192
// provenance-only degradation: a task with a content output while artifact
// storage is fully disabled (no registry, inline threshold zeroed) still
// succeeds, the output digest is recorded in the TaskRun status, and nothing
// is uploaded — no backend uri or ref. (With a nonzero inline threshold,
// small artifacts are delivered inline without a registry — see
// TestArtifactStorageDisabledInlineOnly.)
//
// @test:execution=serial
// @test:reason=modifies config-artifact-storage and feature-flags ConfigMaps
func TestArtifactStorageDisabledProvenanceOnly(t *testing.T) {
	ctx := t.Context()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	c, namespace := setup(ctx, t)
	knativetest.CleanupOnInterrupt(func() { tearDown(ctx, t, c, namespace) }, t.Logf)
	defer tearDown(ctx, t, c, namespace)

	restore := withStorageDisabled(ctx, t, c)
	defer restore()

	taskRunName := helpers.ObjectNameForTest(t)
	taskRun := parse.MustParseV1TaskRun(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  taskSpec:
    artifacts:
      outputs:
        - name: data
          type: content
    steps:
      - name: write
        image: %s
        script: |
          #!/bin/sh
          set -e
          printf 'provenance only' > $(outputs.data.path)/message.txt
`, taskRunName, namespace, getTestImage(busyboxImage)))
	if _, err := c.V1TaskRunClient.Create(ctx, taskRun, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create TaskRun: %v", err)
	}

	if err := WaitForTaskRunState(ctx, c, taskRunName, TaskRunSucceed(taskRunName), "TaskRunSucceed", v1Version); err != nil {
		t.Fatalf("Error waiting for TaskRun to succeed: %v", err)
	}

	tr, err := c.V1TaskRunClient.Get(ctx, taskRunName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Couldn't get TaskRun %s: %v", taskRunName, err)
	}
	if tr.Status.Artifacts == nil || len(tr.Status.Artifacts.Outputs) == 0 {
		t.Fatalf("expected the TaskRun to record the output artifact, got none")
	}
	out := tr.Status.Artifacts.Outputs[0]
	if out.Name != "data" {
		t.Fatalf("expected output artifact %q, got %q", "data", out.Name)
	}
	if len(out.Values) != 1 {
		t.Fatalf("expected exactly one recorded value for output %q, got %d", out.Name, len(out.Values))
	}
	val := out.Values[0]
	// provenance-only: the digest of the produced content is recorded...
	if val.Digest["sha256"] == "" {
		t.Errorf("expected a recorded sha256 digest with storage disabled, got none")
	}
	// ...but no backend location, since nothing was uploaded
	if val.Uri != "" || val.Ref != nil {
		t.Errorf("expected no backend uri or ref with storage disabled, got uri %q, ref %+v", val.Uri, val.Ref)
	}
}

// TestArtifactDeclaredOutputNotProduced verifies the enforcement of declared
// artifact outputs: a task that declares a content output but whose step
// writes nothing must fail at the artifact stage, with an error naming the
// missing output.
//
// @test:execution=serial
// @test:reason=modifies config-artifact-storage and feature-flags ConfigMaps
func TestArtifactDeclaredOutputNotProduced(t *testing.T) {
	ctx := t.Context()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	c, namespace := setup(ctx, t)
	knativetest.CleanupOnInterrupt(func() { tearDown(ctx, t, c, namespace) }, t.Logf)
	defer tearDown(ctx, t, c, namespace)

	restore := withArtifactStorage(ctx, t, c, namespace)
	defer restore()

	checkFlagsEnabled := requireAllGates(requireEnableArtifactsGate)
	checkFlagsEnabled(ctx, t, c, namespace)

	taskRunName := helpers.ObjectNameForTest(t)
	taskRun := parse.MustParseV1TaskRun(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  taskSpec:
    artifacts:
      outputs:
        - name: report
          type: content
    steps:
      - name: nothing
        image: %s
        script: |
          #!/bin/sh
          exit 0
`, taskRunName, namespace, getTestImage(busyboxImage)))
	if _, err := c.V1TaskRunClient.Create(ctx, taskRun, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create TaskRun: %v", err)
	}

	// the entrypoint fails the run when a declared output was never written
	if err := WaitForTaskRunState(ctx, c, taskRunName, TaskRunFailed(taskRunName), "TaskRunFailed", v1Version); err != nil {
		t.Fatalf("Error waiting for TaskRun to fail: %v", err)
	}

	tr, err := c.V1TaskRunClient.Get(ctx, taskRunName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Couldn't get TaskRun %s: %v", taskRunName, err)
	}
	// the TaskRun condition only carries the step exit; the entrypoint's
	// error naming the missing output is in the step container logs
	logs, err := getContainerLogsFromPod(ctx, c.KubeClient, tr.Status.PodName, "step-nothing", namespace)
	if err != nil {
		t.Fatalf("Couldn't get step logs for TaskRun %s: %v", taskRunName, err)
	}
	if !strings.Contains(logs, "was not produced") {
		t.Errorf("expected the entrypoint error naming the missing output in step logs, got: %s", logs)
	}
}

// TestArtifactInputDigestMismatch verifies that the artifact-fetch init
// container rejects input content whose digest does not match the recorded
// digest, failing the TaskRun before any step runs.
//
// The consumer's tekton.dev/artifact-inputs annotation is crafted directly:
// it points at the real artifact produced in this test but carries
// the digest of different content. DownloadArtifact verifies the fetched
// bytes against the recorded digest before extracting, so the fetch must fail on the
// mismatch.
//
// @test:execution=serial
// @test:reason=modifies config-artifact-storage and feature-flags ConfigMaps
func TestArtifactInputDigestMismatch(t *testing.T) {
	ctx := t.Context()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	c, namespace := setup(ctx, t)
	knativetest.CleanupOnInterrupt(func() { tearDown(ctx, t, c, namespace) }, t.Logf)
	defer tearDown(ctx, t, c, namespace)

	restore := withArtifactStorage(ctx, t, c, namespace)
	defer restore()

	checkFlagsEnabled := requireAllGates(requireEnableArtifactsGate)
	checkFlagsEnabled(ctx, t, c, namespace)

	// produce a real content artifact; the inline threshold of "5" set by
	// withArtifactStorage sends it to the in-namespace registry, so the
	// recorded value carries a fetchable uri
	producerName := helpers.ObjectNameForTest(t)
	producer := parse.MustParseV1TaskRun(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  taskSpec:
    artifacts:
      outputs:
        - name: data
          type: content
    steps:
      - name: write
        image: %s
        script: |
          #!/bin/sh
          set -e
          printf 'genuine content' > $(outputs.data.path)/message.txt
`, producerName, namespace, getTestImage(busyboxImage)))
	if _, err := c.V1TaskRunClient.Create(ctx, producer, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create producer TaskRun: %v", err)
	}
	if err := WaitForTaskRunState(ctx, c, producerName, TaskRunSucceed(producerName), "TaskRunSucceed", v1Version); err != nil {
		t.Fatalf("Error waiting for producer TaskRun: %v", err)
	}

	ptr, err := c.V1TaskRunClient.Get(ctx, producerName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Couldn't get producer TaskRun %s: %v", producerName, err)
	}
	if ptr.Status.Artifacts == nil || len(ptr.Status.Artifacts.Outputs) == 0 || len(ptr.Status.Artifacts.Outputs[0].Values) == 0 {
		t.Fatalf("producer recorded no artifact output: %+v", ptr.Status.Artifacts)
	}
	uri := ptr.Status.Artifacts.Outputs[0].Values[0].Uri
	if uri == "" {
		t.Fatalf("expected a registry-backed uri for the produced artifact (inline-threshold 5), got values %+v", ptr.Status.Artifacts.Outputs[0].Values[0])
	}

	// craft the consumer's input annotation: the real uri, but the digest
	// of different content
	wrongDigest := fmt.Sprintf("%x", sha256.Sum256([]byte("tampered content")))
	inputsJSON := fmt.Sprintf(`[{"name":"data","path":"/tekton/artifacts/inputs/data","uri":%q,"digest":{"sha256":%q}}]`, uri, wrongDigest)

	consumerName := helpers.ObjectNameForTest(t)
	consumer := parse.MustParseV1TaskRun(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
  annotations:
    tekton.dev/artifact-inputs: %q
spec:
  taskSpec:
    artifacts:
      inputs:
        - name: data
    steps:
      - name: read
        image: %s
        script: |
          #!/bin/sh
          set -e
          cat $(inputs.data.path)/message.txt
`, consumerName, namespace, inputsJSON, getTestImage(busyboxImage)))
	if _, err := c.V1TaskRunClient.Create(ctx, consumer, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create consumer TaskRun: %v", err)
	}

	// the artifact-fetch init container downloads the genuine bytes,
	// verifies them against the wrong digest, and fails the TaskRun
	if err := WaitForTaskRunState(ctx, c, consumerName, TaskRunFailed(consumerName), "TaskRunFailed", v1Version); err != nil {
		t.Fatalf("Error waiting for consumer TaskRun to fail on digest mismatch: %v", err)
	}

	ctr, err := c.V1TaskRunClient.Get(ctx, consumerName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Couldn't get TaskRun %s: %v", consumerName, err)
	}
	// the TaskRun condition only carries the init container exit; the digest
	// mismatch error is in the artifact-fetch container logs
	logs, err := getContainerLogsFromPod(ctx, c.KubeClient, ctr.Status.PodName, "artifact-fetch", namespace)
	if err != nil {
		t.Fatalf("Couldn't get artifact-fetch logs for TaskRun %s: %v", consumerName, err)
	}
	if !strings.Contains(logs, "digest verification failed") {
		t.Errorf("expected a digest verification failure in artifact-fetch logs, got: %s", logs)
	}
}
