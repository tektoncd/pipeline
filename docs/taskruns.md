<!--
---
linkTitle: "TaskRuns"
weight: 202
---
-->

# TaskRuns

## Overview

A `TaskRun` allows you to instantiate and execute a [`Task`](tasks.md) on-cluster. A `Task` specifies one or more
`Steps` that execute container images and each container image performs a specific piece of build work. A `TaskRun` executes the
`Steps` in the `Task` in the order they are specified until all `Steps` have executed successfully or a failure occurs.

The `TaskRun` documentation is split by what you are trying to do:

- [Run a Task](run-a-task.md): create a `TaskRun`, reference or embed a `Task`, and use Tekton Bundles or remote resolution.
- [Configure a `TaskRun`](configure-taskrun.md): parameters, resource requirements, pod templates, workspaces, sidecars, step overrides, retries, timeouts and service accounts.
- [Monitor and debug `TaskRun`s](monitor-and-debug-taskruns.md): read the status, monitor steps and results, hold a run pending, cancel it, and debug it.
- [`TaskRun` reference](taskruns-reference.md): the full field list, complete examples, and delegated reconciliation.

See also:

- [Events](events.md#events-in-taskruns)
- [Running a `TaskRun` hermetically](hermetic.md)
- [Debugging a `TaskRun`](debug.md)

---

Except as otherwise noted, the content of this page is licensed under the
[Creative Commons Attribution 4.0 License](https://creativecommons.org/licenses/by/4.0/),
and code samples are licensed under the
[Apache 2.0 License](https://www.apache.org/licenses/LICENSE-2.0).
