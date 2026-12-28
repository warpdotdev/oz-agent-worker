# Command backend

See [service configuration](../configuration.md) for authentication and precedence.
The [complete Command example](../examples/command.yaml) uses the
[HTTP reference scripts](../../examples/command-backend/README.md).

The command backend hands task execution to an operator-owned runtime over **any transport**. Instead of running the agent itself, the worker invokes an operator-configured `dispatch_command` and lets that command dispatch the task however it likes (HTTP, gRPC, a cloud SDK, a message queue, SSH, etc.).

Example config:

```yaml
worker_id: "my-worker"
backend:
  command:
    dispatch_command: "/opt/oz/dispatch.sh"
    cancel_command: "/opt/oz/cancel.sh"
    dispatch_timeout: "60s"
    environment:
      - name: MY_RUNTIME_TOKEN
```

Config keys:

- `dispatch_command` (required): shell command invoked once per task to dispatch it.
- `cancel_command` (optional): shell command invoked best-effort when a dispatched task is cancelled. If unset, the worker relies on agent-side cancellation.
- `dispatch_timeout` (optional): how long the dispatch command may run before it is considered failed (Go duration, e.g. `60s` or `2m`). Unset or non-positive values use `60s`.
- `environment`: extra environment variables exposed to the dispatch/cancel commands (same `name`/`value` semantics as the other backends; omit `value` to inherit from the host).

Both commands run via `/bin/sh -c` on Unix and `cmd /C` on Windows (using
`%ComSpec%`, falling back to `cmd.exe`). They inherit the full worker environment,
overlaid with the configured `environment` and worker-owned variables.

The dispatch contract:

- The dispatch command receives the task payload as JSON on **stdin**. This is the only place task environment variables and secrets appear — they are deliberately kept out of the subprocess environment and argv.
- The following variables are also set in the command's environment for convenience: `OZ_RUN_ID`, `OZ_EXECUTION_ID`, `OZ_WORKER_BACKEND=command`, `OZ_SERVER_ROOT_URL`, `OZ_DOCKER_IMAGE`. Each is also set under a `WARP_`-prefixed alias carrying the identical value (`WARP_RUN_ID`, `WARP_EXECUTION_ID`, `WARP_WORKER_BACKEND`, `WARP_SERVER_ROOT_URL`, `WARP_DOCKER_IMAGE`); read whichever name you prefer. One exception to "just an alias": `WARP_SERVER_ROOT_URL` is also the Warp CLI's own server-root-URL override, so inside the dispatch and cancel subprocesses it points any `oz`/`warp` invocation at that server. The value is the same one the worker already uses, so this changes nothing in practice — but do not treat that one name as inert.
- The JSON payload looks like:

  ```json
  {
    "version": 1,
    "run_id": "...",
    "execution_id": "...",
    "server_root_url": "https://app.warp.dev",
    "worker_id": "my-worker",
    "docker_image": "ubuntu:22.04",
    "base_args": ["agent", "run", "--task-id", "...", "--server-root-url", "..."],
    "env": { "GITHUB_ACCESS_TOKEN": "...", "...": "..." },
    "sidecars": [ { "image": "...", "mount_path": "/agent", "read_write": false } ],
    "task": { "id": "...", "title": "...", "task_definition": { "prompt": "..." } }
  }
  ```

  `base_args` is the `oz agent run …` argument vector your runtime should launch the agent with, inside an environment built from `docker_image` and `sidecars`.
- Exit code `0` means the task was dispatched successfully; the worker will not finalize it (the remote agent reports terminal state to Warp itself). A non-zero exit or a dispatch that exceeds `dispatch_timeout` marks the task failed.
- The cancel command (when configured) receives `OZ_RUN_ID`, `OZ_EXECUTION_ID`, and `OZ_WORKER_BACKEND=command` in its environment, each with its `WARP_`-prefixed alias.

Because dispatched tasks run independently of the worker process, the command backend does not consume a local concurrency slot for the lifetime of the remote task, and worker shutdown does not cancel already-dispatched tasks.
The runtime *must* report completion by executing `oz harness-support report-shutdown` using the provided run ID.

## Self-hosted credential proxy

Set top-level `credential_proxy_url` (or `OZ_CREDENTIAL_PROXY_URL` /
`--credential-proxy-url`) to an address reachable from your remote runtime. When
a task has `credential_proxy_required`, the worker verifies the proxy CA and
includes `HTTP_PROXY`, `HTTPS_PROXY`, `http_proxy`, `https_proxy`, `NO_PROXY`,
`no_proxy`, `SSL_CERT_FILE`, `CURL_CA_BUNDLE`, `REQUESTS_CA_BUNDLE`,
`GIT_SSL_CAINFO`, `AWS_CA_BUNDLE`, `NODE_EXTRA_CA_CERTS`, and
`WARP_CREDENTIAL_PROXY_CA_CERT` in the dispatch payload's `env` map (never in the
dispatch subprocess environment).

Before starting `oz`, the remote runtime must write two files readable by the
user running `oz`:

1. Write the PEM value of `WARP_CREDENTIAL_PROXY_CA_CERT` to the path in
   `NODE_EXTRA_CA_CERTS` (`/tmp/warp-credential-proxy/proxy-ca.pem`).
2. Build the combined CA bundle (the runtime's system CA bundle followed by a
   newline and `WARP_CREDENTIAL_PROXY_CA_CERT`) at the path in `SSL_CERT_FILE`
   (`/tmp/warp-credential-proxy/combined-ca.pem`).
