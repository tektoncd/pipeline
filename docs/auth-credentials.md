<!--
---
linkTitle: "Auth credentials reference"
weight: 301
---
-->

# Authentication credentials reference

The credential selection algorithm, the `Secret` annotation formats and the errors Tekton reports
when credentials cannot be used. How to set credentials up is covered in
[Set up authentication for Docker](authenticate-docker.md) and
[Set up `basic-auth` authentication for Git](authenticate-git-basic.md).

<!-- toc -->
- [Technical reference](#technical-reference)
  - [`basic-auth` for Git](#basic-auth-for-git)
  - [`ssh-auth` for Git](#ssh-auth-for-git)
  - [`basic-auth` for Docker](#basic-auth-for-docker)
- [Errors and their meaning](#errors-and-their-meaning)
  - ["unsuccessful cred copy" Warning](#unsuccessful-cred-copy-warning)
<!-- /toc -->

## Technical reference

This section provides a technical reference for the implementation of the authentication mechanisms
described earlier in this document.

### `basic-auth` for Git

Given URLs, usernames, and passwords of the form: `https://url{n}.com`,
`user{n}`, and `pass{n}`, Tekton generates the following:

```
=== ~/.gitconfig ===
[credential]
    helper = store
[credential "https://url1.com"]
    username = "user1"
[credential "https://url2.com"]
    username = "user2"
...
=== ~/.git-credentials ===
https://user1:pass1@url1.com
https://user2:pass2@url2.com
...
```

**Note:** If the annotation URL includes a path (e.g., `https://github.com/org/repo`), Tekton adds `useHttpPath = true` to the credential configuration:

```
=== ~/.gitconfig ===
[credential]
    helper = store
[credential "https://github.com/org/repo1"]
    username = "user1"
    useHttpPath = true
[credential "https://github.com/org/repo2"]
    username = "user2"
    useHttpPath = true
...
```

This enables Git to match credentials based on the full repository URL, allowing different credentials for different repositories on the same host.

**Credential ordering in `.git-credentials`:** When mixing host-wide and repo-specific credentials, Tekton automatically orders entries in `.git-credentials` to ensure proper fallback behavior:

```
=== ~/.git-credentials ===
https://orguser:orgtoken@github.com           <-- Host-wide credentials FIRST
https://user1:token1@github.com/org/repo1     <-- Repo-specific credentials LAST
https://user2:token2@github.com/org/repo2
```

This ordering ensures that:
1. When Git queries with a full path (for repo-specific credentials with `useHttpPath=true`), the host-wide entry doesn't match (wrong path), and the correct repo-specific entry is used.
2. When Git queries without a path (for other repositories), the host-wide entry matches first and is used as a fallback.

### `ssh-auth` for Git

Given hostnames, private keys, and `known_hosts` of the form: `url{n}.com`,
`key{n}`, and `known_hosts{n}`, Tekton generates the following. 

By default, if no value is specified for `known_hosts`, Tekton configures SSH to accept
**any public key** returned by the server on first query. Tekton does this
by setting Git's `core.sshCommand` variable to `ssh -o StrictHostKeyChecking=accept-new`.
This behaviour can be prevented
[using a feature-flag: `require-git-ssh-secret-known-hosts`](./install.md#customizing-the-pipelines-controller-behavior).
Set this flag to `true` and all Git SSH Secrets _must_ include a `known_hosts`.

```
=== ~/.ssh/id_key1 ===
{contents of key1}
=== ~/.ssh/id_key2 ===
{contents of key2}
...
=== ~/.ssh/config ===
Host url1.com
    HostName url1.com
    IdentityFile ~/.ssh/id_key1
Host url2.com
    HostName url2.com
    IdentityFile ~/.ssh/id_key2
...
=== ~/.ssh/known_hosts ===
{contents of known_hosts1}
{contents of known_hosts2}
...
```

**Note:** If the annotation URL includes a path (e.g., `github.com/org/repo`), Tekton creates SSH Host aliases and Git URL rewriting rules:

```
=== ~/.ssh/config ===
Host github.com
    HostName github.com
    Port 22
    IdentityFile ~/.ssh/id_host_wide_key
Host github.com-org-repo1
    HostName github.com
    Port 22
    IdentityFile ~/.ssh/id_repo1_key
Host github.com-org-repo2
    HostName github.com
    Port 22
    IdentityFile ~/.ssh/id_repo2_key
...
=== ~/.gitconfig (appended) ===
[url "git@github.com-org-repo1:org/repo1"]
    insteadOf = git@github.com:org/repo1
[url "ssh://github.com-org-repo1/org/repo1"]
    insteadOf = ssh://github.com/org/repo1
[url "git@github.com-org-repo2:org/repo2"]
    insteadOf = git@github.com:org/repo2
[url "ssh://github.com-org-repo2/org/repo2"]
    insteadOf = ssh://github.com/org/repo2
...
```

This enables Git to redirect repository-specific SSH URLs through a Host alias that maps to the correct SSH key, while host-wide credentials serve as fallbacks.

**SSH config ordering:** Host-wide entries (without path) are always placed before repo-specific entries (with path) to ensure proper fallback behavior. The order of secrets in the ServiceAccount does not affect this.

### `basic-auth` for Docker

Given URLs, usernames, and passwords of the form: `https://url{n}.com`,
`user{n}`, and `pass{n}`, Tekton generates the following. Since Docker doesn't
support the `kubernetes.io/ssh-auth` type `Secret`, Tekton ignores annotations
on `Secrets` of that type.

```
=== ~/.docker/config.json ===
{
  "auths": {
    "https://url1.com": {
      "auth": "$(echo -n user1:pass1 | base64)",
      "email": "not@val.id",
    },
    "https://url2.com": {
      "auth": "$(echo -n user2:pass2 | base64)",
      "email": "not@val.id",
    },
    ...
  }
}
```

## Errors and their meaning

### "unsuccessful cred copy" Warning

This message has the following format:

> `warning: unsuccessful cred copy: ".docker" from "/tekton/creds" to
> "/tekton/home": unable to open destination: open
> /tekton/home/.docker/config.json: permission denied`

The precise credential and paths mentioned can vary. This message is only a
warning but can be indicative of the following problems:

#### Multiple Steps with varying UIDs

Multiple Steps with different users / UIDs are trying to initialize docker
or git credentials in the same Task. If those Steps need access to the
credentials then they may fail as they might not have permission to access them.

This happens because, by default, `/tekton/home` is set to be a Step user's home
directory and Tekton makes this directory a shared volume that all Steps in a
Task have access to. Any credentials initialized by one Step are overwritten
by subsequent Steps also initializing credentials.

If the Steps reporting this warning do not use the credentials mentioned
in the message then you can safely ignore it.

This can most easily be resolved by ensuring that each Step executing in your
Task and TaskRun runs with the same UID. A blanket UID can be set with [a
TaskRun's `Pod template` field](./taskruns.md#specifying-a-pod-template).

If you require Steps to run with different UIDs then you should disable
Tekton's built-in credential initialization and use Workspaces to mount
credentials from Secrets instead. See [the section on disabling Tekton's
credential initialization](auth-model.md#disabling-tektons-built-in-auth).

#### A Workspace or Volume is also Mounted for the same credentials

A Task has mounted both a Workspace (or Volume) for credentials and the TaskRun
has attached a service account with git or docker credentials that Tekton will
try to initialize.

The simplest solution to this problem is to not mix credentials mounted via
Workspace with those initialized using the process described in this document.
See [the section on disabling Tekton's credential initialization](auth-model.md#disabling-tektons-built-in-auth).

#### A Task employs a read-only Workspace or Volume for `$HOME`

A Task has mounted a read-only Workspace (or Volume) for the user's `HOME`
directory and the TaskRun attaches a service account with git or docker
credentials that Tekton will try to initialize.

The simplest solution to this problem is to not mix credentials mounted via
Workspace with those initialized using the process described in this document.
See [the section on disabling Tekton's credential initialization](auth-model.md#disabling-tektons-built-in-auth).

#### The contents of `$HOME` are `chown`ed to a different user

A Task Step that modifies the ownership of files in the user home directory
may prevent subsequent Steps from initializing credentials in that same home
directory. The simplest solution to this problem is to avoid running chown
on files and directories under `/tekton`. Another option is to run all Steps
with the same UID.

#### The Step is named `image-digest-exporter`

If you see this warning reported specifically by an `image-digest-exporter` Step
you can safely ignore this message. The reason it appears is that this Step is
injected by Tekton and it runs with a non-root UID
that can differ from those of the Steps in the Task. The Step does not use
these credentials.

---

---

Except as otherwise noted, the content of this page is licensed under the
[Creative Commons Attribution 4.0 License](https://creativecommons.org/licenses/by/4.0/),
and code samples are licensed under the
[Apache 2.0 License](https://www.apache.org/licenses/LICENSE-2.0).
