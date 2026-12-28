# Diagnose self-hosted Kubernetes exit 143 (REMOTE-3998)

## Summary

Exit 143 is consistent with SIGTERM but does not identify its cause. When the Kubernetes worker has matching Pod or Job evidence, show the verified reason instead of the generic signal message. The reported incidents in [REMOTE-3998](https://linear.app/warpdotdev/issue/REMOTE-3998/correlate-self-hosted-exit-143-sigterm-terminations-with-workerpod) remain unattributed.

## Behavior

1. For a self-hosted Kubernetes task with a `task` container exit that normalizes to 143, prefer a verified cause for that execution: Pod eviction or Job active deadline. Keep existing OOM reporting. Show the same specific message when the worker report arrives first or after the generic shutdown report.
2. If the worker cannot verify a cause, preserve existing generic handling. Exit 143, container reason `Error`, a deletion timestamp, `BackoffLimitExceeded`, and missing objects are not proof of a specific cause. Do not attribute a cause to ordinary native-sidecar shutdown.
3. Do not change retries, cancellation, or the final state. A late report may replace only the generic signal error for the same latest execution. It must not change a different attempt or an unrelated terminal outcome.

## Technical design

- Extend the common failure selection in [`internal/worker/kubernetes.go`](https://github.com/warpdotdev/oz-agent-worker/blob/5af9c9cc3bf43bf2e6c38ea603e3ce0f1dc6a767/internal/worker/kubernetes.go#L614-L645). Cover Pod-watch, Job-terminal, and safety-tick observations. Apply the refinement before returning a generic `container_exit` from `inspectPodFailureAt` or choosing a Job fallback in `handleJobStateAt`. Preserve existing behavior for outcomes other than the task's 143.
- Use the namespace, original Job UID, exactly one matching Job-owned Pod, and the `task` container. Use the existing exit-code normalization. Keep `container_oom` when Kubernetes reports `OOMKilled` for that container. Use `evicted` for exact Pod status reason `Evicted`; use `active_deadline` for this Job's true `Failed` condition with reason `DeadlineExceeded`. Preserve the 143 exit code for the refined failure and include the evidence in existing bounded `failure_details`. If eviction and deadline evidence conflict, do not add a diagnosis to an otherwise generic 143. Do not infer a cause from free-form Kubernetes text or borrow evidence from another Pod or Job.
- Prefer existing watch snapshots. Only when an otherwise generic task exit 143 has a verified Pod but the cache lacks a terminal Job, allow one exact-name Job GET in the same namespace before cleanup. Limit it to two seconds and do not retry. Accept it only if the UID still matches. On a lookup error, timeout, or UID mismatch, keep the generic result. Do not add periodic API reads, new permissions, or a wait for an unavailable report.
- Send the existing `task_failed` payload with the execution ID, exit code, and allowlisted `failure_reason`. Do not add raw event or Pod text to the user message or expand the [existing failure-detail contract](../k8s-failure-details/TECH.md). The server already has the curated reasons and [the same-execution late update](https://github.com/warpdotdev/warp-server/pull/22218); use that path without weakening its checks. If validation proves that an existing reason cannot be displayed in either report order, keep that compatibility change in a separate server PR linked to the worker PR, and roll out the server first.

## Decisions and non-goals

- Use the worker because it already observes the customer's exact Job and Pod. Do not grant Warp's server Kubernetes access or add a new wire schema to report reasons it already understands.
- The two-second read limit is a design budget, not a guarantee of diagnosis. Missing Kubernetes updates or loss of the worker itself can still leave the cause unknown. Worker restart reconciliation, stop-request provenance, and historical incident attribution are out of scope.
- Keep [oz-agent-worker #202](https://github.com/warpdotdev/oz-agent-worker/pull/202) separate. It owns scheduler preemption, including the pre-start retry proof. This work does not copy that classifier or add a retryable reason.

## Validation

- Add `TestKubernetesExit143Diagnosis` in `internal/worker` and run `go test ./internal/worker -run 'Test(KubernetesExit143Diagnosis|InspectPodFailure)'`. Require a regression case to fail on the base: the exact Job reports `DeadlineExceeded` but the worker emits `container_exit`. Cover Job-first and Pod-first observation, eviction, unchanged OOM and native-sidecar handling, generic fallback on missing or conflicting evidence, Job UID mismatch, and the one-read budget.
- Exercise the existing worker WebSocket and server finalization path with a 143 failure scoped to its execution. Verify curated copy in both orders (`task_failed` first and shutdown first); a stale report, an existing non-generic outcome, or a cancellation must not be overwritten or retried. Use the `warp-server` `test/integration/ambient_agents` fixtures (`go test ./test/integration/ambient_agents -run 'TestSelfHosted(Finalization|Kubernetes)'`); extend or supplement the fixture if current coverage does not send the relevant reason in both orders.
