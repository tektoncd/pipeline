<!--
---
linkTitle: "Monitor and debug TaskRuns"
weight: 202
---
-->

# Monitor and debug `TaskRun`s

This page covers what you can observe and control while a `TaskRun` executes: the `status`
field, step and result monitoring, the pending state, cancellation and debugging.

<!-- toc -->
- [`TaskRun` status](#taskrun-status)
  - [The `status` field](#the-status-field)
  - [Pod Warning Event fallback](#pod-warning-event-fallback)
- [Monitoring execution status](#monitoring-execution-status)
  - [Monitoring `Steps`](#monitoring-steps)
  - [Steps](#steps)
  - [Monitoring `Results`](#monitoring-results)
- [Pending `TaskRun`s](#pending-taskruns)
- [Cancelling a `TaskRun`](#cancelling-a-taskrun)
- [Debugging a `TaskRun`](#debugging-a-taskrun)
  - [Breakpoint on Failure](#breakpoint-on-failure)
  - [Breakpoint before step](#breakpoint-before-step)
  - [Debug Environment](#debug-environment)
<!-- /toc -->

## `TaskRun` status
The `status` field defines the observed state of `TaskRun`
### The `status` field
- Required:
  - `status` - The most relevant information about the TaskRun's state. This field includes:
  <!-- wokeignore:rule=master -->
    - `status.conditions`, which contains the latest observations of the `TaskRun`'s state. [See here](https://github.com/kubernetes/community/blob/master/contributors/devel/sig-architecture/api-conventions.md#typical-status-properties) for information on typical status properties.
  - `podName` - Name of the pod containing the containers responsible for executing this `task`'s `step`s.
  - `startTime` - The time at which the `TaskRun` began executing, conforms to [RFC3339](https://tools.ietf.org/html/rfc3339) format.
  - `completionTime` - The time at which the `TaskRun` finished executing, conforms to [RFC3339](https://tools.ietf.org/html/rfc3339) format.
  - [`taskSpec`](tasks.md#configuring-a-task) - `TaskSpec` defines the desired state of the `Task` executed via the `TaskRun`.

- Optional:
  - `results` - List of results written out by the `task`'s containers.

  - `provenance` - Provenance contains metadata about resources used in the `TaskRun` such as the source from where a remote `task` definition was fetched. It carries minimum amount of metadata in `TaskRun` `status` so that `Tekton Chains` can utilize it for provenance, its two subfields are:
    - `refSource`: the source from where a remote `Task` definition was fetched.
    - `featureFlags`: Identifies the feature flags used during the `TaskRun`.
  - `steps` - Contains the `state` of each `step` container.
    - `steps[].terminationReason` - When the step is terminated, it stores the step's final state.
  - `retriesStatus` - Contains the history of `TaskRun`'s `status` in case of a retry in order to keep record of failures. No `status` stored within `retriesStatus` will have any `date` within as it is redundant.

  - [`sidecars`](tasks.md#using-a-sidecar-in-a-task) - This field is a list. The list has one entry per `sidecar` in the manifest. Each entry represents the imageid of the corresponding sidecar.
  - `spanContext` - Contains tracing span context fields.

### Pod Warning Event fallback

When the `surface-pod-events` feature flag is enabled, Tekton can copy the
latest Warning Event for a Pending TaskRun Pod into the TaskRun's `Succeeded`
condition. This is a fallback: a useful current Pod or container diagnosis
always takes precedence.

The controller does not watch or cache Kubernetes Events. For an eligible Pod,
it Lists Warning Events immediately and retries an empty result after 5 seconds
and 30 seconds, for at most three Lists per Pod UID during one controller
process lifetime. Events remain best-effort, so a warning created after the
last attempt can be missed. A controller restart can start a new bounded set of
attempts.

Surfaced messages begin with `Last observed Pod warning:`. Internally, Tekton
retains the message only while it can associate it with the current TaskRun UID
and Pod UID. This prevents a replacement Pod with the same name from inheriting
an older Pod's warning.


## Monitoring execution status

As your `TaskRun` executes, its `status` field accumulates information on the execution of each `Step`
as well as the `TaskRun` as a whole. This information includes start and stop times, exit codes, the
fully-qualified name of the container image, and the corresponding digest.

**Note:** If any `Pods` have been [`OOMKilled`](https://kubernetes.io/docs/tasks/administer-cluster/out-of-resource/)
by Kubernetes, the `TaskRun` is marked as failed even if its exit code is 0.

When a `TaskRun` fails due to a pod-level issue, the `reason` field in the `Succeeded` condition
indicates the specific failure type:

| Reason | Description |
|--------|-------------|
| `PodEvicted` | The pod was evicted by Kubernetes (e.g. ephemeral storage limit exceeded). |
| `InitContainerOOM` | An internal Tekton init container (`prepare`, `place-scripts`, `working-dir-initializer`) was terminated due to an out-of-memory condition. |
| `InitContainerFailed` | An internal Tekton init container failed (e.g. node memory pressure caused the container runtime to kill it). |
| `StepOOM` | A step container was terminated due to an out-of-memory condition (`OOMKilled`). |
| `StepFailed` | A step container exited with a non-zero exit code (not OOM). |
| `SidecarOOM` | A sidecar container was terminated due to an out-of-memory condition (`OOMKilled`). |
| `SidecarFailed` | A sidecar container exited with a non-zero exit code (not OOM). |
| `Failed` | Default fallback for other failures. |

The following example shows the `status` field of a `TaskRun` that has executed successfully:

```yaml
completionTime: "2019-08-12T18:22:57Z"
conditions:
  - lastTransitionTime: "2019-08-12T18:22:57Z"
    message: All Steps have completed executing
    reason: Succeeded
    status: "True"
    type: Succeeded
podName: status-taskrun-pod
startTime: "2019-08-12T18:22:51Z"
steps:
  - container: step-hello
    imageID: docker-pullable://busybox@sha256:895ab622e92e18d6b461d671081757af7dbaa3b00e3e28e12505af7817f73649
    name: hello
    terminationReason: Completed
    terminated:
      containerID: docker://d5a54f5bbb8e7a6fd3bc7761b78410403244cf4c9c5822087fb0209bf59e3621
      exitCode: 0
      finishedAt: "2019-08-12T18:22:56Z"
      reason: Completed
      startedAt: "2019-08-12T18:22:54Z"
  ```

The following tables shows how to read the overall status of a `TaskRun`:

| `status` | `reason`               | `message`                                                         | `completionTime` is set |                                                                                       Description |
|:---------|:-----------------------|:------------------------------------------------------------------|:-----------------------:|--------------------------------------------------------------------------------------------------:|
| Unknown  | Started                | n/a                                                               |           No            |                                            The TaskRun has just been picked up by the controller. |
| Unknown  | Pending                | n/a                                                               |           No            |                                                The TaskRun is waiting on a Pod in status Pending. |
| Unknown  | Running                | n/a                                                               |           No            |                                   The TaskRun has been validated and started to perform its work. |
| Unknown  | TaskRunCancelled       | n/a                                                               |           No            |               The user requested the TaskRun to be cancelled. Cancellation has not been done yet. |
| True     | Succeeded              | n/a                                                               |           Yes           |                                                               The TaskRun completed successfully. |
| False    | Failed                 | n/a                                                               |           Yes           |                                               The TaskRun failed because one of the steps failed. |
| False    | \[Error message\]      | n/a                                                               |           No            | The TaskRun encountered a non-permanent error, and it's still running. It may ultimately succeed. |
| False    | \[Error message\]      | n/a                                                               |           Yes           |                                   The TaskRun failed with a permanent error (usually validation). |
| False    | TaskRunCancelled       | n/a                                                               |           Yes           |                                                           The TaskRun was cancelled successfully. |
| False    | TaskRunCancelled       | TaskRun cancelled as the PipelineRun it belongs to has timed out. |           Yes           |                                      The TaskRun was cancelled because the PipelineRun timed out. |
| False    | TaskRunTimeout         | n/a                                                               |           Yes           |                                                                            The TaskRun timed out. |
| False    | TaskRunImagePullFailed | n/a                                                               |           Yes           |                      The TaskRun failed due to one of its steps not being able to pull the image. |
| False    | FailureIgnored         | n/a                                                               |           Yes           |                                                   The TaskRun failed but the failure was ignored. |

When a `TaskRun` changes status, [events](events.md#events-in-taskruns) are triggered accordingly.

The name of the `Pod` owned by a `TaskRun`  is univocally associated to the owning resource.
If a `TaskRun` resource is deleted and created with the same name, the child `Pod` will be created with the same name
as before. The base format of the name is `<taskrun-name>-pod`. The name may vary according to the logic of
[`kmeta.ChildName`](https://pkg.go.dev/github.com/knative/pkg/kmeta#ChildName). In case of retries of a `TaskRun`
triggered by the `PipelineRun` controller, the base format of the name is `<taskrun-name>-pod-retry<N>` starting from
the first retry.

Some examples:

| `TaskRun` Name                                                             | `Pod` Name                                                      |
|----------------------------------------------------------------------------|-----------------------------------------------------------------|
| task-run                                                                   | task-run-pod                                                    |
| task-run-0123456789-0123456789-0123456789-0123456789-0123456789-0123456789 | task-run-0123456789-01234560d38957287bb0283c59440df14069f59-pod |


### Monitoring `Steps`

If multiple `Steps` are defined in the `Task` invoked by the `TaskRun`, you can monitor their execution
status in the `status.steps` field using the following command, where `<name>` is the name of the target
`TaskRun`:

```bash
kubectl get taskrun <name> -o yaml
```

A snapshot of the Task spec used to instantiate the TaskRun is included in
`status.taskSpec`. Documentation-only `description` fields are omitted by default.
See [Status spec descriptions](additional-configs.md#status-spec-descriptions) for
retention settings and how to find the original descriptions.

### Steps

The corresponding statuses appear in the `status.steps` list in the order in which the `Steps` have been
specified in the `Task` definition.

### Monitoring `Results`

If one or more `results` fields have been specified in the invoked `Task`, the `TaskRun's` execution
status will include a `Task Results` section, in which the `Results` appear verbatim, including original
line returns and whitespace. For example:

```yaml
Status:
  # […]
  Steps:
  # […]
  Task Results:
    Name:   current-date-human-readable
    Value:  Thu Jan 23 16:29:06 UTC 2020

    Name:   current-date-unix-timestamp
    Value:  1579796946

```

## Pending `TaskRun`s

You can create a `TaskRun` in a pending state so that it does not start execution immediately.
This is useful for:

- **External scheduling**: Create TaskRuns in advance and start them based on external triggers
- **Approval workflows**: Require manual approval before task execution
- **Resource management**: Queue tasks and start them when resources are available
- **Batch operations**: Create multiple TaskRuns and start them simultaneously

When pending:

- The `TaskRun` is created but no Pod is created
- `status.startTime` is not set
- The condition is set to `Unknown` with reason `TaskRunPending`
- Clearing `spec.status` (or setting it to empty) starts execution
- Setting `spec.status: TaskRunCancelled` cancels without running
- The timeout clock does not start while the TaskRun is pending because `HasTimedOut()` returns false when `status.startTime` is unset. The timeout begins only after pending is cleared and `status.startTime` is set.

**Note:** A `TaskRun` can only be marked "pending" before it has started; this setting is invalid after the `TaskRun` has started.

To create a pending `TaskRun`, set `.spec.status` to `TaskRunPending`:

```yaml
apiVersion: tekton.dev/v1 # or tekton.dev/v1beta1
kind: TaskRun
metadata:
  name: my-taskrun
spec:
  taskRef:
    name: my-task
  status: "TaskRunPending"
```

To start the TaskRun, clear the `.spec.status` field. Alternatively, update the value to `TaskRunCancelled` to cancel it.

## Cancelling a `TaskRun`

To cancel a `TaskRun` that's currently executing, update its status to mark it as cancelled.

When you cancel a TaskRun, the running pod associated with that `TaskRun` is deleted. This
means that the logs of the `TaskRun` are not preserved. The deletion of the `TaskRun` pod is necessary
in order to stop `TaskRun` step containers from running.

**Note: if `keep-pod-on-cancel` is set to
`"true"` in the `feature-flags`,  the pod associated with that `TaskRun` will not be deleted**

Example of cancelling a `TaskRun`:

```yaml
apiVersion: tekton.dev/v1 # or tekton.dev/v1beta1
kind: TaskRun
metadata:
  name: go-example-git
spec:
  # […]
  status: "TaskRunCancelled"
```


## Debugging a `TaskRun`

### Breakpoint on Failure

TaskRuns can be halted on failure for troubleshooting by providing the following spec patch as seen below.

```yaml
spec:
  debug:
    breakpoints:
      onFailure: "enabled"
```

### Breakpoint before step

If you want to set a breakpoint before the step is executed, you can add the step name to the `beforeSteps` field in the following way:

```yaml
spec:
  debug:
    breakpoints:
      beforeSteps: 
        - {{ stepName }}
```

Upon failure of a step, the TaskRun Pod execution is halted. If this TaskRun Pod continues to run without any lifecycle
change done by the user (running the debug-continue or debug-fail-continue script) the TaskRun would be subject to
[TaskRunTimeout](configure-taskrun.md#configuring-the-failure-timeout).
During this time, the user/client can get remote shell access to the step container with a command such as the following.

```bash
kubectl exec -it print-date-d7tj5-pod -c step-print-date-human-readable sh
```

### Debug Environment

After the user/client has access to the container environment, they can scour for any missing parts because of which
their step might have failed.

To control the lifecycle of the step to mark it as a success or a failure or close the breakpoint, there are scripts
provided in the `/tekton/debug/scripts` directory in the container. The following are the scripts and the tasks they
perform :-

`debug-continue`: Mark the step as a success and exit the breakpoint.

`debug-fail-continue`: Mark the step as a failure and exit the breakpoint.

`debug-beforestep-continue`: Mark the step continue to execute

`debug-beforestep-fail-continue`: Mark the step not continue to execute

*More information on the inner workings of debug can be found in the [Debug documentation](debug.md)*

---

Except as otherwise noted, the content of this page is licensed under the
[Creative Commons Attribution 4.0 License](https://creativecommons.org/licenses/by/4.0/),
and code samples are licensed under the
[Apache 2.0 License](https://www.apache.org/licenses/LICENSE-2.0).
