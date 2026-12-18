# Images

## Image releases and pinning

Production self-hosted workers should pin an immutable image version instead of relying on `latest`.

Each merge to `main` creates a GitHub release and publishes a multi-architecture Docker image with a UTC timestamp tag:

```text
warpdotdev/oz-agent-worker:vYYYY-MM-DD-HH-MM-SS
```

The GitHub release body includes both the Docker tag and digest. Use either the timestamp tag or the digest in production deployments:

```bash
docker pull warpdotdev/oz-agent-worker:v2026-06-01-10-09-37
docker pull warpdotdev/oz-agent-worker@sha256:<digest>
```

`latest` is updated to the same image when a release is published, but it is a moving tag intended for quick testing only.

## Remapping sidecar images

Docker and Kubernetes both support `sidecar_image_mappings` under their backend
configuration. Keys are source **repositories without a tag or digest**; values
are destination image references. The mapping applies to every assigned sidecar:
the main agent, coding-agent CLI/ACP images, computer use, and any other additional
sidecar. It does not remap the task's base image, Kubernetes preflight image, or
service containers configured in `pod_template`.

```yaml
worker_id: "my-worker"
backend:
  docker: # Use kubernetes here for the same remapping behavior.
    sidecar_image_mappings:
      docker.io/warpdotdev/warp-agent: "registry.internal/warp-agent"
      docker.io/warpdotdev/warp-claude-cli-sidecar: "registry.internal/claude:approved"
      docker.io/warpdotdev/warp-xvfb-sidecar: "registry.internal/computer-use@sha256:<digest>"
```

- When the destination has no tag or digest, the assigned tag/digest is preserved:
  `docker.io/warpdotdev/warp-agent:v123` becomes
  `registry.internal/warp-agent:v123`.
- When the destination includes a tag and/or digest, that destination version
  replaces the assigned version entirely. For example, any version of the Claude
  image above becomes `registry.internal/claude:approved`. Replace `<digest>` with
  the full digest of your mirrored computer-use image before using this config.
- Matching is by normalized repository, not prefix or pattern:
  `warpdotdev/warp-agent` and `docker.io/warpdotdev/warp-agent` identify the same
  source. Duplicate normalized sources, versioned source keys and malformed
  references are rejected at startup.
- Mappings act once on the assigned repositories. A mapped destination is not
  remapped again. Unmatched images and mount options are unchanged; no sidecars
  are injected.
- Claude Code, Codex, and Antigravity runs driven over the Agent Client Protocol
  (ACP) are assigned the harness's ACP sidecar,
  `docker.io/warpdotdev/warp-{harness}-acp-sidecar`, pinned by digest
  (Antigravity is ACP-only, using `docker.io/warpdotdev/warp-antigravity-acp-sidecar`
  with no CLI sidecar fallback). When a harness's CLI sidecar repository
  (`docker.io/warpdotdev/warp-{harness}-cli-sidecar`) is mapped and its ACP
  repository is not, the worker maps the ACP repository to the CLI destination,
  at the destination's pinned version or `latest`. Those runs then use your
  mirrored CLI sidecar and drive the harness through a terminal instead of
  pulling the ACP sidecar from Docker Hub. To use ACP, mirror the ACP sidecar and
  map its repository as well.
- Legacy `sidecar_image` and Kubernetes `coding_cli_sidecars` settings are
  converted into mappings at startup. `sidecar_image` maps
  `docker.io/warpdotdev/warp-agent`; each `coding_cli_sidecars` harness maps both
  `docker.io/warpdotdev/warp-{harness}-cli-sidecar` and
  `docker.io/warpdotdev/warp-{harness}-acp-sidecar` to its configured image.
  Non-empty `sidecar_image_mappings` cannot be combined with either legacy option.
  These aliases use the same version rules as explicit mappings.
- **Compatibility change:** legacy options now match only official Warp
  repositories. They no longer override arbitrary source images by mount path or
  inject coding-CLI sidecars missing from the assignment. Use explicit mappings
  for non-Warp repositories; the server must assign a sidecar for it to be used.

For Helm installations, configure the equivalent
`kubernetesBackend.sidecarImageMappings` map in your values file.

Docker sidecar pulls use credentials from the worker's Docker configuration
(including credential helpers), just like task-image pulls. Make that
configuration available to the worker process when using private mirrors.
Kubernetes uses `imagePullSecrets` from `backend.kubernetes.pod_template`.
Operators remain responsible for mirroring the selected versions and ensuring
that pinned custom images are compatible with the server and agent.
