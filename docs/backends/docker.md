# Docker backend

See [service configuration](../configuration.md) for authentication and precedence.
Save the [complete Docker example](../examples/docker.yaml), then run:

```bash
oz-agent-worker --config-file docs/examples/docker.yaml
```

All options below are under `backend.docker`:

| Key | Default | Example / purpose |
| --- | --- | --- |
| `volumes` | `[]` | `["/srv/oz/cache:/cache:ro"]`; task-container bind mounts in `HOST:CONTAINER[:MODE]` format. CLI volumes append to this list. |
| `image_pull_policy` | `Always` | `Always`, `IfNotPresent`, or `Never`; applies to task and sidecar images. |
| `sidecar_image_mappings` | `{}` | Repository-to-image map; see [mapping examples](../images.md#remapping-sidecar-images). |
| `sidecar_image` | Unset | Legacy warp-agent mapping, shown below; cannot be combined with non-empty mappings. |
| `environment` | `[]` | `[{name: BUILD_MODE, value: debug}, {name: MY_SECRET}]`; omit `value` to inherit from the worker host. |

Mounts are on the Docker daemon's host, not necessarily the worker container's
filesystem. The worker does not isolate tasks from a daemon they can access;
only run trusted workloads on infrastructure whose access you intend to grant.

The worker needs access to the Docker daemon to spawn task containers. Mount the host's Docker socket into the container:

```bash
docker run -v /var/run/docker.sock:/var/run/docker.sock \
  -e WARP_API_KEY \
  warpdotdev/oz-agent-worker:<release-tag> --worker-id "my-worker"
```

> **Note:** Mounting the Docker socket gives the container access to the host's Docker daemon. This is required for the worker to create and manage task containers.

## Docker backend configuration

`backend.docker.image_pull_policy` controls how the Docker backend gets the task image and each Warp/additional sidecar image before it starts a container. The accepted values match the Kubernetes backend's `image_pull_policy`:

- `Always` (the default for this backend when you omit the key): pull the image from the registry, then use the pulled image.
- `IfNotPresent`: use the image if it is already stored locally. Pull the image only when it is not present locally.
- `Never`: do not contact the registry. Use the image if it is already stored locally. If the image is not present locally, the task setup fails with a clear error.

```yaml
worker_id: "my-worker"
backend:
  docker:
    image_pull_policy: "IfNotPresent"
```

This setting does not control how you get the long-running `oz-agent-worker` image (see [Image releases and pinning](../images.md#image-releases-and-pinning)). It controls only the task and sidecar images the worker uses to run tasks.

`backend.docker.sidecar_image` is a legacy shorthand for mapping the official
`docker.io/warpdotdev/warp-agent` repository to a custom image. Prefer
`sidecar_image_mappings` for new configurations. Do not combine the two options.
The [remapping version rules](../images.md#remapping-sidecar-images) apply to both forms.

```yaml
worker_id: "my-worker"
backend:
  docker:
    sidecar_image: "my-registry.io/warpdotdev/warp-agent:latest"
```

## Docker connectivity

The worker creates the Docker SDK client with `client.FromEnv`. Set
`DOCKER_HOST` to select a daemon (for example `unix:///var/run/docker.sock`),
otherwise the SDK uses its platform default socket. The worker does not resolve
Docker CLI contexts or `DOCKER_CONTEXT`; for Docker Desktop or rootless Docker,
set `DOCKER_HOST` to the actual socket if it differs from the SDK default.

The daemon must report `linux/amd64` or `linux/arm64`. Registry credentials and
credential helpers are loaded separately from the Docker CLI configuration
(`DOCKER_CONFIG`, or `~/.docker/config.json` by default).

Additional supported environment variables:
- `DOCKER_API_VERSION` - Specify Docker API version
- `DOCKER_CERT_PATH` - Path to TLS certificates
- `DOCKER_TLS_VERIFY` - Enable TLS verification

### Example: Remote Docker Daemon

```bash
export DOCKER_HOST="tcp://remote-host:2376"
export DOCKER_TLS_VERIFY=1
export DOCKER_CERT_PATH="/path/to/certs"
oz-agent-worker --worker-id "my-worker"
```

## Self-hosted credential proxy

Set top-level `credential_proxy_url` (or `OZ_CREDENTIAL_PROXY_URL` /
`--credential-proxy-url`) to an address reachable from task containers. Loopback
URLs (`localhost`, `127.0.0.0/8`, `::1`) are rejected at startup. For proxied
tasks, the worker passes the verified CA PEM in `WARP_CREDENTIAL_PROXY_CA_CERT`
and wraps container startup with a `/bin/sh` snippet that writes
`/tmp/warp-credential-proxy/proxy-ca.pem` and
`/tmp/warp-credential-proxy/combined-ca.pem` (using the image's system CA bundle,
or `/agent/etc/ssl/certs/ca-certificates.crt` if the image has none) before
`exec`'ing `/agent/entrypoint.sh`. Operator `environment` entries must not
override the proxy or CA variables on a proxied task.
