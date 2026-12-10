# Per-execution credential proxy
## Summary
An execution that uses HTTP proxy credentials runs a separate proxy container next to the task container. The proxy adds bearer credentials to matching HTTPS requests from the agent. The agent never receives a credential value. warp-server owns the product and server design in `specs/REMOTE-3768/PRODUCT.md` and `specs/REMOTE-3768/TECH.md`. This document covers the worker.
## Proxy
The proxy is the `credential-proxy` subcommand of this binary (`internal/credentialproxy`). It runs from the worker's release image, `warpdotdev/oz-agent-worker:<version>`, so the proxy needs no separate image pipeline.
- Configuration comes from `OZ_CREDENTIAL_PROXY_SERVER_URL`, `OZ_CREDENTIAL_PROXY_TOKEN`, `OZ_CREDENTIAL_PROXY_SESSION`, and the execution CA in `/tmp/ca.pem` and `/tmp/ca-key.pem`.
- Every `poll_seconds` (60), the proxy calls `POST /api/v1/credential-proxy/config` with the proxy token. A rule has a host, methods, path prefixes, and either a bearer value or a Vault reference with a run identity token.
- For a Vault rule, the proxy logs in with `POST /v1/auth/<mount>/login` and reads `GET /v1/<secret_path>`. It supports KV versions 1 and 2 and Vault namespaces. It reuses the Vault token until three quarters of its lease, and it logs in again once after a 403 response.
- The proxy writes `/tmp/oz-credential-proxy-ready` only after the first load succeeds. If it cannot load within 25 seconds, it exits with an error.
- If a refresh fails, the proxy keeps the previous values for three poll intervals. After that, it returns 503 for credential hosts.
- The agent authenticates with `Proxy-Authorization: Basic` and the session token. The proxy compares the token in constant time.
- For `CONNECT` to a credential host, the proxy terminates TLS with a leaf certificate from the execution CA. It serves HTTP/1.1 and forwards permitted requests with `Authorization: Bearer`. It returns 403 for other methods, other paths, and paths that are not clean or that contain encoded characters.
- For `CONNECT` to other hosts, the proxy opens a plain tunnel without interception. It forwards plain HTTP requests without a credential, and it denies them for credential hosts.
- The proxy writes one JSON line for each request with the host, method, path without the query, decision, and status. It never writes credential values or tokens.
## Worker
- `--credential-proxy-image` (`OZ_CREDENTIAL_PROXY_IMAGE`) selects the proxy image. Release builds default to their own image. Development builds have no default. The worker advertises `credential_proxy_v1` only for the Docker backend with a proxy image. The server cannot select the image.
- The worker creates a bridge network and a proxy container for each execution. The container drops all capabilities, has `no-new-privileges`, and is limited to 256 MB and one CPU. It publishes no ports.
- The CA private key is copied only to the proxy container, owned by the image's `oz` user with mode 0600. The agent gets the public CA and a trust bundle that keeps the task image's system roots.
- The worker checks `GET /api/v1/credential-proxy/ready` before it starts the proxy and every 5 seconds while the run is active. It cancels the run after three failed checks or when the proxy exits.
- The agent receives `HTTPS_PROXY=http://oz:<session>@credential-proxy:17323`, the CA variables, and `NO_PROXY` for Warp control hosts. Task configuration that sets these variables or the proxy variables is rejected.
- Cleanup removes the proxy and its network on every path. A kept agent container does not keep its proxy.
- Direct, Kubernetes, and command backends, and standbys, reject proxy assignments.
## Testing and validation
- `internal/credentialproxy`: a fake warp-server, a fake Vault, and real TLS upstreams check injection, rotation, Vault token reuse and re-login, KV versions, denied methods and paths, tunneling without interception, plain HTTP, proxy authentication, lease expiry, failed refreshes, and logs without secrets.
- `internal/worker`: Docker API tests check the proxy command, environment, image selection, CA ownership, readiness, resources, cleanup, and failure paths. Capability tests check that a worker without a proxy image does not advertise `credential_proxy_v1`.
- A local Oz run checks the full path with a local Vault.
