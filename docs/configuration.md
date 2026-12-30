# Service configuration

## Load a config file

Set `WARP_API_KEY` in the worker environment to a team-scoped service-account API
key. Keep credentials out of committed YAML and command history. Authentication
is configured with `WARP_API_KEY` or `--api-key`, not a YAML key.

```bash
oz-agent-worker --config-file docs/examples/docker.yaml
```

There is no automatic config-file discovery: pass `--config-file` explicitly.
Unknown YAML keys are rejected, except inside the raw Kubernetes
`pod_template` and `preflight_resources` structures.

Configure at most one of `backend.docker`, `backend.direct`,
`backend.kubernetes`, or `backend.command`. The worker selects that backend
unless `--backend` is supplied. With neither, it uses Docker. A CLI backend
override does not translate another backend's YAML into the chosen backend.

## Top-level YAML options

| Key | Default | Meaning / example |
| --- | --- | --- |
| `worker_id` | Required in YAML or CLI | Worker identity, e.g. `my-worker`; IDs beginning with `warp` are reserved. |
| `cleanup` | `true` | Backend cleanup policy; `false` retains resources for debugging. See each backend's lifecycle notes. |
| `max_concurrent_tasks` | `0` | Concurrent task limit; `0` is unlimited. Example: `4`. |
| `max_prewarmed_sandboxes` | `0` | Non-negative standby limit; `0` shares the task limit. See [standbys](standby-sandboxes.md). |
| `one_shot` | `false` | Direct only: accept one task, force concurrency to `1`, then exit. |
| `collect_task_logs` | `true` | Collect task logs when requested by the server; [limitations and redaction](monitoring.md#per-task-logs). |
| `idle_on_complete` | Unset (CLI default `45m`) | Legacy agent follow-up idle duration, e.g. `10m` or `0s`; task-level idle configuration may supersede it. |
| `credential_proxy_url` | Unset | Base URL of a self-hosted `warp-credential-proxy` (e.g. `http://proxy.internal:3128`). Supported on all backends; loopback hosts are rejected on Docker and Kubernetes. |
| `capacity_limits` | Unset | File-only advertised capacity, e.g. `{cpu: "8", memory: "24Gi"}`; both positive whole vCPU and whole GiB values are required when present. Omit the key to disable advertising; null and empty blocks are rejected. |
| `backend` | Docker | One backend configuration object; follow the [backend guides](README.md#choose-a-backend). |

For example, add these shared keys above any single backend block:

```yaml
worker_id: my-worker
cleanup: true
max_concurrent_tasks: 4
max_prewarmed_sandboxes: 2
one_shot: false
collect_task_logs: true
idle_on_complete: 10m
credential_proxy_url: http://proxy.internal:3128
backend:
  docker: {}
```

## CLI flags and precedence

Use `oz-agent-worker --help` for public flags. CLI values generally override
YAML, then backend defaults apply. There are important exceptions:

- `--max-concurrent-tasks`, `--max-prewarmed-sandboxes`, `--kubernetes-qps`, and
  `--kubernetes-burst` override YAML only when nonzero. To replace a configured
  limit with `0`, edit the YAML.
- `--one-shot` enables one-shot mode; omitting it does not override YAML `true`.
- `--no-cleanup` disables cleanup; omitting it does not override YAML `false`.
- `--collect-task-logs` overrides `OZ_COLLECT_TASK_LOGS`, which overrides YAML.
- `--credential-proxy-url` overrides `OZ_CREDENTIAL_PROXY_URL`, which overrides YAML `credential_proxy_url`.
- Docker volumes from YAML and `--volumes` are concatenated.
- `--env` entries override same-name backend environment entries.

Examples of every public flag, grouped by purpose:

```bash
oz-agent-worker --config-file worker.yaml --worker-id my-worker --backend docker \
  --log-level debug --max-concurrent-tasks 4 --max-prewarmed-sandboxes 2 \
  --collect-task-logs=false --idle-on-complete 10m \
  --credential-proxy-url http://proxy.internal:3128

oz-agent-worker --backend docker --worker-id my-worker --no-cleanup \
  --volumes /srv/oz/cache:/cache:ro --env BUILD_MODE=debug

oz-agent-worker --backend direct --worker-id my-worker \
  --target-dir /srv/oz/project --one-shot

oz-agent-worker --config-file docs/examples/kubernetes.yaml \
  --kubernetes-qps 10 --kubernetes-burst 20
```

`--api-key` is the flag equivalent of `WARP_API_KEY`; prefer the environment
variable to avoid exposing a key in process arguments. `--log-level` accepts
`debug`, `info` (default), `warn`, or `error`; it has no YAML equivalent.
`-v` and `-e` are short forms of `--volumes` and `--env`.

For local development, hidden endpoint flags are also available:
`--web-socket-url` (default
`wss://oz.warp.dev/api/v1/selfhosted/worker/ws`), `--server-root-url` (default
`https://app.warp.dev`), and `--session-sharing-server-url` (unset by default).
These are CLI-only and do not have automatic environment-variable bindings:

```bash
oz-agent-worker --backend direct --worker-id local-worker \
  --web-socket-url ws://127.0.0.1:8080/api/v1/selfhosted/worker/ws \
  --server-root-url http://127.0.0.1:8080 \
  --session-sharing-server-url ws://127.0.0.1:8081
```

## Task environment variables

Use `-e` / `--env` to pass environment variables into tasks. Keep secret values
in the worker environment rather than in command arguments:

```bash
# Explicit key=value
oz-agent-worker --worker-id "my-worker" -e BUILD_MODE=debug

# Pass through from host environment
# Set MY_SECRET securely in the worker environment first.
oz-agent-worker --worker-id "my-worker" -e MY_SECRET

# Multiple variables
oz-agent-worker --worker-id "my-worker" -e FOO=bar -e BAZ=qux
```

When using Docker to run the worker, note that `-e` flags for the worker itself (task containers) are passed as arguments, while `-e` flags for the worker container use Docker's syntax:

```bash
docker run -v /var/run/docker.sock:/var/run/docker.sock \
  -e WARP_API_KEY -e MY_SECRET \
  warpdotdev/oz-agent-worker:<release-tag> --worker-id "my-worker" -e MY_SECRET
```

When configuring the Kubernetes backend via YAML or Helm, declarative task-container env belongs in `backend.kubernetes.pod_template` / `kubernetesBackend.podTemplate` rather than a separate top-level Kubernetes env list. The `-e` / `--env` flags remain available as backend-agnostic runtime overrides.

## Self-hosted credential proxy

Set `credential_proxy_url` (or `OZ_CREDENTIAL_PROXY_URL` / `--credential-proxy-url`)
to the base URL (`http://host:port` or `https://host:port`, with no userinfo, path,
query, or fragment) of your `warp-credential-proxy` instance.

When a task arrives with `credential_proxy_required`, the worker mints a
per-execution client token from Warp, downloads `<credential_proxy_url>/_internal/ca`,
verifies its SHA-256 fingerprint against the server-authorized `ca_fingerprints`,
and configures `HTTP_PROXY`, `HTTPS_PROXY`, `http_proxy`, `https_proxy`,
`NO_PROXY`, `no_proxy`, `SSL_CERT_FILE`, `CURL_CA_BUNDLE`, `REQUESTS_CA_BUNDLE`,
`GIT_SSL_CAINFO`, `AWS_CA_BUNDLE`, and `NODE_EXTRA_CA_CERTS` for the task.

- **Direct**: loopback URLs are allowed; the worker writes temporary CA files on
  the host and removes them when the task exits.
- **Docker and Kubernetes**: loopback URLs are rejected at startup because task
  containers cannot reach the worker's loopback interface. The worker passes the
  verified CA PEM in `WARP_CREDENTIAL_PROXY_CA_CERT` and builds the CA files inside
  the container before starting `/agent/entrypoint.sh`.
- **Command**: the proxy variables and `WARP_CREDENTIAL_PROXY_CA_CERT` are included
  in the dispatch payload's `env` map; see [Command backend](backends/command.md#self-hosted-credential-proxy).

Operator-configured task environment variables must not override any of these
proxy or CA variables on a proxied task; the worker fails the task if a conflict
is detected. Tasks without `credential_proxy_required` are unaffected.
