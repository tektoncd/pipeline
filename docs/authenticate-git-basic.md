<!--
---
linkTitle: "Basic auth for Git"
weight: 301
---
-->

# Set up `basic-auth` authentication for Git

This page shows how to configure a `basic-auth` type `Secret` for use with Git. The same
steps apply to `ssh-auth`, covered in [Set up `ssh-auth` authentication for Git](authenticate-git-ssh.md).

<!-- toc -->
- [Configuring `basic-auth` authentication for Git](#configuring-basic-auth-authentication-for-git)
  - [Using multiple credentials for different repositories on the same host](#using-multiple-credentials-for-different-repositories-on-the-same-host)
<!-- /toc -->

## Configuring `basic-auth` authentication for Git

This section describes how to configure a `basic-auth` type `Secret` for use with Git. In the example below,
before executing any `Steps` in the `Run`, Tekton creates a `~/.gitconfig` file containing the credentials
specified in the `Secret`. 

Note: Github deprecated basic authentication with username and password. You can still use basic authentication, but you wil need to use a personal access token instead of the cleartext password in the following example. You can find out how to create such a token on the [Github documentation site](https://docs.github.com/en/github/authenticating-to-github/creating-a-personal-access-token).

1. In `secret.yaml`, define a `Secret` that specifies the username and password that you want Tekton
   to use to access the target Git repository:

   ```yaml
   apiVersion: v1
   kind: Secret
   metadata:
     name: basic-user-pass
     annotations:
       tekton.dev/git-0: https://github.com # Described below
   type: kubernetes.io/basic-auth
   stringData:
     username: <cleartext username>
     password: <cleartext password>
   ```

   In the above example, the value for `tekton.dev/git-0` specifies the URL for which Tekton will use this `Secret`,
   as described in [Understanding credential selection](auth-model.md#understanding-credential-selection).

1. In `serviceaccount.yaml`, associate the `Secret` with the desired `ServiceAccount`:

   ```yaml
   apiVersion: v1
   kind: ServiceAccount
   metadata:
     name: build-bot
   secrets:
     - name: basic-user-pass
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
   kubectl apply --filename secret.yaml serviceaccount.yaml run.yaml
   ```

### Using multiple credentials for different repositories on the same host

When you need to access multiple repositories on the same Git server (e.g., `github.com/org/repo1` and `github.com/org/repo2`) with different credentials, you must include the full repository path in the annotation URL:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: repo1-credentials
  annotations:
    tekton.dev/git-0: https://github.com/org/repo1  # Full path including repo
type: kubernetes.io/basic-auth
stringData:
  username: <repo1-username>
  password: <repo1-token>
---
apiVersion: v1
kind: Secret
metadata:
  name: repo2-credentials
  annotations:
    tekton.dev/git-0: https://github.com/org/repo2  # Full path including repo
type: kubernetes.io/basic-auth
stringData:
  username: <repo2-username>
  password: <repo2-token>
```

When the annotation URL includes a path (e.g., `github.com/org/repo1`), Tekton sets `useHttpPath = true` in the Git configuration, which instructs Git to match credentials based on the full repository URL rather than just the hostname.

You can also mix repo-specific credentials (with path) and host-wide credentials (without path). The host-wide credential will be used as a fallback for any repository on that host that doesn't have a specific credential:

```yaml
# Repo-specific credential for a private repository
apiVersion: v1
kind: Secret
metadata:
  name: github-specific-repo-secret
  annotations:
    tekton.dev/git-0: https://github.com/secret-org/private-repo
type: kubernetes.io/basic-auth
stringData:
  username: <specific-repo-username>
  password: <specific-repo-token>
---
# Host-wide credential for all other repositories on github.com
apiVersion: v1
kind: Secret
metadata:
  name: github-org-wide-secret
  annotations:
    tekton.dev/git-0: https://github.com  # No path = works for all repos
type: kubernetes.io/basic-auth
stringData:
  username: <org-username>
  password: <org-token>
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: build-bot
secrets:
  - name: github-specific-repo-secret
  - name: github-org-wide-secret
```

**How it works:**
- When cloning `github.com/secret-org/private-repo`, Git uses the repo-specific credential
- When cloning any other repository on `github.com`, Git uses the host-wide credential as a fallback

**Note:** The order of secrets in the ServiceAccount does not affect credential matching. Tekton automatically orders credentials in the `.git-credentials` file to ensure proper fallback behavior (host-wide credentials first, then repo-specific credentials).

For a complete example, see [`git-basic-auth-multiple-repos.yaml`](../examples/v1/taskruns/no-ci/git-basic-auth-multiple-repos.yaml).

---

Except as otherwise noted, the content of this page is licensed under the
[Creative Commons Attribution 4.0 License](https://creativecommons.org/licenses/by/4.0/),
and code samples are licensed under the
[Apache 2.0 License](https://www.apache.org/licenses/LICENSE-2.0).
