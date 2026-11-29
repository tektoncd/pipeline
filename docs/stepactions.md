<!--
---
linkTitle: "StepActions"
weight: 201
---
-->

# StepActions

The `StepAction` documentation is split by what you are trying to do:

- [Create a `StepAction`](create-stepactions.md): parameters, results, working directory, security context and volume mounts.
- [Reference a `StepAction`](use-remote-stepactions.md): reference a `StepAction` from a `Step`, locally or from a remote location.
- [`StepAction` reference](stepactions-reference.md): the fields a `StepAction` supports.

## Overview
> **`StepActions` is a stable feature.**

A `StepAction` is the reusable and scriptable unit of work that is performed by a `Step`.

A `Step` is not reusable, the work it performs is reusable and referenceable. `Steps` are in-lined in the `Task` definition and either perform work directly or perform a `StepAction`. A `StepAction` cannot be run stand-alone (unlike a `TaskRun` or a `PipelineRun`). It has to be referenced by a `Step`. Another way to think about this is that a `Step` is not composed of `StepActions` (unlike a `Task` being composed of `Steps` and `Sidecars`). Instead, a `Step` is an actionable component, meaning that it has the ability to refer to a `StepAction`. The author of the `StepAction` must be able to compose a `Step` using a `StepAction` and provide all the necessary context (or orchestration) to it.

---

Except as otherwise noted, the content of this page is licensed under the
[Creative Commons Attribution 4.0 License](https://creativecommons.org/licenses/by/4.0/),
and code samples are licensed under the
[Apache 2.0 License](https://www.apache.org/licenses/LICENSE-2.0).
