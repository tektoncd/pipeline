<!--
---
linkTitle: "SSH auth for Git"
weight: 301
---
-->

# Set up `ssh-auth` authentication for Git

This page shows how to configure an `ssh-auth` type `Secret` for use with Git, including custom
ports and multiple credentials. For username and password authentication, see
[Set up `basic-auth` authentication for Git](authenticate-git-basic.md).

<!-- toc -->
- [Configuring `ssh-auth` authentication for Git](#configuring-ssh-auth-authentication-for-git)
- [Using a custom port for SSH authentication](#using-a-custom-port-for-ssh-authentication)
  - [Using multiple SSH credentials for different repositories on the same host](#using-multiple-ssh-credentials-for-different-repositories-on-the-same-host)
- [Using SSH authentication in `git` type `Tasks`](#using-ssh-authentication-in-git-type-tasks)
<!-- /toc -->

## Configuring `ssh-auth` authentication for Git

This section describes how to configure an `ssh-auth` type `Secret` for use with Git. In the example below,
before executing any `Steps` in the `Run`, Tekton creates a `~/.ssh/config` file containing the SSH key
specified in the `Secret`.

1. Generate a new SSH key with `ssh-keygen` command (optionally specify the file path in which the key will be saved, default is `~/.ssh/<key-name>`)

1. View public key with `cat ~/.ssh/<key-name>.pub` and add it to GitHub (under Settings > SSH and GPG Keys > New SSH key)

1. In `secret.yaml`, define a `Secret` containing your SSH private key:

   ```yaml
   apiVersion: v1
   kind: Secret
   metadata:
     name: ssh-key
     annotations:
       tekton.dev/git-0: github.com # Described below
   type: kubernetes.io/ssh-auth
   stringData:
     ssh-privatekey: |
       -----BEGIN OPENSSH PRIVATE KEY-----
       b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAA...
       ...
       -----END OPENSSH PRIVATE KEY-----
     # known_hosts is not mandatory, but its use is strongly encouraged for security reasons.
     # If it is not provided then the git server's public key will be requested
     # when the repo is first fetched.
     known_hosts: |
       github.com ssh-rsa AAAAB3NzaC1yc2EA...
       github.com ecdsa-sha2-nistp256 AAAAE2VjZHNh...
       github.com ssh-ed25519 AAAAC3NzaC1l...
   ```

   In the above example, the value for `tekton.dev/git-0` specifies the URL for which Tekton will use this `Secret`,
   as described in [Understanding credential selection](auth-model.md#understanding-credential-selection).

   You can view your private key with `cat ~/.ssh/<key-name>` and get GitHub's public key with `ssh-keyscan github.com`

1. In `serviceaccount.yaml`, associate the `Secret` with the desired `ServiceAccount`:

   ```yaml
   apiVersion: v1
   kind: ServiceAccount
   metadata:
     name: build-bot
   secrets:
     - name: ssh-key
   ```

1. In `run.yaml`, associate the `ServiceAccount` with your `Run` by doing one of the following:

   - Associate the `ServiceAccount` with your `TaskRun`:

     ```yaml
     apiVersion: tekton.dev/v1beta1
     kind: TaskRun
     metadata:
       name: build-push-task-run-2
     spec:
       serviceAccountName: build-bot
       taskRef:
         name: build-push
     ```

   - Associate the `ServiceAccount` with your `PipelineRun`:

   ```yaml
   apiVersion: tekton.dev/v1beta1
   kind: PipelineRun
   metadata:
     name: demo-pipeline
     namespace: default
   spec:
     serviceAccountName: build-bot
     pipelineRef:
       name: demo-pipeline
   ```

1. Execute the `Run`:

   ```shell
   kubectl apply --filename secret.yaml,serviceaccount.yaml,run.yaml
   ```

## Using a custom port for SSH authentication

You can specify a custom SSH port in your `Secret`. 

```
apiVersion: v1
kind: Secret
metadata:
  name: ssh-key-custom-port
  annotations:
    tekton.dev/git-0: example.com:2222
type: kubernetes.io/ssh-auth
stringData:
  ssh-privatekey: <private-key>
  known_hosts: <known-hosts>
```

### Using multiple SSH credentials for different repositories on the same host

When you need to access multiple repositories on the same Git server (e.g., `github.com/org/repo1` and `github.com/org/repo2`) with different SSH keys, you must include the repository path in the annotation URL:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: repo1-ssh-key
  annotations:
    tekton.dev/git-0: github.com/org/repo1  # Full path including repo
type: kubernetes.io/ssh-auth
stringData:
  ssh-privatekey: <repo1-private-key>
  known_hosts: <known-hosts>
---
apiVersion: v1
kind: Secret
metadata:
  name: repo2-ssh-key
  annotations:
    tekton.dev/git-0: github.com/org/repo2  # Full path including repo
type: kubernetes.io/ssh-auth
stringData:
  ssh-privatekey: <repo2-private-key>
  known_hosts: <known-hosts>
```

When the annotation URL includes a path (e.g., `github.com/org/repo1`), Tekton creates an SSH `Host` alias in `~/.ssh/config` and adds `insteadOf` URL rewriting rules in `~/.gitconfig`. This ensures Git redirects the repository URL through the alias, selecting the correct SSH key.

**Why host-only annotations don't work for this case:**

Using the same host-only annotation (e.g., `tekton.dev/git-0: github.com`) for multiple secrets
with different SSH keys will **fail**. In this configuration, all keys are listed under a single
`Host github.com` block, and SSH tries them in order. Git hosting services like GitHub authenticate
the *first valid key* and then check repository access. If the first key authenticates successfully
but does not have access to the target repository, the server rejects with "Repository not found"
instead of allowing SSH to try the next key. This means only the first repository will clone
successfully, and subsequent repositories using different deploy keys will fail.

To avoid this, include the repository path in the annotation URL for each secret. This instructs
Tekton to create separate SSH Host aliases and Git URL rewriting rules, ensuring each repository
uses its dedicated SSH key directly without relying on key ordering.

You can also mix repo-specific credentials (with path) and host-wide credentials (without path). The host-wide credential will be used as a fallback for any repository on that host that doesn't have a specific SSH key:

```yaml
# Repo-specific SSH key for a private repository
apiVersion: v1
kind: Secret
metadata:
  name: private-repo-ssh-key
  annotations:
    tekton.dev/git-0: github.com/secret-org/private-repo
type: kubernetes.io/ssh-auth
stringData:
  ssh-privatekey: <private-repo-key>
  known_hosts: <known-hosts>
---
# Host-wide SSH key for all other repositories on github.com
apiVersion: v1
kind: Secret
metadata:
  name: github-default-ssh-key
  annotations:
    tekton.dev/git-0: github.com  # No path = works for all repos
type: kubernetes.io/ssh-auth
stringData:
  ssh-privatekey: <default-key>
  known_hosts: <known-hosts>
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: build-bot
secrets:
  - name: private-repo-ssh-key
  - name: github-default-ssh-key
```

**How it works:**
- When cloning `github.com/secret-org/private-repo`, Git rewrites the URL to use the repo-specific SSH Host alias and uses the dedicated SSH key
- When cloning any other repository on `github.com`, Git uses the host-wide SSH key as a fallback

**Note:** The order of secrets in the ServiceAccount does not affect credential matching. Tekton automatically orders SSH config entries so that host-wide credentials appear first (as fallbacks) and repo-specific credentials appear after.

For a complete example, see [`git-ssh-auth-multiple-repos.yaml`](../examples/v1/taskruns/no-ci/git-ssh-auth-multiple-repos.yaml).

## Using SSH authentication in `git` type `Tasks`

You can use SSH authentication as described earlier in this document when invoking `git` commands
directly in the `Steps` of a `Task`. Since `ssh` ignores the `$HOME` variable and only uses the
user's home directory specified in `/etc/passwd`, each `Step` must symlink `/tekton/home/.ssh`
to the home directory of its associated user.

**Note:** This explicit symlinking is not necessary when using the
[`git-clone` `Task`](https://github.com/tektoncd/catalog/tree/v1beta1/git) from Tekton Catalog.

For example usage, see [`authenticating-git-commands`](../examples/v1/taskruns/authenticating-git-commands.yaml).

---

Except as otherwise noted, the content of this page is licensed under the
[Creative Commons Attribution 4.0 License](https://creativecommons.org/licenses/by/4.0/),
and code samples are licensed under the
[Apache 2.0 License](https://www.apache.org/licenses/LICENSE-2.0).
