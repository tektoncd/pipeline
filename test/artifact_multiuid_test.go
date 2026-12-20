// Copyright © 2026 The Tekton Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package test

import (
	"context"
	"fmt"
	"testing"

	"github.com/tektoncd/pipeline/pkg/apis/config"
	"github.com/tektoncd/pipeline/test/parse"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"knative.dev/pkg/system"
	knativetest "knative.dev/pkg/test"
	"knative.dev/pkg/test/helpers"
)

// TestArtifactInlineBudgetMultiUID pins the multi-UID inline budget case:
// the entrypoint tracks the cumulative inline size in
// /tekton/artifacts/.inline-budget, shared by every step of the TaskRun.
// The budget file is written by whichever step inlines first; a later
// step running as a different UID (per-step securityContext.runAsUser)
// must still be able to read and update it. A regression of the file's
// mode or ownership fails the second step with permission denied — even
// when that step produces no artifact — so both steps inlining their
// artifacts is the regression signal.
//
// @test:execution=serial
// @test:reason=modifies config-artifact-storage and feature-flags ConfigMaps
func TestArtifactInlineBudgetMultiUID(t *testing.T) {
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
	// artifact to the registry; raise it so both tiny artifacts inline —
	// only then does the budget file get written and read across the UID
	// boundary. The withArtifactStorage restore reverts this override
	// together with the rest of the storage config.
	if err := updateConfigMap(ctx, c.KubeClient, system.Namespace(), config.GetArtifactStorageConfigName(), map[string]string{
		"inline-threshold": "1024",
	}); err != nil {
		t.Fatalf("Failed to raise inline-threshold: %v", err)
	}

	prName := helpers.AppendRandomString("multi-uid-inline")
	pipelineRun := parse.MustParseV1PipelineRun(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
spec:
  pipelineSpec:
    artifacts:
      outputs:
        - name: data-from-step1
          from: tasks.multi-uid-producer.outputs.data-from-step1
        - name: data-from-step2
          from: tasks.multi-uid-producer.outputs.data-from-step2
    tasks:
      - name: multi-uid-producer
        taskSpec:
          artifacts:
            outputs:
              - name: data-from-step1
                type: content
              - name: data-from-step2
                type: content
          steps:
            - name: produce-as-uid-1000
              image: %s
              securityContext:
                runAsUser: 1000
              script: |
                #!/bin/sh
                echo "artifact from UID $(id -u)" > $(outputs.data-from-step1.path)/message.txt
            - name: produce-as-uid-2000
              image: %s
              securityContext:
                runAsUser: 2000
              # This step runs as a DIFFERENT UID: its entrypoint must be
              # able to read and update the inline budget file created by
              # the previous step before inlining its own artifact.
              script: |
                #!/bin/sh
                echo "artifact from UID $(id -u)" > $(outputs.data-from-step2.path)/report.txt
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
                cat "$(inputs.data.path)/message.txt"
        artifacts:
          inputs:
            - name: data
              from: tasks.multi-uid-producer.outputs.data-from-step1
`, prName, namespace, getTestImage(busyboxImage), getTestImage(busyboxImage), getTestImage(busyboxImage)))
	if _, err := c.V1PipelineRunClient.Create(ctx, pipelineRun, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create PipelineRun: %v", err)
	}

	if err := WaitForPipelineRunState(ctx, c, prName, timeout, PipelineRunSucceed(prName), "PipelineRunSucceed", v1Version); err != nil {
		t.Fatalf("Error waiting for PipelineRun to finish: %v", err)
	}

	// Both steps' artifacts must be recorded inline: the second step's
	// entrypoint read and updated the budget file created by the first
	// step's UID, then inlined its own artifact on top of it.
	prodTRs, err := c.V1TaskRunClient.List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("tekton.dev/pipelineRun=%s,tekton.dev/pipelineTask=multi-uid-producer", prName),
	})
	if err != nil {
		t.Fatalf("Failed to list producer TaskRuns: %v", err)
	}
	if len(prodTRs.Items) != 1 {
		t.Fatalf("expected exactly one producer TaskRun, got %d", len(prodTRs.Items))
	}
	tr := prodTRs.Items[0]
	if tr.Status.Artifacts == nil || len(tr.Status.Artifacts.Outputs) != 2 {
		t.Fatalf("expected 2 recorded artifact outputs, got %+v", tr.Status.Artifacts)
	}
	recorded := map[string]bool{}
	for _, out := range tr.Status.Artifacts.Outputs {
		if len(out.Values) == 0 {
			t.Fatalf("artifact %q recorded without values", out.Name)
		}
		recorded[out.Name] = true
		if out.Values[0].Inline == "" {
			t.Errorf("artifact %q: expected inline storage in status, got values %+v", out.Name, out.Values[0])
		}
		if out.Values[0].Ref != nil {
			t.Errorf("artifact %q: expected no backend ref below the inline threshold, got %+v", out.Name, out.Values[0].Ref)
		}
	}
	for _, name := range []string{"data-from-step1", "data-from-step2"} {
		if !recorded[name] {
			t.Errorf("artifact %q missing from the TaskRun status outputs", name)
		}
	}
}
