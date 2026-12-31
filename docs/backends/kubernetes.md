# Kubernetes backend

See [service configuration](../configuration.md) for authentication and precedence,
or [Helm deployment](../helm.md) to run the worker inside the cluster.
The [complete Kubernetes example](../examples/kubernetes.yaml) illustrates every
non-legacy backend option except the mutually exclusive `workspace_size_limit`,
which has its own example below.

## Configuration reference

All keys below are under `backend.kubernetes`:

| Key | Default | Example / purpose |
| --- | --- | --- |
| `namespace` | `default` | `agents`; task and preflight namespace. Helm defaults this to the release namespace. |
| `kubeconfig` | Automatic | `/path/to/kubeconfig`; explicit cluster credentials, otherwise in-cluster config then standard kubeconfig rules. |
| `clientConfig.QPS` | `5` | `10`; API requests per second; `0` uses the SDK default. |
| `clientConfig.burst` | `10` | `20`; API request burst; `0` uses the SDK default. |
| `default_image` | Run environment image, then `ubuntu:22.04` | `registry.internal/dev:approved`; fallback when the run has no environment image. |
| `image_pull_policy` | `IfNotPresent` | `Always`, `IfNotPresent`, or `Never`. |
| `use_image_volumes` | Automatic probe | `true` requires native image volumes; `false` always copies sidecars. |
| `preflight_image` | `busybox:1.36` | `registry.internal/busybox:1.36`; startup probe image. |
| `preflight_timeout` | `15s` | `5m`; positive Go duration for each startup preflight wait. |
| `preflight_resources` | Requests `10m` CPU / `16Mi`; limits `100m` / `64Mi` | Kubernetes ResourceRequirements for startup preflight containers. |
| `sidecar_image_mappings` | `{}` | [Repository-to-image map](../images.md#remapping-sidecar-images). |
| `sidecar_image` | Unset | Legacy mapping: `registry.internal/warp-agent:approved`; not with non-empty mappings. |
| `coding_cli_sidecars` | `{}` | Legacy harness mapping; example below. Not with non-empty mappings. |
| `setup_command` | Unset | `/opt/oz/setup.sh`; runs in a setup init container via `/bin/sh -c`, in `/workspace`. Write agent variables to `$OZ_ENVIRONMENT_FILE`. |
| `teardown_command` | Unset | `/opt/oz/teardown.sh`; task container `preStop` hook via `/bin/sh -c`, not a guaranteed post-success hook. |
| `extra_labels` | `{}` | `{team: platform}`; task Job and Pod labels, with worker identity labels applied last. |
| `extra_annotations` | `{}` | `{owner: platform}`; task Job and Pod annotations. Overrides the [scale-down protection](#protecting-tasks-from-node-scale-down) default. |
| `active_deadline_seconds` | No cap in worker YAML; Helm `28800` | `28800`; Job wall-clock deadline in seconds. Omit in worker YAML, or set Helm value to `null`, for no cap. |
| `ttl_seconds_after_finished` | `86400` | `3600`; retained finished Job lifetime in seconds when cleanup is enabled. Ignored when `cleanup: false`. |
| `workspace_size_limit` | Unset | `10Gi`; caps the workspace `emptyDir`. Not with `task_volume` or its alias. |
| `task_volume` | Unset | Dedicated ephemeral PVC; fields and restrictions below. |
| `workspace_volume` | Unset | Compatibility alias with the same fields as `task_volume`; set only one. |
| `unschedulable_timeout` | `10m` | `2m`; Go duration Pod-age threshold; `0s` disables fail-fast. |
| `pod_template` | `{}` | Raw Kubernetes PodSpec for task scheduling, resources, secrets, services, and volumes. |

`task_volume` has four fields:

| Key | Default | Example / purpose |
| --- | --- | --- |
| `base_size` | Required | `32Gi`; positive Kubernetes quantity. |
| `size_per_compute_unit` | `0` | `8Gi`; non-negative increment per compute unit. |
| `storage_class` | Cluster default | `standard-rwo`; dynamically provisioned StorageClass. |
| `paths` | `["/workspace"]` | `["/workspace", "/home/agent", "/tmp"]`; clean, absolute, non-overlapping paths, including `/workspace`. |

For an `emptyDir` size cap instead of a dedicated disk, replace `task_volume`
with:

```yaml
worker_id: my-worker
backend:
  kubernetes:
    workspace_size_limit: 10Gi
```

For compatibility with the old disk key, the same dedicated disk can be set as:

```yaml
worker_id: my-worker
backend:
  kubernetes:
    workspace_volume:
      base_size: 32Gi
      size_per_compute_unit: 8Gi
      storage_class: standard-rwo
      paths: ["/workspace", "/home/agent", "/tmp"]
```

Do not combine these examples. Prefer `task_volume` for new configurations.

## Cluster and task configuration

The Kubernetes backend creates one Job per task. Cluster selection is controlled by the Kubernetes client config:

- `backend.kubernetes.kubeconfig` points to an explicit kubeconfig file
- if `kubeconfig` is omitted, the worker uses in-cluster config when running inside Kubernetes
- otherwise it falls back to the default kubeconfig loading rules and uses the current context

Example config:

```yaml
worker_id: "my-worker"
backend:
  kubernetes:
    kubeconfig: "/path/to/kubeconfig"
    namespace: "agents"
    default_image: "my-registry.io/dev-image:latest"
    unschedulable_timeout: "2m"
    preflight_timeout: "5m"
    pod_template:
      nodeSelector:
        kubernetes.io/os: linux
      containers:
        - name: task
          resources:
            requests:
              cpu: "2"
              memory: 4Gi
```

Notes:

- `default_image` sets the Docker image for task Jobs when no Warp environment is configured on the run; this lets you skip creating a Warp environment entirely if all your tasks use the same base image (precedence: Warp environment image > `default_image` > `ubuntu:22.04`)
- `namespace` selects the namespace inside the chosen cluster; it does not choose the cluster itself, and defaults to `default` when omitted
- `unschedulable_timeout` controls the Pod-age threshold for failing an unschedulable task; it defaults to `10m` to allow node autoscaling, and `0s` disables that fail-fast behavior
- `image_pull_policy` defaults to `IfNotPresent`
- the worker owns a set of names in the task container's environment and writes them last, so an entry with one of these names in `task_env` or `pod_template` is overwritten rather than honoured: `OZ_RUN_ID`, `OZ_WORKER_BACKEND`, `OZ_WORKSPACE_ROOT`, `OZ_ENVIRONMENT_FILE`, and the `WARP_`-prefixed name of each (`WARP_RUN_ID` and so on). Pick different names for operator-supplied variables. Warp reserves the `WARP_` names against managed secrets too, but a worker's own config is yours, so nothing stops you setting them — they just will not survive
- `sidecar_image` is a legacy shorthand for mapping the official warp-agent repository to a custom image, with the same [remapping rules](../images.md#remapping-sidecar-images) as Docker
- `coding_cli_sidecars` is a legacy shorthand mapping a harness config name (e.g. `claude`, `codex`) to a custom image for its official Warp CLI and ACP repositories. It affects only assigned sidecars; it does not inject missing sidecars or match by mount path. Neither legacy option can be combined with non-empty `sidecar_image_mappings`. Example:

```yaml
worker_id: my-worker
backend:
  kubernetes:
    sidecar_image: "registry.internal.example.com/warp-agent:approved"
    coding_cli_sidecars:
      claude: "registry.internal.example.com/my-claude-wrapper:v1"
```

  The custom image must have the harness binary reachable in the path that the Warp agent entrypoint scans (typically `/usr/local/bin` inside the sidecar image). `claude` must be in `PATH` when the harness process is invoked
- when `use_image_volumes` is omitted, the worker probes native image-volume support with a real startup Job. A successful probe enables image volumes; any failure, including an inconclusive timeout or registry/network error, is logged and falls back to root init containers that materialize sidecars into `emptyDir` volumes
- set `use_image_volumes: true` to require native image volumes and fail worker startup if the probe fails, or `use_image_volumes: false` to skip the image-volume probe and always use the legacy copy path
- image-volume sidecar mounts are read-only. When image volumes are enabled, each read-only sidecar uses an image volume, while each read-write sidecar uses a root init container to copy its contents into an `emptyDir`. A task can mix both paths in automatic or forced-on mode; writable sidecars still require permission to run root init containers
- Kubernetes `1.35+` is the recommended and tested target for `use_image_volumes: true`; Kubernetes `1.33`-`1.34` may work if `ImageVolume` is enabled and the container runtime supports image volumes
- the worker runs short-lived startup preflight Jobs and waits for either preflight success or an early controller, mount, or admission failure. Automatic mode reuses the image-volume preflight as its capability probe and then verifies the legacy path before falling back
- `preflight_timeout` bounds each startup preflight wait and defaults to `15s` when omitted. Set a positive Go duration such as `"5m"` to allow cold-node provisioning, image pulls, and mounts on autoscaled clusters. In automatic mode, the image-volume probe and any legacy fallback each get this timeout. Early failures and caller cancellation still stop the wait; task execution deadlines are unchanged. For Helm, set `kubernetesBackend.preflightTimeout`.
- `preflight_image` defaults to `busybox:1.36`; set it if your cluster only allows pulling startup-preflight images from an internal or allowlisted registry
- `pod_template` accepts standard Kubernetes PodSpec YAML and is the declarative way to configure task pod scheduling, service accounts, image pull secrets, resources, and environment
- when using `pod_template`, define a container named `task` if you want to customize the main task container directly; otherwise the worker appends its own `task` container to the PodSpec
- when a run's runner specifies an instance shape, the worker sets the `task` container's CPU and memory **requests and limits** from that shape on a per-run basis, overriding any matching `resources` set on the `task` container in `pod_template` (other resource entries are preserved). Runs whose runner has no instance shape keep your `pod_template`/cluster defaults unchanged. The Docker backend applies the same shape as container CPU/memory limits; the Direct backend runs on the host and does not enforce shapes
- when a run's runner specifies an OS/architecture (sent as an OCI platform, e.g. `linux`/`arm64`), the worker steers the task pod toward nodes with that platform. By default this is a lowest-weight preference: a cluster with no matching node still schedules the pod, and preferred node affinity from `pod_template` carries at least as much weight. When the runner marks its platform `strict`, the platform becomes a requirement, and a platform no node can satisfy leaves the pod Pending, the same failure mode as an unsatisfiable instance shape (preferred vs. required node affinity on `kubernetes.io/os` / `kubernetes.io/arch`). `nodeSelector` / `affinity` from `pod_template` are preserved
- by default `/workspace` is an `emptyDir`, which counts against the task pod's ephemeral-storage limit together with the container's writable layer and any copied sidecars; `workspace_size_limit` caps that `emptyDir` without adding space. To give each task pod a disk of its own for what the task writes, set `task_volume`:

```yaml
backend:
  kubernetes:
    task_volume:
      base_size: "32Gi"
      size_per_compute_unit: "8Gi" # optional
      storage_class: "standard-rwo" # optional; defaults to the cluster default StorageClass
      paths: ["/workspace", "/home/agent", "/tmp"] # optional; defaults to ["/workspace"]
```

  Each task pod then mounts the listed `paths` from a [generic ephemeral volume](https://kubernetes.io/docs/concepts/storage/ephemeral-volumes/#generic-ephemeral-volumes): Kubernetes provisions a PersistentVolumeClaim with the pod and deletes it with the pod, and the volume is not charged to the pod's ephemeral storage. This is the way to get more room than a platform-imposed ephemeral-storage ceiling allows, such as the 10 GiB that GKE Autopilot allows general-purpose pods. The requested size is `base_size` plus `size_per_compute_unit` for each compute unit of the `task` container, where a unit is 1 vCPU or 2 GiB of memory (whichever count is larger, rounded up) taken from the run's instance shape, or from the `pod_template` resources when the runner has none. With the example above, a 2 vCPU / 4 GiB run gets 48Gi and an 8 vCPU / 32 GiB run gets 160Gi; omit `size_per_compute_unit` for one fixed size. Things to know before enabling it:
  - the cluster must support dynamic provisioning for the chosen StorageClass, and the namespace needs enough PersistentVolumeClaim and storage quota for every concurrent task and standby pod
  - the worker adds a root init container named `prepare-workspace` (using the task image) that creates the workspace directory and makes it world-writable, so the namespace must admit root init containers
  - sidecars that are copied rather than mounted as image volumes are copied onto the volume too, each into a directory of its own, so they stop counting against ephemeral storage as well
  - `paths` defaults to `/workspace` alone, and a list you set must include `/workspace`, which starts empty and world-writable as it does on an `emptyDir`. The workspace is rarely the only place a task writes: package managers and compilers keep their caches under the user's home directory, and many tools use `/tmp`, all of which stays in the container's writable layer. Add such directories to `paths` to back them with the same volume. Each must be a clean absolute path that does not overlap another entry, and a task whose sidecar mounts at or under one of them is rejected. Because the mount hides the image's own directory, `prepare-workspace` first copies what the image has at each path other than `/workspace`, keeping its owner and mode, which lengthens startup in proportion to the amount copied; it needs `cp -a` and a `stat` that accepts `-c` in the task image (GNU coreutils and BusyBox both provide them). A path the image does not have is created empty, owned by root with mode `0755`, so a non-root task user can write to it only once something running as root hands it over. The Warp agent entrypoint does that for the home directory of the user it creates, which is `/home/agent` unless the image defines that user differently
  - anything the task writes outside the listed paths still lands in the container's writable layer and counts against ephemeral storage
  - the requested size covers every listed path and the copied sidecars together
  - provisioning and attaching a volume adds to pod startup time; a volume that cannot be provisioned keeps the pod Pending until the task is failed by `unschedulable_timeout` or, at the latest, the Job's `active_deadline_seconds`
  - the volume lives as long as its pod, so failed task Jobs retained for debugging keep their volume until `ttl_seconds_after_finished` removes them
  - `task_volume` cannot be combined with `workspace_size_limit`; the worker's own RBAC is unchanged, because Kubernetes creates the claim on the pod's behalf
  - `workspace_volume` is the former name of `task_volume` and is still accepted with the same fields; setting both is an error. For Helm, the values are `kubernetesBackend.taskVolume.{baseSize,storageClass,sizePerComputeUnit,paths}`
- to run services (databases, brokers, caches, etc.) alongside the task container, declare them in `pod_template.initContainers` with `restartPolicy: Always` (native sidecar containers). Matching Kubernetes Job semantics, the worker ignores their exit codes when detecting task failure: the kubelet stops sidecars with SIGTERM after the task container finishes, so services that exit non-zero on SIGTERM (e.g. JVM-based services exiting 143) do not fail the task. Init containers without `restartPolicy` remain run-to-completion setup steps whose non-zero exit fails the task
- use `valueFrom.secretKeyRef` inside `pod_template` to inject Kubernetes Secret values into task container environment variables:

```yaml
pod_template:
  containers:
    - name: task
      env:
        - name: MY_SECRET
          valueFrom:
            secretKeyRef:
              name: my-k8s-secret
              key: secret-key
```

## Protecting tasks from node scale-down

A cluster autoscaler can remove an underused node while a task is still running on
it. Task Jobs are not retried, so the run fails. To prevent this, the worker sets
`cluster-autoscaler.kubernetes.io/safe-to-evict: "false"` on task and standby Pods.

Nodes then stay up until their tasks and standbys finish, which can slow scale-down
and increase cost. Set `active_deadline_seconds` to bound this. To allow eviction,
override the default:

```yaml
worker_id: my-worker
backend:
  kubernetes:
    extra_annotations:
      cluster-autoscaler.kubernetes.io/safe-to-evict: "true"
```

The worker does not add the default when `pod_template` selects or tolerates GKE
Spot capacity, selects a GKE compute class, or uses inter-Pod affinity. GKE
Autopilot rejects Spot Pods with this annotation and does not support it with the
others. On GKE Standard, you can opt in through `extra_annotations`.

On GKE Autopilot, these are
[extended duration Pods](https://cloud.google.com/kubernetes-engine/docs/how-to/extended-duration-pods):
they run on their own nodes where possible, can have higher minimum resource
requests, and are limited to 50 distinct CPU request values per cluster.

The annotation does not prevent priority preemption, manual drains, node repairs,
or VM maintenance. Karpenter does not use it; set `karpenter.sh/do-not-disrupt: "true"`
in `extra_annotations` instead. When a disruption does end a task, the worker
reports `node_scale_down`, `pod_preempted`, or `pod_disrupted` where Kubernetes
provides enough evidence.

## Kubernetes client rate limits

Kubernetes workers share Job and Pod informers across concurrent tasks. Custom
service-account Roles must allow `list` and `watch` on `batch/jobs` and core
`pods`; the Helm chart's Role already grants these permissions.

The Kubernetes API client uses client-go's defaults of 5 requests per second
with a burst of 10. Set `backend.kubernetes.clientConfig.QPS` and
`backend.kubernetes.clientConfig.burst` in the config file, or
`kubernetesBackend.clientConfig.QPS` and `kubernetesBackend.clientConfig.burst`
in Helm values.
Nonzero CLI flags `--kubernetes-qps` and `--kubernetes-burst` override file
settings. Zero or omitted settings use the defaults; negative values and
non-finite QPS are rejected.

## Self-hosted credential proxy

Set top-level `credential_proxy_url` (or `OZ_CREDENTIAL_PROXY_URL` /
`--credential-proxy-url`) to a Service or cluster-reachable address for your
`warp-credential-proxy`. Loopback URLs (`localhost`, `127.0.0.0/8`, `::1`) are
rejected at startup. For proxied tasks, the worker injects the proxy variables
and `WARP_CREDENTIAL_PROXY_CA_CERT` into the `task` container only (the `setup`
init container does not receive them), and the task wrapper script writes
`/tmp/warp-credential-proxy/proxy-ca.pem` and
`/tmp/warp-credential-proxy/combined-ca.pem` before `exec`'ing
`/agent/entrypoint.sh`. Operator task environment variables (from `--env` or
`pod_template` `task` container `env`) must not override the proxy or CA
variables on a proxied task.
