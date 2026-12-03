# Monitoring

## Per-task logs

When a task assignment enables `telemetry_collection.logging_enabled`, the worker
sends task-scoped worker logs, setup phase events, and task stdout/stderr to the
assigned OTLP/HTTP collector. This includes Docker task output, Kubernetes
task-pod output (including init containers), and Direct agent and hook output.
The Command backend collects dispatch-command output, not remote-runtime output.

Collection is enabled by default when requested by the server. To opt out, use
one of these installation settings:
- YAML: top-level `collect_task_logs: false`
- CLI: `--collect-task-logs=false`
- Environment: `OZ_COLLECT_TASK_LOGS=false`
- Helm: `--set worker.collectTaskLogs=false`

CLI overrides environment, which overrides YAML. Disabling task logs does not
disable metrics, tracing, or setup client-events reporting. Task logging works
independently of tracing.

Delivery is best-effort: overload, oversized output, or collector failures can
drop logs without failing or blocking tasks. Interrupted Kubernetes log streams
are not reconnected. Collection does not resume for preserved tasks after a
worker restart.

Docker output records carry `container.name` (the Docker name without its leading
slash) and `log.iostream` (`stdout` or `stderr`). Kubernetes records carry
`k8s.container.name` and `k8s.pod.name`, including init containers. Direct, command,
hook, and worker logs do not carry container attributes.

Before export, the worker redacts known secret environment values supplied to the task
or its hooks. Local stdout/stderr is not scrubbed. Secrets created inside tasks
or resolved through Kubernetes `valueFrom`/`envFrom` are not known to the worker
and cannot be redacted. Setup hooks must write generated credentials to the
environment file, not stdout/stderr; those values are only protected in output
collected after the file is parsed.

## Worker metrics and tracing

The worker can export metrics over OpenTelemetry. Exporter selection is
driven by the standard
[OpenTelemetry environment variables](https://opentelemetry.io/docs/specs/otel/configuration/sdk-environment-variables/),
implemented via
[`go.opentelemetry.io/contrib/exporters/autoexport`](https://github.com/open-telemetry/opentelemetry-go-contrib/tree/main/exporters/autoexport).
When `OTEL_METRICS_EXPORTER` is unset, the worker delegates to autoexport's
default, which is OTLP push to `OTEL_EXPORTER_OTLP_ENDPOINT` (defaulting to
`http://localhost:4318` for `http/protobuf` or `http://localhost:4317` for
`grpc`). To fully disable metrics export, set `OTEL_METRICS_EXPORTER=none`.

## Quick start with Prometheus

```bash
export OTEL_METRICS_EXPORTER=prometheus
export OTEL_EXPORTER_PROMETHEUS_HOST=0.0.0.0
export OTEL_EXPORTER_PROMETHEUS_PORT=9464
oz-agent-worker --worker-id "my-worker"

# In another shell:
curl -s localhost:9464/metrics | grep oz_worker_
```

## Quick start with OTLP

```bash
export OTEL_METRICS_EXPORTER=otlp
export OTEL_TRACES_EXPORTER=otlp
export OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
export OTEL_EXPORTER_OTLP_ENDPOINT=http://otel-collector.observability.svc:4318
oz-agent-worker --worker-id "my-worker"
```

Tracing is opt-in. Set `OTEL_TRACES_EXPORTER` to a non-`none` exporter such as
`otlp` to emit per-task spans and lifecycle events; leave it unset to export
metrics only.

## Helm

```bash
helm install oz-agent-worker ./charts/oz-agent-worker \
  --namespace agents --create-namespace \
  --set worker.workerId=my-worker \
  --set image.tag=v2026-06-01-10-09-37 \
  --set metrics.enabled=true
```

With `metrics.enabled=true` and the default `metrics.exporter=prometheus`, the
chart adds:

- a `containerPort: metrics` (default 9464) on the worker Deployment
- the `OTEL_METRICS_EXPORTER`, `OTEL_EXPORTER_PROMETHEUS_HOST`, and
  `OTEL_EXPORTER_PROMETHEUS_PORT` environment variables
- a namespace-scoped `Service` named `<release>-oz-agent-worker-metrics` with
  `prometheus.io/scrape` annotations
- optionally a `PodMonitor` (`metrics.podMonitor.create=true`) for clusters
  using the Prometheus Operator

For OTLP push instead, set `metrics.exporter=otlp` and forward the relevant
endpoint variables via `metrics.extraEnv`:

```yaml
metrics:
  enabled: true
  exporter: otlp
  extraEnv:
    - name: OTEL_TRACES_EXPORTER
      value: otlp
    - name: OTEL_EXPORTER_OTLP_ENDPOINT
      value: http://otel-collector.observability.svc:4318
```

## Metric catalog

All metrics carry the resource attributes `service.name=oz-agent-worker`,
`service.version`, `worker.id`, and `worker.backend`, so each worker process
shows up as a distinct series.

- `oz_worker_connected` (gauge): `1` while the worker has an active WebSocket
  connection to warp-server, `0` otherwise. Aggregate to count connected
  workers: `sum(oz_worker_connected)`.
- `oz_worker_tasks_active` (gauge / UpDownCounter): tasks currently executing
  on this worker. To count workers running ≥1 task:
  `count(oz_worker_tasks_active > 0)`.
- `oz_worker_tasks_max_concurrent` (gauge): configured concurrency limit
  (`0` means unlimited).
- `oz_worker_tasks_rejected_total{reason}` (counter): tasks the worker
  declined, e.g. `reason="at_capacity"`.
- `oz_worker_tasks_completed_total{result}` (counter): completed tasks
  labeled `result="succeeded"`, `result="failed"`, or `result="cancelled"`.
  Success rate over 5m:
  `sum(rate(oz_worker_tasks_completed_total{result="succeeded"}[5m])) /
   sum(rate(oz_worker_tasks_completed_total[5m]))`.
- `oz_worker_task_duration_seconds{result}` (histogram): wall-clock task
  duration on the worker. p95: `histogram_quantile(0.95,
   sum by (le) (rate(oz_worker_task_duration_seconds_bucket[5m])))`.
- `oz_worker_task_failures_total{phase,reason}` (counter): bounded failure
  classification for task failures, such as `phase="backend"` with
  `reason="image_pull"`, `reason="unschedulable"`, or
  `reason="container_oom"`.
- `oz_worker_websocket_reconnects_total{reason}` (counter): reconnect
  attempts; spikes indicate flapping workers.
- `oz_worker_info{version,backend,worker_id}` (gauge, value `1`): build and
  runtime metadata, useful for joining other series by labels.

## Sample dashboards / alerts

Direct mappings for the questions enterprise operators most commonly ask:

- **Workers available:** `sum(oz_worker_connected)`
- **Workers active (running ≥1 task):**
  `count(oz_worker_tasks_active > 0)`
- **Saturation:**
  `sum(oz_worker_tasks_active) /
   sum(oz_worker_tasks_max_concurrent > 0)`
- **Failure rate:**
  `sum(rate(oz_worker_tasks_completed_total{result="failed"}[5m]))`
- **Failure modes:**
  `sum by (phase, reason) (rate(oz_worker_task_failures_total[5m]))`
- **Reconnect storms:**
  `sum(rate(oz_worker_websocket_reconnects_total[5m])) > 0.1`
