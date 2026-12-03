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

Sandbox IDs must be DNS-1123 labels of at most 50 characters: lowercase letters, digits, and internal hyphens. The worker validates IDs before reporting creation. The reported instance reference is the logical `warp-prewarm-<sandbox-id>` identity; Direct workspaces use separate, randomly suffixed directories.

Standbys connect to warp-server directly. Sandbox egress must allow `app.warp.dev` and the control host `platform.warp.dev`.

With the Direct backend, the setup and teardown hooks run with `WARP_PREWARMED_SANDBOX_ID` set to the sandbox ID. This variable has no `OZ_` name. The hooks do not get any run ID variables.

On shutdown, the worker stops standbys unless the backend preserves them. The Kubernetes backend preserves standby Jobs.

Docker standby containers carry `warp.prewarmed-sandbox.id` and `warp.worker-id` labels to identify them for manual cleanup. The worker removes its current containers during normal completion and cancellation unless cleanup is disabled. It does not discover or clean up containers left by a previous worker process. After a worker crash or failed cleanup, inspect and remove leftover Docker standby containers manually.
