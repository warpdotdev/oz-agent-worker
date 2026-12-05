# Standby sandboxes

warp-server can ask a worker to start standby sandboxes. A standby is a sandbox that waits until warp-server assigns a run to it. The worker advertises the `prewarmed-sandboxes-v1` capability when its backend supports standbys. The Docker and Kubernetes backends support standbys, and so does the Direct backend unless `target_dir` is set. The Command backend, one-shot mode, and the Direct backend in `target_dir` mode do not support standbys.

Limit the number of standbys that run at once with `max_prewarmed_sandboxes` (or `--max-prewarmed-sandboxes`):

```yaml
worker_id: "my-worker"
max_prewarmed_sandboxes: 4
```

- `0` (the default): standbys share the `max_concurrent_tasks` limit. When both limits are `0`, standbys are unlimited. With a finite shared limit, standbys hold slots for their entire lifetime and can cause cold task assignments to be rejected at capacity.
- A value above `0`: standbys use their own limit, separate from `max_concurrent_tasks`.

The worker rejects a standby request when it is at its limit or when it is shutting down.

## Pool maximum age

`prewarmedPool.maxAge` controls the maximum age of an individual sandbox, not worker capacity. It uses the same syntax and bounds for Warp-hosted pools and connected self-hosted pools. It requires a server and sandbox runtime that support standby credential renewal contract version 1, and server-side enablement of `prewarmed_sandbox_configurable_max_age`. Updating only the worker does not provide renewal support.

For example, `runners/imc-linux.yaml` can contain:

```yaml
workerHost: imc-kubernetes
platform:
  os: linux
  linux:
    dockerImage: ubuntu:22.04
prewarmedPool:
  strategy: fixed
  max: 1
  maxAge: "2h"
```

An agent can override its pool in its agent file:

```yaml
prewarmedPool:
  strategy: fixed
  max: 2
  maxAge: "90m"
```

To provide a Factory default, use `factory.yaml`:

```yaml
agentDefaults:
  prewarmedPool:
    strategy: fixed
    max: 1
    maxAge: "1h30m"
```

These are pool excerpts; retain the other required fields in the agent or Factory file. An explicit runner or agent pool replaces the whole inherited pool policy, rather than merging individual fields.

- Use Go duration syntax with whole-second precision, from `"10m"` through `"12h"` inclusive. Equivalent values such as `"600s"` and `"10m"` normalize to the same duration.
- Omit `maxAge` to preserve the server's configured lifetime, shipped as 30 minutes. Empty strings, numeric values, zero, negative durations, fractional seconds, and out-of-range values are invalid. `standbyTTL` and `standbyTtl` are not aliases.
- Age starts at reservation. Setup consumes the age budget; readiness and credential renewal do not restart it. A short-lived pool can expire before a slow setup finishes.
- A policy edit affects new reservations. Existing sandboxes retain their recorded deadlines.
- Assignment switches to the run's existing deadline policy. A longer standby age does not extend run duration.
- `max_prewarmed_sandboxes` remains the worker's capacity limit. Do not add a separate worker lifetime setting.

Near expiry, the server retains its assignment safety margins: two minutes for self-hosted sandboxes and five minutes for Warp-hosted sandboxes. The runtime exits 15 seconds before the standby deadline. Provider liveness grace is a separate policy, not additional usable standby time.

A singleton (`max: 1`) can have no eligible warm sandbox during the assignment margin and while its replacement starts. A longer maximum age reduces how often this happens; it does not eliminate the gap. This setting does not enable early replacement, overlapping standbys, or surge capacity.

## Credential renewal and setup state

The sandbox runtime renews Warp-managed finite Git, AWS federation, and retained managed MCP credentials while preparing and waiting. Existing GCP executable federation, workload identity, staging IAP, and telemetry renewal continue under the current sandbox identity. Renewal uses issuer-returned expiry and the existing scoped authorization; it does not extend short-lived issuer limits to 12 hours.

If a required credential cannot be renewed within its assignment safety window, or authorization is permanently rejected, the standby fails preparation or retires instead of advertising usable warm capacity. Accepted assignment cancels standby renewal before fresh run credentials are installed. Built-in and managed GitHub MCP servers remain excluded from standby startup.

Customer-created tokens from `setupCommands`, copied credentials, static secret values, and credentials privately cached by customer processes remain customer-owned. Renew them in the owning process or choose a maximum age that fits their validity. The runtime does not rerun setup, reclone repositories, or refresh arbitrary external data on a timer. Longer-lived setup state can become stale.

## Upgrade and rollback

Deploy the additive server contract first with explicit maximum-age admission disabled. Upgrade the self-hosted sandbox runtime and Warp-hosted runtime images before enabling explicit values. Validate the deployment's provider deadline acceptance and credential-renewal paths before enabling the server flag; a parsed configuration alone is not proof of provider support.

An old runtime cannot prepare an explicit-`maxAge` sandbox: configuration or readiness returns an upgrade diagnostic for the missing renewal contract. Pools without an explicit value retain compatibility. If the feature is disabled, remove the explicit field or ask the operator to enable the validated deployment; do not silently replace it with a shorter duration.

For rollback, disable new explicit-age admission and remove explicit values from affected pool definitions. Retire existing explicit-age standbys through normal cleanup before downgrading their runtime. Never downgrade renewal support inside a long-lived standby that is still running.

If allocation fails because the provider reports an earlier or missing deadline, inspect that provider's supported OS, shape, and lifetime limits. The server rejects an insufficient deadline rather than shortening the requested age. For renewal failures, inspect existing sandbox diagnostics, runtime contract support, issuer authorization, and network access; do not increase token lifetimes or log credential values.

## Worker lifecycle

Sandbox IDs must be DNS-1123 labels of at most 50 characters: lowercase letters, digits, and internal hyphens. The worker validates IDs before reporting creation. The reported instance reference is the logical `warp-prewarm-<sandbox-id>` identity; Direct workspaces use separate, randomly suffixed directories.

Standbys connect to warp-server directly. Sandbox egress must allow `app.warp.dev` and the control host `platform.warp.dev`.

With the Direct backend, the setup and teardown hooks run with `WARP_PREWARMED_SANDBOX_ID` set to the sandbox ID. This variable has no `OZ_` name. The hooks do not get any run ID variables.

On shutdown, the worker stops standbys unless the backend preserves them. The Kubernetes backend preserves standby Jobs.

Docker standby containers carry `warp.prewarmed-sandbox.id` and `warp.worker-id` labels to identify them for manual cleanup. The worker removes its current containers during normal completion and cancellation unless cleanup is disabled. It does not discover or clean up containers left by a previous worker process. After a worker crash or failed cleanup, inspect and remove leftover Docker standby containers manually.
