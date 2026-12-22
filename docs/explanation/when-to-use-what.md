<!--
---
title: "When to use Tasks, Pipelines, and StepActions"
linkTitle: "When to use what"
weight: 10
description: >
  Choose the right Tekton Pipelines building block for reusable steps,
  individual workloads, and multi-task workflows.
---
-->

# When to use Tasks, Pipelines, and StepActions

Tekton Pipelines provides several levels of reuse. Choosing the smallest unit that matches the work keeps definitions easier to compose and maintain.

## StepAction: reuse work inside a step

A [`StepAction`](../stepactions.md) packages a reusable piece of step behavior, such as running a linter, uploading an artifact, or invoking a scanner. A `Step` references it through its `ref` field.

Use a `StepAction` when:

- The same command or script is needed in more than one `Task`.
- The work belongs inside one container step rather than across a whole `Task`.
- The referencing `Step` should supply the surrounding execution context.

A `StepAction` cannot run on its own. It has no `StepRun`; it always runs as part of a `Step` in a `Task` pod. It can declare parameters, results, working directories, environment overrides, security context, and volume mounts.

## Task: run an ordered group of steps

A [`Task`](../tasks.md) is a reusable definition of one or more ordered `Steps`. A `Task` executes as one pod. Its steps can share workspaces and pass results to later steps.

Use a `Task` when:

- Several steps belong to one logical unit of work, such as build, test, and push.
- The steps need the same workspace or pod-level configuration.
- You want to run that unit independently with a [`TaskRun`](../taskruns.md).

A `TaskRun` supplies the parameters, workspaces, service account, and other runtime values for one execution. You can create a `TaskRun` directly when debugging or running a single task.

## Pipeline: coordinate multiple Tasks

A [`Pipeline`](../pipelines.md) arranges `PipelineTasks` and defines their dependencies. Each `PipelineTask` usually runs its own `Task` pod. Pipelines can pass results between tasks, use `runAfter` and `when` expressions, expand matrices, retry tasks, and run cleanup work in `finally`.

Use a `Pipeline` when:

- The workflow has multiple stages or independent units of work.
- One task consumes results from another.
- Tasks need conditional execution, parallelism, retries, or final cleanup.
- You want one [`PipelineRun`](../pipelineruns.md) to coordinate the complete workflow.

A `PipelineRun` instantiates a `Pipeline` and supplies its runtime inputs.

## Choosing at a glance

| Need | Use | How it runs |
| --- | --- | --- |
| Reuse a command or script within a step | `StepAction` | Referenced by a `Step` in a `Task` pod |
| Run an ordered group of steps as one unit | `Task` | Instantiated by a `TaskRun`; one pod |
| Coordinate several tasks and their dependencies | `Pipeline` | Instantiated by a `PipelineRun`; tasks usually run in separate pods |

Start with a `StepAction` for duplicated step logic. Keep related steps together in a `Task`. Move orchestration across multiple `Tasks` into a `Pipeline`.

Tasks and Pipelines can be referenced remotely through [resolution](../resolution.md), so the same definitions can be shared across namespaces and clusters.

## Learn by doing

- [Creating a Task](../tasks.md)
- [Running a standalone Task](../taskruns.md)
- [Creating a Pipeline](../pipelines.md)
- [Using StepActions](../stepactions.md)
