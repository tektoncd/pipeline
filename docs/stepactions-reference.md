<!--
---
linkTitle: "StepAction reference"
weight: 201
---
-->

# `StepAction` reference

The fields a `StepAction` supports. How to use them is covered in
[Create a `StepAction`](create-stepactions.md).

<!-- toc -->
- [Fields](#fields)
<!-- /toc -->

## Fields

A `StepAction` definition supports the following fields:

- Required
  - [`apiVersion`][kubernetes-overview] - Specifies the API version. For example,
    `tekton.dev/v1alpha1`.
  - [`kind`][kubernetes-overview] - Identifies this resource object as a `StepAction` object.
  - [`metadata`][kubernetes-overview] - Specifies metadata that uniquely identifies the
    `StepAction` resource object. For example, a `name`.
  - [`spec`][kubernetes-overview] - Specifies the configuration information for this `StepAction` resource object.
  - `image` - Specifies the image to use for the `Step`.
    - The container image must abide by the [container contract](./container-contract.md).
- Optional
  - `command`
    - cannot be used at the same time as using `script`.
  - `args`
  - `script`
    - cannot be used at the same time as using `command`.
  - `env`
  - [`params`](create-stepactions.md#declaring-parameters)
  - [`results`](create-stepactions.md#emitting-results)
  - [`workingDir`](create-stepactions.md#declaring-workingdir)
  - [`securityContext`](create-stepactions.md#declaring-securitycontext)
  - [`volumeMounts`](create-stepactions.md#declaring-volumemounts)
  - [`description`](create-stepactions.md#declaring-description)

[kubernetes-overview]:
  https://kubernetes.io/docs/concepts/overview/working-with-objects/kubernetes-objects/#required-fields

---

Except as otherwise noted, the content of this page is licensed under the
[Creative Commons Attribution 4.0 License](https://creativecommons.org/licenses/by/4.0/),
and code samples are licensed under the
[Apache 2.0 License](https://www.apache.org/licenses/LICENSE-2.0).
