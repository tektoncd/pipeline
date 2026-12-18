<!--
---
linkTitle: "Artifacts"
weight: 201
---
-->

# Artifacts

- [Overview](#overview)
- [Enabling Artifacts](#enabling-artifacts)
- [Declarative Artifacts API](#declarative-artifacts-api)
  - [Declaring Artifact Outputs](#declaring-artifact-outputs)
    - [Content Artifacts](#content-artifacts)
    - [Reference Artifacts](#reference-artifacts)
  - [Declaring Artifact Inputs](#declaring-artifact-inputs)
  - [Variable Substitution](#variable-substitution)
  - [Using Artifacts with StepActions](#using-artifacts-with-stepactions)
    - [Declaring Artifacts in a StepAction](#declaring-artifacts-in-a-stepaction)
    - [StepAction Variable Substitution](#stepaction-variable-substitution)
    - [Surfacing StepAction Artifacts at Task Level](#surfacing-stepaction-artifacts-at-task-level)
  - [Artifact Field Reference](#artifact-field-reference)
    - [Task-Level Fields](#task-level-fields)
    - [StepAction-Level Fields](#stepaction-level-fields)
    - [PipelineTask Binding Fields](#pipelinetask-binding-fields)
    - [Pipeline-Level Output Fields](#pipeline-level-output-fields)
    - [Name Matching Rules](#name-matching-rules)
- [Passing Artifacts Between Tasks in a Pipeline](#passing-artifacts-between-tasks-in-a-pipeline)
  - [Pipeline-Level Artifact Bindings](#pipeline-level-artifact-bindings)
  - [Pipeline-Level Artifact Outputs](#pipeline-level-artifact-outputs)
- [Content Transport](#content-transport)
  - [OCI Storage Backend](#oci-storage-backend)
  - [Inline Threshold](#inline-threshold)
  - [Artifact Fetch Init Container](#artifact-fetch-init-container)
- [Configuration](#configuration)
  - [Feature Flag](#feature-flag)
  - [Storage ConfigMap](#storage-configmap)
  - [Registry Authentication](#registry-authentication)
  - [Configuration Hierarchy](#configuration-hierarchy)
    - [Cluster ConfigMap](#level-4-cluster-configmap-lowest-priority)
    - [Namespace ConfigMap](#level-3-namespace-configmap)
    - [Pipeline Annotations](#level-2-pipeline-annotations)
    - [PipelineRun Annotations](#level-1-pipelinerun-annotations-highest-priority)
  - [Annotation Reference](#annotation-reference)
  - [Validation](#validation)
- [Artifact Registry Credentials](#artifact-registry-credentials)
  - [Method 1: Dedicated Secret (recommended)](#method-1-dedicated-secret-recommended)
  - [Method 2: ServiceAccount ImagePullSecrets (fallback)](#method-2-serviceaccount-imagepullsecrets-fallback)
- [Status and Provenance](#status-and-provenance)
  - [TaskRun Status](#taskrun-status)
  - [PipelineRun Status](#pipelinerun-status)
  - [SLSA Subject Marking](#slsa-subject-marking)
- [Full Examples](#full-examples)
  - [Content Artifact Pipeline](#content-artifact-pipeline)
  - [Reference Artifact TaskRun](#reference-artifact-taskrun)
- [Comparison: Declarative API vs Step-Level Provenance API](#comparison-declarative-api-vs-step-level-provenance-api)
- [Step-Level Artifact Provenance (Legacy)](#step-level-artifact-provenance-legacy)
  - [Artifact Provenance Data](#artifact-provenance-data)
  - [Output Artifacts in SLSA Provenance (Legacy)](#output-artifacts-in-slsa-provenance-legacy)
  - [Passing Artifacts Between Steps](#passing-artifacts-between-steps)
  - [Passing Artifacts Between Tasks (Legacy)](#passing-artifacts-between-tasks-legacy)

## Overview

>**`Artifacts` is an [alpha](additional-configs.md#alpha-features) feature.**
> The `enable-artifacts` feature flag must be set to `"true"` to use artifacts.

Artifacts provide a declarative way to define, produce, and consume data in your Tekton Tasks and Pipelines. They enable:

- **Declarative data contracts** — Tasks declare their artifact inputs and outputs as part of the Task spec, so producers and consumers are explicitly linked.
- **Automatic content transport** — Content artifacts are automatically uploaded to and downloaded from an OCI registry. No shared PVCs or manual scripting required.
- **Supply chain provenance** — Artifact metadata (URIs, digests) is recorded in TaskRun and PipelineRun status, feeding into [SLSA](https://slsa.dev) provenance via [Tekton Chains](https://github.com/tektoncd/chains).
- **Pipeline-level bindings** — Pipelines wire artifact outputs from one Task to inputs of another, creating implicit ordering and type-safe data flow.

Tekton Artifacts are defined by [TEP-0192](https://github.com/tektoncd/community/blob/main/teps/0192-tekton-artifacts-api.md) (Artifacts API) and [TEP-0193](https://github.com/tektoncd/community/blob/main/teps/0193-tekton-artifacts-oci-storage.md) (OCI Storage).

## Enabling Artifacts

Artifacts is an **alpha** feature that is disabled by default. To enable it, you must set the `enable-artifacts` feature flag to `"true"` in the `feature-flags` ConfigMap in the `tekton-pipelines` namespace.

**Using kubectl:**

```bash
kubectl patch cm feature-flags -n tekton-pipelines -p '{"data":{"enable-artifacts":"true"}}'
```

**Or by editing the ConfigMap directly:**

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: feature-flags
  namespace: tekton-pipelines
data:
  enable-artifacts: "true"
```

> **Note:** The `enable-artifacts` flag has its own individual toggle and does not require `enable-api-fields` to be set to `"alpha"`. Setting `enable-artifacts: "true"` is sufficient.

Once the feature is enabled, you must also configure artifact storage if you want to use content artifacts that are transported through an OCI registry. See [Configuration](#configuration) for details.

## Declarative Artifacts API

Tasks declare their artifact inputs and outputs in `spec.artifacts`. This tells Tekton what data the Task produces or consumes, enabling automatic transport and provenance tracking.

### Declaring Artifact Outputs

An output artifact declares data that a Task produces. There are two types: **content** and **reference**.

#### Content Artifacts

A content artifact is data that the Task writes to a directory. Tekton automatically uploads it to the configured storage backend (Supported storage backend is OCI registry) after the step completes.

```yaml
apiVersion: tekton.dev/v1
kind: Task
metadata:
  name: build-task
spec:
  artifacts:
    outputs:
      - name: build-output
        type: content
        description: "The build output tarball"
  steps:
    - name: build
      image: alpine
      script: |
        echo "build result" > $(outputs.build-output.path)/result.txt
```

The step writes files to `$(outputs.<name>.path)` — a directory under `/tekton/artifacts/outputs/<name>`. After the step finishes, the entrypoint uploads the directory contents to the OCI registry and records the digest-addressed URI in the TaskRun status.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | Yes | Unique name for the artifact within the Task |
| `type` | string | No | `content` (default) or `reference` |
| `description` | string | No | Human-readable description |
| `mediaType` | string | No | IANA media type override (auto-detected if omitted) |
| `subject` | bool | No | Mark as SLSA build subject (default `false`) |

#### Reference Artifacts

A reference artifact is a pointer to data that already exists elsewhere (e.g., a container image the Task pushed to a registry). The Task only records the URI and digest — Tekton performs no upload or download.

```yaml
apiVersion: tekton.dev/v1
kind: Task
metadata:
  name: image-build
spec:
  artifacts:
    outputs:
      - name: image
        type: reference
        subject: true
  steps:
    - name: build-and-push
      image: gcr.io/kaniko-project/executor
      script: |
        # ... build and push image ...
        echo -n "registry.example.com/myapp@sha256:abc123..." > $(outputs.image.uri)
```

The step writes a digest-pinned URI to `$(outputs.<name>.uri)`. The URI **must** contain a digest (e.g., `@sha256:...`). Tekton records this in the TaskRun status without performing any upload.

### Declaring Artifact Inputs

An input artifact declares data that a Task consumes. For content inputs, Tekton automatically downloads the data before any step runs (via an init container). For reference inputs, Tekton makes the URI and digest available as variables.

```yaml
apiVersion: tekton.dev/v1
kind: Task
metadata:
  name: deploy-task
spec:
  artifacts:
    inputs:
      - name: build-output
  steps:
    - name: deploy
      image: alpine
      script: |
        cat $(inputs.build-output.path)/result.txt
```

When this Task is used in a Pipeline with an artifact binding (see [Pipeline-Level Artifact Bindings](#pipeline-level-artifact-bindings)), the content is automatically fetched before the `deploy` step runs.

### Variable Substitution

Tekton provides the following variable substitutions for artifacts:

| Variable | Artifact Type | Description |
|----------|---------------|-------------|
| `$(outputs.<name>.path)` | content output | Directory path to write artifact files |
| `$(outputs.<name>.uri)` | reference output | File path to write a digest-pinned URI |
| `$(inputs.<name>.path)` | content input | Directory path where fetched artifact files are available |
| `$(inputs.<name>.uri)` | reference input | The URI of the input artifact |
| `$(inputs.<name>.digest)` | reference input | The digest of the input artifact |

### Using Artifacts with StepActions

[StepActions](./stepactions.md) can declare artifact outputs, enabling reusable steps that produce artifacts. StepActions only support **outputs** — inputs are always declared at the Task level.

#### Declaring Artifacts in a StepAction

A StepAction declares its artifact outputs in `spec.artifacts.outputs`:

```yaml
apiVersion: tekton.dev/v1alpha1
kind: StepAction
metadata:
  name: build-binary
spec:
  artifacts:
    outputs:
      - name: binary
        type: content
        description: "The compiled binary"
  image: golang:1.22
  script: |
    mkdir -p $(step.artifacts.outputs.binary.path)
    go build -o $(step.artifacts.outputs.binary.path)/app ./cmd/app
```

When a Task references this StepAction, the artifact declarations are copied onto the Step automatically.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | Yes | Unique name for the artifact within this StepAction |
| `type` | string | No | `content` (default) or `reference` |
| `description` | string | No | Human-readable description |
| `mediaType` | string | No | IANA media type override |
| `subject` | bool | No | Mark as SLSA build subject (default `false`) |

#### StepAction Variable Substitution

StepActions use step-scoped variable substitutions, which are distinct from the Task-level variables:

| Variable | Artifact Type | Description |
|----------|---------------|-------------|
| `$(step.artifacts.outputs.<name>.path)` | content output | Directory path to write artifact files |
| `$(step.artifacts.outputs.<name>.uri)` | reference output | File path to write a digest-pinned URI |

> **Note:** Task-level variables like `$(outputs.<name>.path)` are for Task-level artifact declarations. StepAction scripts must use the `$(step.artifacts.outputs.<name>.path)` form.

#### Surfacing StepAction Artifacts at Task Level

To make a StepAction's artifact available as a Task-level output (so it can be used in Pipeline artifact bindings), use the `value` field on the Task's artifact declaration. This is analogous to how `TaskResult.value` references `$(steps.<step>.results.<name>)`:

```yaml
apiVersion: tekton.dev/v1
kind: Task
metadata:
  name: build-task
spec:
  artifacts:
    outputs:
      - name: app-binary
        value: $(steps.build.artifacts.binary)
  steps:
    - name: build
      ref:
        name: build-binary
```

In this example:

- The `build-binary` StepAction declares an output artifact named `binary`.
- The Task surfaces it as a Task-level output named `app-binary` using `value: $(steps.build.artifacts.binary)`.
- When `value` is set, `type` and `mediaType` are inherited from the referenced step artifact.
- The name `app-binary` is independent — it does not need to match the StepAction's artifact name `binary`.
- Pipeline-level bindings can now reference `tasks.<task>.outputs.app-binary`.

### Artifact Field Reference

Artifacts are declared at three levels: **Task**, **PipelineTask** (binding), and **Pipeline** (output). Each level has its own fields, and understanding which names must match across levels is key to wiring artifacts correctly.

#### Task-Level Fields (`spec.artifacts.outputs[]` and `spec.artifacts.inputs[]`)

These fields define the artifact contract for a Task.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | Yes | Unique name for the artifact within this Task. Used in variable substitutions like `$(outputs.<name>.path)`. This is the name that PipelineTask bindings reference via `from`. |
| `type` | string | No | `content` (default) — Tekton manages upload/download. `reference` — step records a URI, Tekton does not transport. |
| `description` | string | No | Human-readable description of the artifact. |
| `mediaType` | string | No | IANA media type override (e.g., `application/gzip`). Auto-detected if omitted. |
| `subject` | bool | No | If `true`, marks this artifact as a SLSA build subject for Tekton Chains provenance. Default `false`. |
| `value` | string | No | Surfaces a StepAction artifact at Task scope. Format: `$(steps.<step-name>.artifacts.<artifact-name>)`. When set, `type` and `mediaType` are inherited from the referenced step artifact. See [Surfacing StepAction Artifacts at Task Level](#surfacing-stepaction-artifacts-at-task-level). |

#### StepAction-Level Fields (`spec.artifacts.outputs[]`)

These fields define the artifact contract for a StepAction. Only outputs are supported — inputs are declared at the Task level.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | Yes | Unique name for the artifact within this StepAction. Used in `$(step.artifacts.outputs.<name>.path)`. |
| `type` | string | No | `content` (default) or `reference`. |
| `description` | string | No | Human-readable description. |
| `mediaType` | string | No | IANA media type override. |
| `subject` | bool | No | Mark as SLSA build subject (default `false`). |

#### PipelineTask Binding Fields (`tasks[].artifacts.inputs[]`)

These fields wire a producing Task's output to a consuming Task's input within a Pipeline.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | Yes | **Must match** the `name` of an input artifact declared in the consuming Task's `spec.artifacts.inputs[]`. |
| `from` | string | Yes | Reference to the source artifact, in the format `tasks.<pipeline-task-name>.outputs.<artifact-name>`. The `<pipeline-task-name>` must match a PipelineTask name, and `<artifact-name>` must match the `name` of an output artifact declared in that Task. |

#### Pipeline-Level Output Fields (`spec.artifacts.outputs[]`)

These fields surface a Task-level artifact in the PipelineRun status. They act as an alias.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | Yes | **Independent** — can be any name you choose. This is the name that appears in `pipelineRun.status.artifacts.outputs[]`. It does **not** need to match the Task's artifact name. |
| `description` | string | No | Human-readable description. |
| `from` | string | Yes | Reference to the source artifact, in the format `tasks.<pipeline-task-name>.outputs.<artifact-name>`. Same format as PipelineTask bindings. |

#### Name Matching Rules

The following diagram shows which names must match and which are independent:

```
Producer Task                  Pipeline                           Consumer Task
─────────────                  ────────                           ─────────────
spec:                          spec:                              spec:
  artifacts:                     artifacts:                         artifacts:
    outputs:                       outputs:                           inputs:
      - name: greeting  ◄─────────── from: tasks.produce              - name: data  ◄──┐
           ▲                              .outputs.greeting                             │
           │                         - name: my-alias  ◄── independent name             │
           │                                                                            │
           │                     tasks:                                                 │
           │                       - name: produce                                      │
           │                         taskRef: produce-greeting                          │
           │                       - name: consume                                      │
           │                         taskRef: consume-greeting                          │
           │                         artifacts:                                         │
           │                           inputs:                                          │
           └─── from: tasks.produce      - name: data  ──── must match ────────────────┘
                      .outputs.greeting    from: tasks.produce.outputs.greeting
                                                              ▲
                                                              │
                                                   must match producer's
                                                   artifact output name
```

**Summary:**

| Name | Must match? | What it references |
|------|-------------|-------------------|
| Task output `name` (e.g., `greeting`) | Defines the artifact — referenced by `from` fields | Used in `$(outputs.greeting.path)` and in `from: tasks.<task>.outputs.greeting` |
| Task input `name` (e.g., `data`) | Must match the PipelineTask binding `name` | Used in `$(inputs.data.path)` |
| PipelineTask binding `name` (e.g., `data`) | **Must match** the consuming Task's input `name` | Tells Tekton which input to populate |
| PipelineTask binding `from` | **Must match** the producing Task's output `name` and the PipelineTask `name` | `tasks.<pipeline-task-name>.outputs.<artifact-name>` |
| Pipeline output `name` (e.g., `my-alias`) | **Independent** — your choice | Appears in PipelineRun status |
| Pipeline output `from` | **Must match** the producing Task's output `name` and the PipelineTask `name` | Same format as binding `from` |

## Passing Artifacts Between Tasks in a Pipeline

### Pipeline-Level Artifact Bindings

Pipelines connect artifact outputs from one Task to inputs of another using the `artifacts` field on a PipelineTask. This creates an implicit ordering dependency — the consuming Task waits for the producing Task to complete (no explicit `runAfter` needed).

```yaml
apiVersion: tekton.dev/v1
kind: Pipeline
metadata:
  name: build-and-deploy
spec:
  tasks:
    - name: build
      taskRef:
        name: build-task
    - name: deploy
      taskRef:
        name: deploy-task
      artifacts:
        inputs:
          - name: build-output
            from: tasks.build.outputs.build-output
```

In this example, `name: build-output` on the PipelineTask binding must match the input artifact name declared in `deploy-task`'s `spec.artifacts.inputs[]`. The `from` field's `build-output` must match the output artifact name declared in `build-task`'s `spec.artifacts.outputs[]`.

The `from` field uses the format `tasks.<task-name>.outputs.<artifact-name>`. When the Pipeline runs:

1. The `build` Task runs and produces a content artifact, which is uploaded to the OCI registry.
2. The `deploy` Task's init container downloads the artifact from the registry before any step executes.
3. The `deploy` step reads the downloaded files from `$(inputs.build-output.path)`.

### Pipeline-Level Artifact Outputs

A Pipeline can also declare its own artifact outputs, surfacing Task-level artifacts in the PipelineRun status. The `name` here is **independent** — it does not need to match the Task's artifact name:

```yaml
apiVersion: tekton.dev/v1
kind: Pipeline
metadata:
  name: build-pipeline
spec:
  artifacts:
    outputs:
      - name: released-image
        description: "The image produced by the build"
        from: tasks.build.outputs.image
  tasks:
    - name: build
      taskRef:
        name: image-build
```

In this example, the Task's output artifact is named `image`, but the Pipeline surfaces it as `released-image` in the PipelineRun status. Only the `from` field must reference the correct Task and artifact name.

## Content Transport

### OCI Storage Backend

Content artifacts are stored as OCI images in a container registry. This is the default (and currently only) storage backend. Each artifact is pushed as an OCI manifest with:

- A single content layer (single files stored as-is; multiple files archived as tar+gzip)
- Tekton-specific annotations (`dev.tekton.artifact/name`, `dev.tekton.artifact/taskrun`, etc.)
- A config blob of type `application/vnd.tekton.artifact.config.v1+json`

The OCI backend is content-addressable — identical artifacts share storage and Tekton skips redundant digest verification on download since OCI pulls are already digest-pinned.

### Inline Threshold

Small artifacts can be stored inline in the TaskRun status instead of being pushed to a registry. The `inline-threshold` configuration controls this behavior:

- Artifacts whose **compressed (gzipped) size** is below the threshold are inlined.
- Default: `1024` bytes.
- Set to `"0"` to disable inlining entirely (always push to registry).
- Useful for small metadata artifacts that don't warrant a registry round-trip.

```yaml
# In config-artifact-storage ConfigMap
data:
  inline-threshold: "0"    # Disable inlining — always push to registry
```

### Artifact Fetch Init Container

When a Task declares content input artifacts, Tekton injects an `artifact-fetch` init container that runs before any step. This init container:

1. Parses the input artifact declarations.
2. Downloads each content input from the OCI registry to the appropriate `$(inputs.<name>.path)` directory.
3. Writes a marker file (`/tekton/artifacts/.fetched`) so steps know artifacts are ready.
4. Skips reference inputs (they carry only metadata, not downloadable content).

This happens transparently — Task authors only need to declare inputs and read from `$(inputs.<name>.path)`.

## Configuration

### Feature Flag

Enable artifacts by setting `enable-artifacts: "true"` in the `feature-flags` ConfigMap:

```bash
kubectl patch cm feature-flags -n tekton-pipelines -p '{"data":{"enable-artifacts":"true"}}'
```

This flag has its own individual toggle — it does not require `enable-api-fields` to be set to `"alpha"`.

### Storage ConfigMap

Artifact storage is configured via the `config-artifact-storage` ConfigMap. At minimum, you must set `enabled` and `oci-repository`:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: config-artifact-storage
  namespace: tekton-pipelines
data:
  enabled: "true"
  backend: "oci"
  oci-repository: "registry.example.com/tekton-artifacts"
  inline-threshold: "1024"
  insecure: "false"
```

| Key | Default | Description |
|-----|---------|-------------|
| `enabled` | `"false"` | Enable artifact storage |
| `backend` | `"oci"` | Storage backend (`oci` is currently the only supported backend) |
| `oci-repository` | (required) | Base OCI repository URL for storing artifacts |
| `inline-threshold` | `"1024"` | Max compressed bytes for inline storage; `"0"` disables inlining |
| `insecure` | `"false"` | Allow plain HTTP for the artifact registry |
| `oci.credentialsSecret` | (optional) | Name of a `kubernetes.io/dockerconfigjson` Secret for registry auth |
| `oci.attachReferrers` | `"true"` | Attach OCI referrers for supply chain graph construction |
| `oci.tagPattern` | `"{{namespace}}.{{taskrun}}.{{artifact}}"` | Tag naming pattern (**not yet supported**) |
| `oci.groupByPipelineRun` | `"false"` | Group artifacts by PipelineRun (**not yet supported**) |

> **Note:** `oci.tagPattern` and `oci.groupByPipelineRun` are planned configuration options and are not yet supported.

### Registry Authentication

The OCI backend authenticates to the registry using one of these mechanisms (in order of precedence):

1. **Dedicated credentials Secret** — Set `oci.credentialsSecret` in `config-artifact-storage` to the name of a `kubernetes.io/dockerconfigjson` Secret in the `tekton-pipelines` namespace.
2. **ServiceAccount `imagePullSecrets`** — The default. Tekton uses the `imagePullSecrets` from the TaskRun's ServiceAccount. This requires no additional configuration if the SA already has registry access.
3. **Workload identity** — On cloud platforms (GKE Workload Identity, AWS IRSA), the pod's identity is used automatically.

The ServiceAccount must have **push** access to the configured `oci-repository` for uploading artifacts.

### Configuration Hierarchy

Artifact storage is configured through a 4-level hierarchy. Each level inherits unset fields from the level below it, so you only need to specify the fields you want to override.

| Priority | Source | Scope |
|----------|--------|-------|
| 1 (highest) | PipelineRun annotations | Per-PipelineRun |
| 2 | Pipeline annotations | Per-Pipeline |
| 3 | Namespace ConfigMap `config-artifact-storage` | Per-namespace |
| 4 (lowest) | Cluster ConfigMap `config-artifact-storage` in `tekton-pipelines` | Cluster-wide |

#### Level 4: Cluster ConfigMap (lowest priority)

The cluster-wide default. Install a `config-artifact-storage` ConfigMap in the `tekton-pipelines` namespace:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: config-artifact-storage
  namespace: tekton-pipelines
data:
  enabled: "true"
  backend: "oci"
  oci-repository: "registry.example.com/tekton-artifacts"
  inline-threshold: "512"
  insecure: "false"
  oci.attachReferrers: "true"
  oci.tagPattern: "{{namespace}}.{{taskrun}}.{{artifact}}"
  oci.groupByPipelineRun: "false"
```

#### Level 3: Namespace ConfigMap

Override cluster defaults for all TaskRuns/PipelineRuns in a specific namespace. Create a `config-artifact-storage` ConfigMap in the target namespace with only the fields you want to override:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: config-artifact-storage
  namespace: team-a
data:
  oci-repository: "registry.example.com/team-a/artifacts"
  insecure: "true"
```

In this example, `team-a` gets its own OCI repository with insecure access, but inherits `enabled`, `backend`, `inline-threshold`, and all other fields from the cluster ConfigMap.

#### Level 2: Pipeline Annotations

Override storage config for all runs of a specific Pipeline. Only `oci-repository` and `inline-threshold` can be set at this level; all other settings are configured at the cluster or namespace level via ConfigMaps.

```yaml
apiVersion: tekton.dev/v1
kind: Pipeline
metadata:
  name: release-pipeline
  annotations:
    tekton.dev/artifact-storage-oci-repository: "registry.example.com/releases"
spec:
  tasks:
    - name: build
      taskSpec:
        # ...
```

#### Level 1: PipelineRun Annotations (highest priority)

Override storage config for a single PipelineRun. These annotations take the highest priority:

```yaml
apiVersion: tekton.dev/v1
kind: PipelineRun
metadata:
  generateName: release-
  annotations:
    tekton.dev/artifact-storage-oci-repository: "registry.example.com/staging"
    tekton.dev/artifact-storage-inline-threshold: "256"
spec:
  pipelineRef:
    name: release-pipeline
```

The same annotations work on TaskRuns:

```yaml
apiVersion: tekton.dev/v1
kind: TaskRun
metadata:
  generateName: build-
  annotations:
    tekton.dev/artifact-storage-oci-repository: "registry.example.com/dev"
spec:
  taskRef:
    name: build-task
```

### Annotation Reference

Only the following annotations are supported at the Pipeline/PipelineRun level. All other artifact storage settings must be configured via cluster or namespace ConfigMaps.

| Annotation | Type | Description |
|------------|------|-------------|
| `tekton.dev/artifact-storage-oci-repository` | string | Base OCI repository URL (must not be empty) |
| `tekton.dev/artifact-storage-inline-threshold` | integer (0-1024) | Max bytes for inline storage in status |

The inline threshold (up to 1024 bytes) applies to each artifact's base64-encoded content. Kubernetes separately limits each container's entire termination message to 4096 bytes. That message includes all inline artifacts, Task and Step results, Task and Step provenance, and JSON serialization overhead. When a backend is configured, an artifact is uploaded there if it exceeds the inline threshold or if inlining it would push the combined termination message above 4096 bytes. The entrypoint checks all collected outputs together and can move an earlier inline artifact to the backend when a later output makes the message too large.

### Validation

Invalid configurations are rejected at admission time (when you create the resource), not at runtime. For example:

- Setting `oci-repository` without `enabled: true` is rejected
- Invalid boolean or integer annotation values are rejected
- The error message includes the full field path (e.g. `spec.pipelineSpec.tasks[0].taskSpec.artifacts`)

## Artifact Registry Credentials

When artifact storage is enabled with the `oci` backend, the controller needs credentials to push and pull artifacts from the OCI registry. Credentials are resolved using a two-method fallback chain:

### Method 1: Dedicated Secret (recommended)

Create a Kubernetes Secret named `tekton-artifact-registry-credentials` in the Tekton Pipelines installation namespace (typically `tekton-pipelines`). This secret is used exclusively for artifact operations and is independent of any user-level credentials.

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: tekton-artifact-registry-credentials
  namespace: tekton-pipelines
type: kubernetes.io/dockerconfigjson
data:
  .dockerconfigjson: <base64-encoded docker config JSON>
```

The secret name `tekton-artifact-registry-credentials` is hardcoded and cannot be changed. Only a cluster administrator with access to the Tekton installation namespace can create or modify this secret.

When this secret exists, its credentials are mounted into task pods at `/tekton/artifacts/.docker/config.json` and used by the entrypoint to authenticate with the artifact registry. The entrypoint loads these credentials as a dedicated keychain and combines them with the default keychain using a multi-keychain approach, so artifact credentials do not interfere with user-provided credentials for other registries.

### Method 2: ServiceAccount ImagePullSecrets (fallback)

If the `tekton-artifact-registry-credentials` secret does not exist, the controller falls back to resolving credentials from the ServiceAccount's `imagePullSecrets` associated with the PipelineRun or TaskRun. This method requires no additional configuration beyond the standard Kubernetes ServiceAccount setup.

## Status and Provenance

### TaskRun Status

After a TaskRun completes, artifact metadata is recorded in `status.artifacts`:

```json
{
  "status": {
    "artifacts": {
      "outputs": [
        {
          "name": "build-output",
          "values": [
            {
              "uri": "registry.example.com/tekton-artifacts@sha256:abc123...",
              "digest": {
                "sha256": "abc123..."
              }
            }
          ]
        }
      ]
    }
  }
}
```

For reference artifacts, the recorded URI and digest match exactly what the step wrote. For content artifacts, the URI points to the OCI manifest that Tekton uploaded.

Small content artifacts may be inlined in the status (if below the `inline-threshold`), in which case the value includes an `inline` field with the base64-encoded content instead of a `uri`.

### PipelineRun Status

PipelineRun status aggregates declared Pipeline-level artifact outputs at completion:

```json
{
  "status": {
    "artifacts": {
      "outputs": [
        {
          "name": "image",
          "values": [
            {
              "uri": "registry.example.com/myapp@sha256:abc123...",
              "digest": {
                "sha256": "abc123..."
              }
            }
          ]
        }
      ]
    }
  }
}
```

### SLSA Subject Marking

To designate an artifact as a [SLSA build subject](https://slsa.dev/spec/v1.0/provenance#schema), set `subject: true` on the output artifact declaration:

```yaml
spec:
  artifacts:
    outputs:
      - name: image
        type: reference
        subject: true
```

When [Tekton Chains](https://github.com/tektoncd/chains) generates SLSA provenance, artifacts marked with `subject: true` are treated as the primary build outputs (subjects). All other artifacts are treated as byProducts.

## Full Examples

### Content Artifact Pipeline

This example demonstrates a Pipeline where one Task produces a content artifact and another Task consumes it. The artifact is automatically uploaded to and downloaded from the OCI registry.

**Producer Task:**

```yaml
apiVersion: tekton.dev/v1
kind: Task
metadata:
  name: produce-greeting
spec:
  artifacts:
    outputs:
      - name: greeting
        type: content
  steps:
    - name: produce
      image: busybox
      script: |
        printf 'hello from a content artifact' > $(outputs.greeting.path)/greeting.txt
```

**Consumer Task:**

```yaml
apiVersion: tekton.dev/v1
kind: Task
metadata:
  name: consume-greeting
spec:
  artifacts:
    inputs:
      - name: greeting
  results:
    - name: greeting
  steps:
    - name: consume
      image: busybox
      script: |
        cat $(inputs.greeting.path)/greeting.txt | tee $(results.greeting.path)
```

**Pipeline:**

```yaml
apiVersion: tekton.dev/v1
kind: Pipeline
metadata:
  name: greeting-pipeline
spec:
  # Pipeline-level artifact declarations to show as pipelinerun status
  artifacts:
    outputs:
      - name: produced-data
        description: "produced data"
        from: tasks.produce.outputs.greeting
  tasks:
    - name: produce
      taskRef:
        name: produce-greeting
    - name: consume
      taskRef:
        name: consume-greeting
      artifacts:
        inputs:
          - name: greeting
            from: tasks.produce.outputs.greeting
```

**PipelineRun:**

```yaml
apiVersion: tekton.dev/v1
kind: PipelineRun
metadata:
  generateName: greeting-
spec:
  pipelineRef:
    name: greeting-pipeline
```

When you run this Pipeline:

1. The `produce` Task writes `greeting.txt` to `$(outputs.greeting.path)`.
2. The entrypoint uploads the file to the OCI registry configured in `config-artifact-storage`.
3. The `consume` Task's `artifact-fetch` init container downloads the artifact from the registry.
4. The `consume` step reads `greeting.txt` from `$(inputs.greeting.path)`.
5. Because the Pipeline declares `artifacts.outputs` with `from: tasks.produce.outputs.greeting`, the PipelineRun status surfaces the artifact as `produced-data` with its digest-addressed OCI URI.

**Output of Pipelinerun:**
```yaml
apiVersion: tekton.dev/v1
kind: PipelineRun
metadata:
  ...
  ...
spec:
  pipelineRef:
    name: greeting-pipeline
  taskRunTemplate:
    serviceAccountName: default
  timeouts:
    pipeline: 1h0m0s
status:
  artifacts:
    outputs:
    - name: produced-data
      values:
      - digest:
          sha256: d9ab63ebe8e7875187afb8d09ddc142538105fc9d38d5fe6e406b3c4924c203a
        ref:
          backend: oci
          contentType: application/octet-stream
          digest: sha256:d9ab63ebe8e7875187afb8d09ddc142538105fc9d38d5fe6e406b3c4924c203a
          location: quay.io/savitaashture/tekton-artifacts/greeting@sha256:641afff5535d0d3f84220399c846042a12777f6e53acafc0b4b1e2f64c748d3b
        size: 135
        uri: quay.io/savitaashture/tekton-artifacts/greeting@sha256:641afff5535d0d3f84220399c846042a12777f6e53acafc0b4b1e2f64c748d3b
  childReferences:
  - apiVersion: tekton.dev/v1
  ...
  ...
```

### Reference Artifact TaskRun

This example demonstrates a standalone TaskRun that records a reference artifact — a pointer to a container image the Task pushed to a registry.

```yaml
apiVersion: tekton.dev/v1
kind: TaskRun
metadata:
  generateName: image-build-
spec:
  taskSpec:
    artifacts:
      outputs:
        - name: image
          type: reference
          subject: true
    steps:
      - name: build
        image: busybox
        script: |
          # In a real scenario, this would be a kaniko/buildah build that
          # pushes an image and captures the digest.
          echo -n "registry.example.com/myapp@sha256:abc123..." > $(outputs.image.uri)
```

After this TaskRun completes, `status.artifacts.outputs` contains the recorded URI and digest. No upload is performed by Tekton — the step is responsible for pushing the image. Setting `subject: true` means Tekton Chains will treat this as a SLSA build subject.

---

## Comparison: Declarative API vs Step-Level Provenance API

Tekton provides two artifact APIs. The **Declarative Artifacts API** (TEP-0192/0193, described above) is the recommended approach for new Tasks. The **Step-Level Provenance API** (TEP-0147, described below) is the original approach and remains available for backward compatibility.

| | Declarative Artifacts API (TEP-0192/0193) | Step-Level Provenance API (TEP-0147) |
|---|---|---|
| **How to define** | `spec.artifacts.inputs/outputs` on the Task | No declaration — steps write JSON manually |
| **How to produce** | Write files to `$(outputs.<name>.path)` or a URI to `$(outputs.<name>.uri)` | Write JSON to `$(step.artifacts.path)` or `$(artifacts.path)` |
| **Content transport** | Automatic — Tekton uploads/downloads via OCI registry | None — users must handle transport themselves (e.g., shared PVCs) |
| **Pipeline data flow** | `artifacts.inputs[].from: tasks.<task>.outputs.<name>` with automatic ordering | `$(tasks.<task>.outputs.<name>)` variable substitution with manual `runAfter` |
| **SLSA subject marking** | `subject: true` on the artifact declaration | `"buildOutput": true` in the JSON payload |
| **Validation** | Admission-time validation of declarations | No validation — raw JSON written by the step |
| **Status** | `taskRun.status.artifacts` with URIs and digests | `taskRun.status.steps[].artifacts` with manually written metadata |

> **Recommendation:** Use the Declarative Artifacts API for new Tasks. It provides automatic transport, admission-time validation, and first-class pipeline-level bindings. The Step-Level Provenance API remains useful for recording provenance metadata about artifacts managed entirely outside of Tekton.

---

## Step-Level Artifact Provenance (Legacy)

> **Note:** The step-level artifact provenance API described below (TEP-0147) predates the [Declarative Artifacts API](#declarative-artifacts-api). It allows steps to manually write artifact metadata as JSON but provides no automatic transport or pipeline-level bindings. For new Tasks, prefer the Declarative Artifacts API above.
>
> **Key difference for SLSA:** This API uses `"buildOutput": true` inside the JSON payload to mark SLSA subjects. The Declarative API replaces this with `subject: true` on the artifact declaration itself.

### Artifact Provenance Data
Artifacts fall into two categories:

 - Inputs: Artifacts downloaded and used by the Step/Task.
 - Outputs: Artifacts created and uploaded by the Step/Task.

Example Structure:
```json
{
  "inputs":[
    {
      "name": "<input-category-name>", 
      "values": [
        {
          "uri": "pkg:github/package-url/purl-spec@244fd47e07d1004f0aed9c", 
          "digest": { "sha256": "b35caccc..." }
        }
      ]
    }
  ],
  "outputs": [
    {
      "name": "<output-category-name>",
      "values": [
        {
          "uri": "pkg:oci/nginx:stable-alpine3.17-slim?repository_url=docker.io/library",
          "digest": {
            "sha256": "df85b9e3...",
            "sha1": "95588b8f..."
          }
        }
      ]
    }
  ]
}

```

The content is written by the `Step` to a file `$(step.artifacts.path)`:

```yaml
apiVersion: tekton.dev/v1
kind: TaskRun
metadata:
  generateName: step-artifacts-
spec:
  taskSpec:
    description: |
      A simple task that populates artifacts to TaskRun stepState
    steps:
      - name: artifacts-producer
        image: bash:latest
        script: |
          cat > $(step.artifacts.path) << EOF
          {
            "inputs":[
              {
                "name":"source",
                "values":[
                  {
                    "uri":"pkg:github/package-url/purl-spec@244fd47e07d1004f0aed9c",
                    "digest":{
                      "sha256":"b35cacccfdb1e24dc497d15d553891345fd155713ffe647c281c583269eaaae0"
                    }
                  }
                ]
              }
            ],
            "outputs":[
              {
                "name":"image",
                "values":[
                  {
                    "uri":"pkg:oci/nginx:stable-alpine3.17-slim?repository_url=docker.io/library",
                    "digest":{
                      "sha256":"df85b9e3983fe2ce20ef76ad675ecf435cc99fc9350adc54fa230bae8c32ce48",
                      "sha1":"95588b8f34c31eb7d62c92aaa4e6506639b06ef2"
                    }
                  }
                ]
              }
            ]
          }
          EOF
```

It is recommended to use [purl format](https://github.com/package-url/purl-spec/blob/master/PURL-SPECIFICATION.rst) for artifacts uri as shown in the example. 

#### Output Artifacts in SLSA Provenance (Legacy)

> **Note:** The declarative API uses `subject: true` on the artifact declaration instead of `"buildOutput": true` in JSON. See [SLSA Subject Marking](#slsa-subject-marking).

Artifacts are classified as either:

- Build Outputs - packages, images, etc. that are being published by the build.
- Build Byproducts - logs, caches, etc. that are incidental artifacts that are produced by the build.

By default, Tekton Chains will consider all output artifacts as `byProducts` when generating in the [SLSA provenance](https://slsa.dev/spec/v1.0/provenance). In order to treat an artifact as a [subject](https://slsa.dev/spec/v1.0/provenance#schema) of the build, you must set a boolean field `"buildOutput": true` for the output artifact.

e.g.  
```yaml
apiVersion: tekton.dev/v1
kind: TaskRun
metadata:
  generateName: step-artifacts-
spec:
  taskSpec:
    description: |
      A simple task that populates artifacts to TaskRun stepState
    steps:
      - name: artifacts-producer
        image: bash:latest
        script: |
          cat > $(artifacts.path) << EOF
          {
            "outputs":[
              {
                "name":"image",
                "buildOutput": true,
                "values":[
                  {
                    "uri":"pkg:oci/nginx:stable-alpine3.17-slim?repository_url=docker.io/library",
                    "digest":{
                      "sha256":"df85b9e3983fe2ce20ef76ad675ecf435cc99fc9350adc54fa230bae8c32ce48",
                      "sha1":"95588b8f34c31eb7d62c92aaa4e6506639b06ef2"
                    }
                  }
                ]
              }
            ]
          }
          EOF
```

This informs Tekton Chains your desire to handle the artifact.

> [!TIP] 
> When authoring a `StepAction` or a `Task`, you can parametrize this field to allow users to indicate their desire depending on what they are uploading - this can be useful for actions that may produce either a build output or a byproduct depending on the context!

### Passing Artifacts Between Steps
You can pass artifacts from one step to the next using:
- Specific Artifact: `$(steps.<step-name>.inputs.<artifact-category-name>)` or `$(steps.<step-name>.outputs.<artifact-category-name>)`

The example below shows how to access the previous' step artifacts from another step in the same task

```yaml
apiVersion: tekton.dev/v1
kind: TaskRun
metadata:
  generateName: step-artifacts-
spec:
  taskSpec:
    description: |
      A simple task that populates artifacts to TaskRun stepState
    steps:
      - name: artifacts-producer
        image: bash:latest
        script: |
          # the script is for creating the output artifacts
          cat > $(step.artifacts.path) << EOF
          {
            "inputs":[
              {
                "name":"source",
                "values":[
                  {
                    "uri":"pkg:github/package-url/purl-spec@244fd47e07d1004f0aed9c",
                    "digest":{
                      "sha256":"b35cacccfdb1e24dc497d15d553891345fd155713ffe647c281c583269eaaae0"
                    }
                  }
                ]
              }
            ],
            "outputs":[
              {
                "name":"image",
                "values":[
                  {
                    "uri":"pkg:oci/nginx:stable-alpine3.17-slim?repository_url=docker.io/library",
                    "digest":{
                      "sha256":"df85b9e3983fe2ce20ef76ad675ecf435cc99fc9350adc54fa230bae8c32ce48",
                      "sha1":"95588b8f34c31eb7d62c92aaa4e6506639b06ef2"
                    }
                  }
                ]
              }
            ]
          }
          EOF
      - name: artifacts-consumer
        image: bash:latest
        script: |
          echo $(steps.artifacts-producer.outputs.image)
```


The resolved value of `$(steps.<step-name>.outputs.<artifact-category-name>)` is the values of an artifact. For this example, 
`$(steps.artifacts-producer.outputs.image)` is resolved to 
```json
[
                  {
                    "uri":"pkg:oci/nginx:stable-alpine3.17-slim?repository_url=docker.io/library",
                    "digest":{
                      "sha256":"df85b9e3983fe2ce20ef76ad675ecf435cc99fc9350adc54fa230bae8c32ce48",
                      "sha1":"95588b8f34c31eb7d62c92aaa4e6506639b06ef2"
                    }
                  }
]
```

### Passing Artifacts Between Tasks (Legacy)
You can pass artifacts from one task to the another using:

- Specific Artifact: `$(tasks.<task-name>.inputs.<artifact-category-name>)` or `$(tasks.<task-name>.outputs.<artifact-category-name>)`

The example below shows how to access the previous' task artifacts from another task in a pipeline

```yaml
apiVersion: tekton.dev/v1
kind: PipelineRun
metadata:
  generateName: pipelinerun-consume-tasks-artifacts
spec:
  pipelineSpec:
    tasks:
      - name: produce-artifacts-task
        taskSpec:
          description: |
            A simple task that produces artifacts
          steps:
            - name: produce-artifacts
              image: bash:latest
              script: |
                #!/usr/bin/env bash
                cat > $(artifacts.path) << EOF
                {
                  "inputs":[
                    {
                      "name":"input-artifacts",
                      "values":[
                        {
                          "uri":"pkg:example.github.com/inputs",
                          "digest":{
                            "sha256":"b35cacccfdb1e24dc497d15d553891345fd155713ffe647c281c583269eaaae0"
                          }
                        }
                      ]
                    }
                  ],
                  "outputs":[
                    {
                      "name":"image",
                      "values":[
                        {
                          "uri":"pkg:github/package-url/purl-spec@244fd47e07d1004f0aed9c",
                          "digest":{
                            "sha256":"df85b9e3983fe2ce20ef76ad675ecf435cc99fc9350adc54fa230bae8c32ce48",
                            "sha1":"95588b8f34c31eb7d62c92aaa4e6506639b06ef2"
                          }
                        }
                      ]
                    }
                  ]
                }
                EOF
      - name: consume-artifacts
        runAfter:
          - produce-artifacts-task
        taskSpec:
          steps:
            - name: artifacts-consumer-python
              image: python:latest
              script: |
                #!/usr/bin/env python3
                import json
                data = json.loads('$(tasks.produce-artifacts-task.outputs.image)')
                if data[0]['uri'] != "pkg:github/package-url/purl-spec@244fd47e07d1004f0aed9c":
                  exit(1)
```


Similar to Step Artifacts. The resolved value of `$(tasks.<task-name>.outputs.<artifact-category-name>)` is the values of an artifact. For this example,
`$(tasks.produce-artifacts-task.outputs.image)` is resolved to
```json
[
  {
    "uri":"pkg:example.github.com/inputs",
    "digest":{
      "sha256":"b35cacccfdb1e24dc497d15d553891345fd155713ffe647c281c583269eaaae0"
    }
 }
]
```
