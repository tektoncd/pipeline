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
	"strings"
	"testing"
	"time"

	"github.com/tektoncd/pipeline/test/parse"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"knative.dev/pkg/apis"
	knativetest "knative.dev/pkg/test"
	"knative.dev/pkg/test/helpers"
)

// TestArtifactUploadStepTimeout pins the upload-timeout scenario: the
// entrypoint uploads content artifacts after the step
// script finishes, so an unreachable registry makes the upload hang past
// the script's own runtime. The step's timeout must terminate the
// container instead of the run hanging until the kernel times the
// connection out. The per-run annotation override points this run at
// 192.0.2.1:5000 (TEST-NET-1, unroutable: connection attempts hang), so
// the suite's real registry stays untouched.
//
// @test:execution=serial
// @test:reason=modifies config-artifact-storage and feature-flags ConfigMaps
func TestArtifactUploadStepTimeout(t *testing.T) {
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

	prName := "upload-timeout-" + helpers.AppendRandomString("run")
	pipelineRun := parse.MustParseV1PipelineRun(t, fmt.Sprintf(`
metadata:
  name: %s
  namespace: %s
  annotations:
    tekton.dev/artifact-storage-oci-repository: "192.0.2.1:5000/artifacts"
spec:
  pipelineSpec:
    artifacts:
      outputs:
        - name: data
          from: tasks.produce-slow.outputs.data
    tasks:
      - name: produce-slow
        taskSpec:
          artifacts:
            outputs:
              - name: data
                type: content
          steps:
            - name: write
              image: %s
              timeout: 10s
              script: |
                #!/bin/sh
                echo "producing artifact" > $(outputs.data.path)/message.txt
                # script done — the entrypoint's upload to the unroutable
                # repository hangs past this point
`, prName, namespace, getTestImage(busyboxImage)))
	if _, err := c.V1PipelineRunClient.Create(ctx, pipelineRun, metav1.CreateOptions{}); err != nil {
		t.Fatalf("Failed to create PipelineRun: %v", err)
	}

	// The step timeout is the terminator: the run must fail within the
	// bounded wait, not hang through the registry's ~2-minute connect
	// timeouts. The short poll timeout is the hang detector — if the
	// upload ignored the step's context (e.g. ran on a detached
	// context), the run would only die after the kernel times the
	// connection out (~7 minutes), failing this wait.
	if err := WaitForPipelineRunState(ctx, c, prName, 2*time.Minute, PipelineRunFailed(prName), "PipelineRunFailed", v1Version); err != nil {
		t.Fatalf("Error waiting for PipelineRun to fail within the step timeout: %v", err)
	}

	// The failure must be the step timeout, not the upload error: the
	// step's termination result (Reason: TimeoutExceeded) surfaces as the
	// "exceeded the specified timeout limit" step message.
	trs, err := c.V1TaskRunClient.List(ctx, metav1.ListOptions{
		LabelSelector: fmt.Sprintf("tekton.dev/pipelineRun=%s,tekton.dev/pipelineTask=produce-slow", prName),
	})
	if err != nil {
		t.Fatalf("Failed to list producer TaskRuns: %v", err)
	}
	if len(trs.Items) != 1 {
		t.Fatalf("expected exactly one producer TaskRun, got %d", len(trs.Items))
	}
	tr := trs.Items[0]
	failureText := ""
	if cond := tr.Status.GetCondition(apis.ConditionSucceeded); cond != nil {
		failureText = cond.Message
	} else {
		t.Fatalf("producer TaskRun has no condition: %+v", tr.Status)
	}
	for _, step := range tr.Status.Steps {
		if step.Terminated != nil && step.Terminated.Message != "" {
			failureText += " " + step.Terminated.Message
		}
	}
	if !strings.Contains(failureText, "exceeded the specified timeout") {
		t.Errorf("expected the failure to report the step timeout, got: %s", failureText)
	}
}
