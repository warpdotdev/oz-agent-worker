# Helm deployment

This repo includes a namespace-scoped Helm chart at
[`charts/oz-agent-worker`](../charts/oz-agent-worker).
Run the commands below from the repository root.

The chart deploys:

- a long-lived `Deployment` for `oz-agent-worker`
- a namespaced `ServiceAccount`
- a namespaced `Role` / `RoleBinding`
- a `ConfigMap` containing the worker config
- an optional `Secret` for `WARP_API_KEY` (or a reference to an existing `Secret`)

At runtime, the deployed worker connects outbound to Warp and creates one Kubernetes `Job` per task. The built-in Kubernetes Job controller then manages the task Pod lifecycle.

Recommended install flow:

```bash
kubectl create namespace agents
kubectl create secret generic oz-agent-worker \
  --from-literal=WARP_API_KEY="$WARP_API_KEY" \
  --namespace agents

helm install oz-agent-worker ./charts/oz-agent-worker \
  --namespace agents \
  --create-namespace \
  --set worker.workerId=my-worker \
  --set image.tag=v2026-06-01-10-09-37
```

Set `WARP_API_KEY` securely in your environment before these commands; the
`--from-literal` value is visible to local process inspection. For production,
prefer your cluster's secret-management integration to provision the Secret.

The chart assumes the worker runs inside the target cluster and uses in-cluster Kubernetes auth by default. It does not create CRDs or cluster-scoped RBAC. `image.tag` is required; set it explicitly to an immutable release.

## Values reference and examples

