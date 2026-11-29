<!--
---
linkTitle: "Authentication"
weight: 301
---
-->

# Authentication at Run Time

This document describes how Tekton handles authentication when executing
`TaskRuns` and `PipelineRuns`. Since authentication concepts and processes
apply to both of those entities in the same manner, this document collectively
refers to `TaskRuns` and `PipelineRuns` as `Runs` for the sake of brevity.

**What this document covers:** How to provide credentials to the processes that
run *inside* the Pod created by a Run. These credentials allow Steps to perform
actions such as cloning from a private Git repository, pushing images with `kaniko`,
pulling images with `podman`, or performing OCI operations with `skopeo`.

**What this document does NOT cover:** Pulling the Step container images themselves
from a private registry. That happens on the Node when the Pod is scheduled, before
any Step runs. Use Kubernetes
[`imagePullSecrets`](https://kubernetes.io/docs/tasks/configure-pod-container/pull-image-private-registry/)
on the ServiceAccount for that. See the Kubernetes documentation:
[Configure a Pod to Use a Private Registry](https://kubernetes.io/docs/tasks/configure-pod-container/pull-image-private-registry/).

## Documentation

- [Set up `basic-auth` for Git](authenticate-git-basic.md): a `Secret` with a username and a password or token.
- [Set up `ssh-auth` for Git](authenticate-git-ssh.md): an SSH key, custom ports and multiple credentials.
- [Set up authentication for Docker](authenticate-docker.md): `basic-auth` and `docker*` type `Secrets`.
- [Credential selection and errors](auth-credentials.md): the selection algorithm, annotation formats and what the warnings mean.
- [How authentication works](auth-model.md): the credential selection model, `Secrets` access from `Steps`, and how to disable built-in auth.

---

Except as otherwise noted, the content of this page is licensed under the
[Creative Commons Attribution 4.0 License](https://creativecommons.org/licenses/by/4.0/),
and code samples are licensed under the
[Apache 2.0 License](https://www.apache.org/licenses/LICENSE-2.0).
