<!--
---
linkTitle: "Workspaces"
weight: 405
---
-->

# Workspaces

The `Workspace` documentation is split by what you are trying to do:

- [Use `Workspaces` in `Tasks`](use-workspaces-in-tasks.md): declare a `Workspace`, share it with `Sidecars`, isolate it, use its variables and bind it in a `TaskRun`.
- [Use `Workspaces` in `Pipelines`](use-workspaces-in-pipelines.md): share a `Workspace` between `Tasks`, bind it in a `PipelineRun`, and run persistent volumes safely.
- [`Workspaces` reference](workspaces-reference.md): the `VolumeSource` types you can use, with the limits of each.

## Overview

`Workspaces` allow `Tasks` to declare parts of the filesystem that need to be provided
at runtime by `TaskRuns`. A `TaskRun` can make these parts of the filesystem available
in many ways: using a read-only `ConfigMap` or `Secret`, an existing `PersistentVolumeClaim`
shared with other Tasks, create a `PersistentVolumeClaim` from a provided `VolumeClaimTemplate`, or simply an `emptyDir` that is discarded when the `TaskRun`
completes.

`Workspaces` are similar to `Volumes` except that they allow a `Task` author 
to defer to users and their `TaskRuns` when deciding which class of storage to use.

`Workspaces` can serve the following purposes:

- Storage of inputs and/or outputs
- Sharing data among `Tasks`
- A mount point for credentials held in `Secrets`
- A mount point for configurations held in `ConfigMaps`
- A mount point for common tools shared by an organization
- A cache of build artifacts that speed up jobs

### `Workspaces` in `Tasks` and `TaskRuns`

`Tasks` specify where a `Workspace` resides on disk for its `Steps`. At
runtime, a `TaskRun` provides the specific details of the `Volume` that is
mounted into that `Workspace`.

This separation of concerns allows for a lot of flexibility. For example, in isolation,
a single `TaskRun` might simply provide an `emptyDir` volume that mounts quickly
and disappears at the end of the run. In a more complex system, however, a `TaskRun`
might use a `PersistentVolumeClaim` which is pre-populated with
data for the `Task` to process. In both scenarios the `Task's`
`Workspace` declaration remains the same and only the runtime
information in the `TaskRun` changes.

`Tasks` can also share `Workspaces` with their `Sidecars`, though there's a little more
configuration involved to add the required `volumeMount`. This allows for a
long-running process in a `Sidecar` to share data with the executing `Steps` of a `Task`.

**Note**: If the `enable-api-fields` feature-flag is set to `"beta"` then workspaces
will automatically be available to `Sidecars` too!

### `Workspaces` in `Pipelines` and `PipelineRuns`

A `Pipeline` can use `Workspaces` to show how storage will be shared through
its `Tasks`. For example, `Task` A might clone a source repository onto a `Workspace`
and `Task` B might compile the code that it finds in that `Workspace`. It's
the `Pipeline's` job to ensure that the `Workspace` these two `Tasks` use is the
same, and more importantly, that the order in which they access the `Workspace` is
correct.

`PipelineRuns` perform mostly the same duties as `TaskRuns` - they provide the
specific `Volume` information to use for the `Workspaces` used by each `Pipeline`.
`PipelineRuns` have the added responsibility of ensuring that whatever `Volume` type they
provide can be safely and correctly shared across multiple `Tasks`.

### Optional `Workspaces`

Both `Tasks` and `Pipelines` can declare a `Workspace` "optional". When an optional `Workspace`
is declared the `TaskRun` or `PipelineRun` may omit a `Workspace` Binding for that `Workspace`.
The `Task` or `Pipeline` behaviour may change when the Binding is omitted. This feature has
many uses:

- A `Task` may optionally accept credentials to run authenticated commands.
- A `Pipeline` may accept optional configuration that changes the linting or compilation
parameters used.
- An optional build cache may be provided to speed up compile times.

See the section [Using `Workspaces` in `Tasks`](use-workspaces-in-tasks.md#using-workspaces-in-tasks) for more info on
the `optional` field.

### Isolated `Workspaces`

This is a beta feature. The `enable-api-fields` feature flag [must be set to `"beta"`](./install.md)
for Isolated Workspaces to function.

Certain kinds of data are more sensitive than others. To reduce exposure of sensitive data Task
authors can isolate `Workspaces` to only those `Steps` and `Sidecars` that require access to
them. The primary use-case for this is credentials but it can apply to any data that should have
its access strictly limited to only specific container images.

Isolated `Workspaces` limit access within a single `Task`. They do not provide
storage isolation between separate `PipelineRuns` that bind the same
`PersistentVolumeClaim`.

See the section [Isolating `Workspaces` to Specific `Steps` or `Sidecars`](use-workspaces-in-tasks.md#isolating-workspaces-to-specific-steps-or-sidecars)
for more info on this feature.

### Workspace isolation across trust boundaries

Tekton does not enforce filesystem-level isolation between `PipelineRuns` that
intentionally bind the same persistent workspace. When two `PipelineRuns` mount
the same `PersistentVolumeClaim`, each run's Pods can access the same files
according to the PVC access mode, Kubernetes volume permissions, and container
security context.

Use `volumeClaimTemplate` when a `PipelineRun` needs a writeable persistent
workspace that should be isolated from other runs. Avoid binding the same
existing PVC to pipelines that operate at different trust levels, such as
untrusted pull-request validation and trusted release automation. In particular,
`ReadWriteMany` PVCs are shared Kubernetes filesystems that can be mounted by
multiple Pods concurrently; Tekton does not add another isolation boundary on
top of that behavior.

For more guidance, see [Security Best Practices](./security/README.md#workspace-isolation-across-trust-boundaries).


## More examples

See the following in-depth examples of configuring `Workspaces`:

- [`Workspaces` in a `TaskRun`](../examples/v1/taskruns/workspace.yaml)
- [`Workspaces` in a `PipelineRun`](../examples/v1/pipelineruns/workspaces.yaml)
- [`Workspaces` from a volumeClaimTemplate in a `PipelineRun`](../examples/v1/pipelineruns/workspace-from-volumeclaimtemplate.yaml)

---

Except as otherwise noted, the content of this page is licensed under the
[Creative Commons Attribution 4.0 License](https://creativecommons.org/licenses/by/4.0/),
and code samples are licensed under the
[Apache 2.0 License](https://www.apache.org/licenses/LICENSE-2.0).