The chart configures the **Kubernetes backend**, not Docker, Direct, or Command.
The [worker YAML examples](README.md#choose-a-backend) are not Helm values files.
See [values.yaml](../charts/oz-agent-worker/values.yaml) for all default values.

| Values | Purpose / example |
| --- | --- |
| `nameOverride`, `fullnameOverride` | Override generated names, e.g. `oz` or `team-oz-worker`; empty uses chart/release names. |
| `image.repository`, `image.tag`, `image.pullPolicy`, `image.pullSecrets` | Worker Deployment image, required version, pull policy, and pull-secret references. Task images are configured separately. |
| `serviceAccount.create`, `serviceAccount.name`, `serviceAccount.annotations` | Create/annotate the worker account, or reuse one with `create: false` and `name: existing-worker`. |
| `rbac.create` | Create namespaced Role and RoleBinding (default `true`); disable only if equivalent permissions are provisioned separately. |
| `warp.apiKeySecret.create`, `warp.apiKeySecret.name`, `warp.apiKeySecret.key`, `warp.apiKeySecret.value` | Existing Secret by default (`oz-agent-worker`, key `WARP_API_KEY`). `create: true` renders the supplied `value` into a Secret; avoid committing credentials or putting them in Helm history. |
| `warp.webSocketURL`, `warp.serverRootURL` | Worker connection endpoints; defaults are in `values.yaml`. |
| `worker.workerId`, `worker.logLevel`, `worker.cleanup`, `worker.maxConcurrentTasks`, `worker.collectTaskLogs`, `worker.idleOnComplete` | Worker identity (required), logging and shared [service settings](configuration.md). |
| `worker.capacityLimits.cpu`, `worker.capacityLimits.memory` | Optional advertised worker capacity (`capacity_limits`); when set, both positive whole vCPUs (e.g. `"8"`) and positive whole GiB (e.g. `"24Gi"`) are required. |
| `worker.extraArgs`, `worker.extraEnv` | Additional CLI arguments / Kubernetes EnvVar list for the worker process, not the task. Example: `extraArgs: ["--max-prewarmed-sandboxes", "2"]`. |
| `worker.deploymentAnnotations`, `worker.podAnnotations`, `worker.podLabels` | Metadata maps for the long-lived Deployment / worker Pod. |
| `worker.terminationGracePeriodSeconds`, `worker.livenessProbe` | Shutdown grace (default `30`) and worker liveness; `livenessProbe: null` disables the probe. |
| `worker.podSecurityContext`, `worker.securityContext`, `worker.resources` | Worker Pod/container security and ResourceRequirements; example below. These do not configure task pods. |
| `worker.nodeSelector`, `worker.tolerations`, `worker.affinity` | Worker scheduling, e.g. `nodeSelector: {pool: workers}`. |
| `kubernetesBackend.namespace` | Task/preflight namespace; empty uses the release namespace. Cross-namespace tasks require separately provisioned worker RBAC in the target namespace. |
| `kubernetesBackend.clientConfig.QPS`, `kubernetesBackend.clientConfig.burst` | API client limits, default `5` / `10`. |
| `kubernetesBackend.defaultImage`, `kubernetesBackend.imagePullPolicy` | Task image fallback and pull policy. |
| `kubernetesBackend.useImageVolumes`, `kubernetesBackend.preflightImage`, `kubernetesBackend.preflightTimeout`, `kubernetesBackend.preflightResources` | Startup probing / sidecar mounting; examples below and [backend details](backends/kubernetes.md). |
| `kubernetesBackend.sidecarImageMappings`, `kubernetesBackend.sidecarImage` | Sidecar remapping or legacy warp-agent mapping; do not combine non-empty values. `coding_cli_sidecars` is only a worker YAML option, not a chart value. |
| `kubernetesBackend.setupCommand`, `kubernetesBackend.teardownCommand` | Task setup init container and task `preStop` hook. |
| `kubernetesBackend.extraLabels`, `kubernetesBackend.extraAnnotations` | Task Job and Pod metadata, not worker metadata. Annotations override the default [scale-down protection](backends/kubernetes.md#protecting-tasks-from-node-scale-down). |
| `kubernetesBackend.activeDeadlineSeconds` | Task wall-clock cap, default `28800` (8h); `null` disables. |
| `kubernetesBackend.ttlSecondsAfterFinished` | Retained finished Job TTL, default `86400` (24h); no TTL when `worker.cleanup: false`. |
| `kubernetesBackend.workspaceSizeLimit` | Workspace `emptyDir` cap, e.g. `10Gi`; cannot be combined with a task volume. |
| `kubernetesBackend.taskVolume.baseSize`, `kubernetesBackend.taskVolume.sizePerComputeUnit`, `kubernetesBackend.taskVolume.storageClass`, `kubernetesBackend.taskVolume.paths` | Dedicated task disk; enabled by non-empty `baseSize`. Example below. `kubernetesBackend.workspaceVolume` is the compatibility alias, with the same four fields; do not set both. |
| `kubernetesBackend.unschedulableTimeout`, `kubernetesBackend.podTemplate` | Unschedulable fail-fast duration (default `10m`, `0s` disables) and raw task PodSpec. |
| `metrics.enabled`, `metrics.exporter`, `metrics.port`, `metrics.extraEnv` | Export metrics (default disabled in Helm), exporter (`prometheus`, `otlp`, `console`, `none`), Prometheus port (default `9464`), and additional exporter environment. |
| `metrics.service.create`, `metrics.service.type`, `metrics.service.annotations` | Prometheus Service creation, type (default `ClusterIP`), and scrape annotations. |
| `metrics.podMonitor.create`, `metrics.podMonitor.interval`, `metrics.podMonitor.scrapeTimeout`, `metrics.podMonitor.additionalLabels` | Optional Prometheus Operator PodMonitor (requires its CRD); default intervals `30s` / `10s`. |

For example, save this as `worker-values.yaml`, replacing images, node labels,
secrets, and hook paths with resources in your cluster:

```yaml
image:
  repository: warpdotdev/oz-agent-worker
  tag: v2026-06-01-10-09-37
  pullPolicy: IfNotPresent
  pullSecrets: [{name: registry-credentials}]
serviceAccount:
  create: true
  annotations: {owner: platform}
warp:
  apiKeySecret:
    create: false
    name: oz-agent-worker
    key: WARP_API_KEY
worker:
  workerId: my-worker
  logLevel: info
  cleanup: true
  maxConcurrentTasks: 4
  collectTaskLogs: true
  idleOnComplete: 10m
  extraArgs: ["--max-prewarmed-sandboxes", "2"]
  extraEnv: [{name: OTEL_TRACES_EXPORTER, value: otlp}]
  deploymentAnnotations: {owner: platform}
  podAnnotations: {owner: platform}
  podLabels: {team: platform}
  terminationGracePeriodSeconds: 30
  resources:
    requests: {cpu: 100m, memory: 128Mi}
  nodeSelector: {pool: workers}
  tolerations:
    - {key: dedicated, operator: Equal, value: agents, effect: NoSchedule}
kubernetesBackend:
  namespace: agents
  clientConfig: {QPS: 10, burst: 20}
  defaultImage: registry.internal/dev:approved
  imagePullPolicy: IfNotPresent
  useImageVolumes: false
  preflightImage: busybox:1.36
  preflightTimeout: 5m
  preflightResources:
    requests: {cpu: 10m, memory: 16Mi}
    limits: {cpu: 100m, memory: 64Mi}
  sidecarImageMappings:
    docker.io/warpdotdev/warp-agent: registry.internal/warp-agent
  setupCommand: /opt/oz/setup.sh
  teardownCommand: /opt/oz/teardown.sh
  extraLabels: {team: platform}
  extraAnnotations: {owner: platform}
  activeDeadlineSeconds: 28800
  ttlSecondsAfterFinished: 86400
  taskVolume:
    baseSize: 32Gi
    sizePerComputeUnit: 8Gi
    storageClass: standard-rwo
    paths: ["/workspace", "/home/agent", "/tmp"]
  unschedulableTimeout: 10m
  podTemplate:
    serviceAccountName: agent-task
    imagePullSecrets: [{name: registry-credentials}]
    containers:
      - name: task
        resources:
          requests: {cpu: "2", memory: 4Gi}
metrics:
  enabled: true
  exporter: prometheus
  port: 9464
  service:
    create: true
    type: ClusterIP
    annotations:
      prometheus.io/scrape: "true"
      prometheus.io/port: "9464"
      prometheus.io/path: /metrics
  podMonitor:
    create: false
    interval: 30s
    scrapeTimeout: 10s
    additionalLabels: {team: platform}
```

```bash
helm upgrade --install oz-agent-worker ./charts/oz-agent-worker \
  --namespace agents --create-namespace --values worker-values.yaml
```

Security contexts and affinity accept standard Kubernetes objects; start from
the non-root defaults in `values.yaml` rather than relaxing them. For separate
task-pod placement, set `kubernetesBackend.podTemplate.nodeSelector`,
`tolerations`, or `affinity` instead of the worker fields.

## Worker and task lifecycle

The chart always deploys a single replica for a given `worker.workerId`. If you want multiple workers, deploy multiple releases with distinct worker IDs rather than scaling one release horizontally.

The chart defaults the long-lived worker `Deployment` to a non-root security context and conservative starting resource requests of `100m` CPU and `128Mi` memory. Tune `worker.resources` for your workload and cluster policy.

The Deployment includes a default `exec` liveness probe that checks the worker process is still running (`kill -0 1`). Kubernetes restarts the container after three consecutive probe failures; this process-existence check does not detect a hung process. Override `worker.livenessProbe` in your values to use a custom probe (e.g. `httpGet` if you add a health endpoint), or set it to `null` to disable.

When the long-lived worker pod is terminated by normal Kubernetes disruption
(for example Karpenter node consolidation), the Kubernetes backend preserves
active task Jobs instead of deleting them during worker shutdown. This protects
running Warp sessions from worker pod rotation as long as the task Job and task Pod
remain healthy. The default `worker.terminationGracePeriodSeconds` only needs to
cover WebSocket close and metrics flush.

Task Pods are protected from cluster autoscaler scale-down
[by default](backends/kubernetes.md#protecting-tasks-from-node-scale-down), but
this does not make them disruption-proof. If Karpenter or another cluster
operation evicts the node that is actually running the task Pod, the live Warp
session can still be interrupted because the process and any pod-local workspace
state are on that task Pod. For stronger protection, schedule worker pods and
task pods independently (for example with separate node pools, selectors,
tolerations, or disruption budgets) so worker rotation does not imply task pod
eviction.

`cleanup` controls retention of **finished** task resources:
- `true`: delete successful Jobs immediately; retain failed Jobs until their
  configured TTL expires (`kubernetesBackend.ttlSecondsAfterFinished`, default 24h).
  The TTL also removes Jobs that finish after worker disruption.
- `false`: retain finished Jobs and Pods indefinitely, with no TTL.

On task failure, the worker retains stopped executions for debugging. If execution
is still possible or unknown, it expires the Job instead of deleting it.
Kubernetes stops active Pods and marks the Job failed; the Job keeps its existing
TTL policy. Expiration can delete active Pods, so available diagnostics are
captured first. Unsuccessful expiration is reported and may require intervention.
Explicit cancellation still deletes Jobs; worker shutdown preserves active Jobs.

Transient Kubernetes API observation errors are retried with bounded backoff.


Recommended namespace-scoped permissions for the worker are:

- create, get, list, watch, patch, delete `jobs`
- get, list, watch `pods`
- get `pods/log`
- list `events`

When upgrading an existing installation, update its Role to grant `patch` on Jobs
before deploying the worker; this permission is required to expire abandoned Jobs.

The worker Deployment's `ServiceAccount` is separate from the task Job `serviceAccountName` you may set inside `backend.kubernetes.pod_template` / `kubernetesBackend.podTemplate`. The worker `Deployment` defaults to non-root. The chart leaves `kubernetesBackend.useImageVolumes` unset so the worker automatically enables image volumes when its real startup Job succeeds and otherwise falls back to root init containers, including when the probe is inconclusive. Set the value to `true` to require image-volume support or `false` to always use the legacy copy path. When image volumes are enabled, read-only sidecars use image volumes and read-write sidecars still use root init containers, including in forced-on mode. Kubernetes `1.35+` is the recommended and tested target, while Kubernetes `1.33`-`1.34` may work if `ImageVolume` is enabled and the container runtime supports image volumes. If your cluster restricts image sources for admission or policy reasons, set `kubernetesBackend.preflightImage` in the chart to an allowlisted image for the startup preflight Job, and configure task `imagePullSecrets` inside `podTemplate` when needed.
