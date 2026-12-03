# oz-agent-worker

Run Warp cloud agent tasks on your own infrastructure. The worker is a daemon that
connects to Warp over WebSocket and executes assigned tasks using Docker, Direct
(host processes), Kubernetes, or an operator-provided Command backend.

## Set up

You need a team-scoped service-account API key, network egress to Warp, and
access to one of the supported execution backends. Docker is the default.

Install the worker with the Go version specified in [`go.mod`](go.mod):

```bash
go install github.com/warpdotdev/oz-agent-worker@latest
```

Set `WARP_API_KEY` in your environment using your secret manager, then start the
worker with a unique worker ID and access to a running Docker daemon:

```bash
oz-agent-worker --worker-id my-worker
```

You can also run the [published Docker image](docs/backends/docker.md) or
[install with Helm](docs/helm.md). Pin an [immutable release](docs/images.md#image-releases-and-pinning)
for production deployments.

See the [documentation index](docs/README.md) for backend requirements, complete
configuration references, and examples:

- [Docker](docs/backends/docker.md)
- [Direct](docs/backends/direct.md)
- [Kubernetes](docs/backends/kubernetes.md)
- [Command](docs/backends/command.md)
- [Shared service configuration](docs/configuration.md) and [monitoring](docs/monitoring.md)

For platform-level setup, see the [self-hosting documentation](https://docs.warp.dev/agent-platform/cloud-agents/self-hosting).

## Contribute

Clone the repository and build with the Go version in `go.mod`:

```bash
git clone https://github.com/warpdotdev/oz-agent-worker.git
cd oz-agent-worker
go build -o oz-agent-worker .
```

Keep changes focused, add tests for behavior changes, and update the relevant
[docs](docs/README.md) when changing configuration or backend behavior. Before
opening a pull request, run the checks used by [CI](.github/workflows/ci.yml):

```bash
go test ./...
go vet ./...
golangci-lint run
go build ./...
gofmt -w .
```

Use the `golangci-lint` version pinned in CI. For chart changes, also run:

```bash
helm lint ./charts/oz-agent-worker --set worker.workerId=ci-worker --set image.tag=ci
helm template oz-agent-worker ./charts/oz-agent-worker --namespace agents \
  --set worker.workerId=ci-worker --set image.tag=ci >/tmp/oz-agent-worker-chart.yaml
```

## License

Copyright © 2026 Warp. See [LICENSE](LICENSE).
