# Deployment

## Supported deployment methods

1. **Rootless DinD** (default) — `examples/rootless-dind/`. Self-contained:
   one privileged DinD container plus the hardened controller.
2. **External rootless Docker** — `examples/external-rootless-docker/`.
   Connects to an existing dedicated rootless daemon (Unix socket or mTLS);
   avoids the privileged DinD exception.

Both use only published images. No local compilation or image builds.

## Controller container hardening

The published image and Compose configuration enforce:

```yaml
user: "1000:1000"
privileged: false
read_only: true
init: true
cap_drop: [ALL]
security_opt: ["no-new-privileges:true"]
restart: unless-stopped
mem_limit: 512m
memswap_limit: 512m
cpus: 1.0
pids_limit: 128
stop_grace_period: 60s
```

These are initial defaults, not universal requirements. They were validated
against the controller's working set (no shell, no compiler, static binary);
adjust only with documented justification.

### Mounts

Only explicitly required resources are mounted:

- the private Docker API socket or TLS credentials,
- the GitHub App private key (read-only),
- minimal controller state (optional).

Never mount: the host root filesystem, host `/proc` or `/sys`, the host
Docker socket, host SSH credentials, host user home directories or unrelated
application volumes. No host network, PID, IPC or user namespaces. No
published ports by default.

### Health checks

The distroless runtime has no shell or curl. The controller exposes an
application-native health endpoint (`/healthz`, `/readyz`) on `HEALTH_ADDR`.
Because the port is not published, compose health checks are performed from
a debug container or by the operator; see `examples/rootless-dind/verify.sh`
and docs/operations.md.

## DinD container exception

The official rootless DinD container requires `privileged: true` under
standard Docker configurations because rootlesskit creates user and network
namespaces. This is an unavoidable, documented exception. Controller
hardening options are deliberately **not** applied to the DinD container
because they would prevent required namespace creation.

## Socket security

The controller has administrative access to the dedicated CI Docker daemon.
Treat this as a privileged control-plane capability regardless of the
controller's container user.

- Runner containers never receive the host socket, the nested socket,
  Docker API client certificates, or controller state/credentials.
- Mounting a socket read-only does **not** restrict Docker API operations;
  it is not an authorisation mechanism.

## Deployment steps

```bash
cd examples/rootless-dind
cp .env.example .env       # edit values
mkdir -p secrets
# The key must be readable by the controller's uid 1000. As uid 1000:
install -m 600 /path/to/github-app.pem secrets/github-app.pem
# As any other user:
#   sudo install -m 400 -o 1000 -g 1000 /path/to/github-app.pem secrets/github-app.pem

docker compose config --quiet
docker compose pull
docker compose up -d
docker compose ps
docker compose logs -f controller
```

## File-backed Compose secrets

The GitHub App key is mounted as a read-only file through a long-form bind
mount with `create_host_path: false`, so a missing key fails
`docker compose up` instead of Docker creating an empty directory in its
place. A bind mount keeps the host file's owner and mode, and the controller
runs as uid 1000: the host file must be **readable by uid 1000**, i.e. owned
by uid 1000 with mode `0600` or `0400`. A key owned by another user fails
controller startup with `permission denied`; fix the owner rather than
making the key group- or world-readable. Docker *secret* objects
(Swarm-style) are not used because this deployment is standalone Compose.

The example also bounds container logs (`json-file`, `max-size: 10m`,
`max-file: 3`) and disables controller core dumps (`ulimits: core: 0`) so
that key material and tokens held in memory are never written to a host
crash dump.

## Verification

After deployment:

```bash
./verify.sh          # infrastructure invariants
# then run the smoke test and security validation workflows
```

See docs/security-validation.md for the full validation matrix.