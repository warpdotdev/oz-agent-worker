# Worker documentation

Start with the [project README](../README.md) to install the worker and learn how
to contribute. These guides cover operating and configuring it.

## Choose a backend

| Backend | Runs tasks in | Requirements | Configuration example |
| --- | --- | --- | --- |
| [Docker](backends/docker.md) (default) | Containers on a Docker daemon | Docker daemon access | [docker.yaml](examples/docker.yaml) |
| [Direct](backends/direct.md) | Processes on the worker host | `oz` CLI and a writable workspace root | [direct.yaml](examples/direct.yaml) |
| [Kubernetes](backends/kubernetes.md) | One Kubernetes Job per task | Kubernetes API access and cluster credentials | [kubernetes.yaml](examples/kubernetes.yaml) |
| [Command](backends/command.md) | An operator-owned runtime | A dispatch command and runtime completion reporting | [command.yaml](examples/command.yaml) |

Each guide lists all of its YAML options, including compatibility aliases.
Examples illustrate supported settings, not production-ready infrastructure:
replace paths, images, secret names, and commands with your own.
Run example commands from the repository root unless a guide says otherwise.
Set `WARP_API_KEY` securely in the worker environment before starting the service.

## Configure and operate

- [Service configuration](configuration.md): config loading, precedence, all
  top-level YAML options, CLI flags, and task environment variables.
- [Helm deployment](helm.md): installation, values, permissions, and lifecycle.
- [Images](images.md): immutable worker releases and sidecar remapping.
- [Standby sandboxes](standby-sandboxes.md): capability support, limits, and cleanup.
- [Monitoring](monitoring.md): task logs, metrics, tracing, and example queries.

The schema lives in [`internal/config/config.go`](../internal/config/config.go).
CLI merging is in [`main.go`](../main.go); backend defaults are in
[`internal/worker/`](../internal/worker). The guides document the current source,
so use documentation from your release tag when running an older worker.
