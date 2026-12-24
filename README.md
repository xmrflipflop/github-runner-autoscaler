# github-runner-autoscaler

A security-focused autoscaling controller for ephemeral GitHub Actions
runners, powered by GitHub's official
[Runner Scale Set Client](https://github.com/actions/scaleset). Docker-based
execution without Kubernetes.

> **Independent project.** `github-runner-autoscaler` is not an official
> GitHub product. It uses GitHub's official Scale Set Client library and the
> official `ghcr.io/actions/actions-runner` image, but is maintained
> independently.

## Why?

- **Ephemeral by construction.** Every job gets a freshly provisioned runner
  container that is destroyed afterwards. No persistent runners, no shared
  writable state between jobs.
- **Hardened by default.** Runners run unprivileged, with no Linux
  capabilities, `no-new-privileges`, seccomp filtering, no host namespace
  sharing, no mounts, no published ports, and no credentials beyond the
  short-lived JIT configuration GitHub issues per job.
- **No Kubernetes, no webhooks, no host Docker socket.** The controller
  only makes outbound HTTPS connections to GitHub and talks to a dedicated
  (rootless) Docker daemon over a private Unix socket or mutual TLS.
- **Deploy with published images.** Consumers need only a Compose file, an
  approved image digest and a GitHub App key. No compilers, no image builds.

## Architecture

```mermaid
flowchart TB
    subgraph GH["GitHub"]
        API["Scale Set API"]
    end

    subgraph HOST["Host running Docker Engine"]
        subgraph DIND["docker (rootless DinD, privileged*)"]
            DAEMON["Nested rootless dockerd<br/>private Unix socket"]
            R1["Ephemeral runner A"]
            R2["Ephemeral runner B"]
        end
        CTRL["controller<br/>non-root, read-only,<br/>no capabilities"]
    end

    API -- "outbound HTTPS / long polling" --> CTRL
    CTRL -- "container create/start/remove<br/>via private socket" --> DAEMON
    DAEMON --- R1
    DAEMON --- R2
```

\* The rootless DinD container is privileged because rootlesskit must create
user and network namespaces. This is the single unavoidable exception for
this deployment method; see the [threat model](docs/threat-model.md) for the
residual risk and the
[external rootless daemon example](examples/external-rootless-docker) that
avoids it.

When idle, only the `docker` and `controller` containers remain running.

## Security model

| Control | Implementation |
| - | - |
| Runner isolation | Fresh unprivileged container per job; no capabilities; `no-new-privileges`; private IPC/PID namespaces; daemon default seccomp profile |
| Credentials | GitHub App private key stays in the controller; runners receive only a short-lived JIT config |
| Docker API | Private Unix socket or mTLS only; plaintext TCP rejected; no host socket mounted anywhere |
| Rootless enforcement | Controller refuses to start against a non-rootless daemon by default |
| Image integrity | Runner image must be a digest reference when `REQUIRE_RUNNER_IMAGE_DIGEST=true` |
| Capacity | Hard `MAX_RUNNERS` limit; in-flight provisioning counted; duplicate messages cannot cause runaway creation |
| Ownership | Every managed container carries `io.github-runner-autoscaler.*` labels; unmanaged resources are never deleted |
| Secrets | Redaction registry scrubs keys, tokens and JIT configs from logs and errors |

Residual risks (shared kernel, privileged DinD container, job credentials)
are documented in the [threat model](docs/threat-model.md). This architecture
is **not** a hostile multi-tenant sandbox.

## Prerequisites

- Docker Engine with Compose v2 on the deployment host.
- A GitHub App with:
  - **Repository permissions:** *Administration: Read & write*, *Self-hosted
    scale sets: Read & write*.
  - Installed on the target repository or organisation.
- The App private key (PEM) available to save into the deployment directory.

## Supported platforms

- Controller image: `linux/amd64`, `linux/arm64`.
- Deployment host: any Linux with Docker Engine 24+ and Compose v2.
- The nested daemon is the official `docker:<version>-dind-rootless` image.

## Quick start

From an empty deployment directory, using only published images:

```bash
# 1. Get the deployment files.
git clone https://github.com/xmrflipflop/github-runner-autoscaler.git
cd github-runner-autoscaler/examples/rootless-dind

# 2. Configure.
cp .env.example .env
# Edit .env: GITHUB_URL, GITHUB_APP_CLIENT_ID, GITHUB_APP_INSTALLATION_ID,
# CONTROLLER_IMAGE (digest), RUNNER_IMAGE (digest).

# 3. Save the GitHub App private key.
mkdir -p secrets
install -m 600 /path/to/github-app.pem secrets/github-app.pem

# 4. Deploy.
docker compose config --quiet
docker compose pull
docker compose up -d
docker compose ps
docker compose logs -f controller
```

No compiler, source patches, image builds, Kubernetes or additional host
services are required.

## GitHub App setup

1. Create a GitHub App (Settings → Developer settings → GitHub Apps).
2. Set repository permissions: *Administration: Read & write* and *Self-hosted
   scale sets: Read & write* (see [docs/authentication.md](docs/authentication.md)).
3. Generate a private key and download the PEM.
4. Install the App on the target repository or organisation and note the
   installation ID and client ID.

## Configuration reference

All configuration is environment-based with safe defaults. See
[docs/configuration.md](docs/configuration.md) for the complete reference
and [examples/rootless-dind/.env.example](examples/rootless-dind/.env.example)
for a commented template.

## Docker Compose deployment

Two supported examples:

1. [Rootless DinD](examples/rootless-dind/README.md) — self-contained, the
   default. Requires a privileged DinD container (documented exception).
2. [External rootless Docker](examples/external-rootless-docker/README.md) —
   connects to an existing dedicated rootless daemon; avoids the privileged
   DinD exception.

Optional overlays add strict per-runner limits and metrics
(`compose.runner-limits.yaml`, `compose.observability.yaml`).

## Example GitHub workflows

Copy from [examples/workflows/](examples/workflows/):

- `smoke-test.yaml` — verify the runner is operational.
- `security-validation.yaml` — validate runner security invariants.
- `ephemeral-state-test.yaml` — prove runners are ephemeral.
- `concurrency-test.yaml` — verify `MAX_RUNNERS` enforcement.
- `cancellation-test.yaml` — verify cancellation handling.

## Operational commands

```bash
# Validate configuration (sanitised output only).
docker compose run --rm controller validate-config

# Runtime preflight: Docker connectivity, rootless mode, runner image.
docker compose run --rm controller preflight

# Health endpoints (inside the controller network namespace).
#   GET /healthz  — liveness
#   GET /readyz   — readiness

# Logs.
docker compose logs -f controller

# Deployment verification (security invariants).
./examples/rootless-dind/verify.sh
```

The controller also supports `--version`:

```bash
docker run --rm ghcr.io/xmrflipflop/github-runner-autoscaler@sha256:... --version
```

## Validation

```bash
# Inside a runner (workflow): examples/workflows/security-validation.yaml
# On the host: examples/rootless-dind/verify.sh
# Full procedures: docs/security-validation.md
```

## Upgrade and rollback

See [docs/upgrades.md](docs/upgrades.md). In short: update `CONTROLLER_IMAGE`
to the approved digest, `docker compose pull controller`, recreate only the
controller container, reconcile, then run the smoke test and security
validation. Rollback restores the previous approved digest.

## Known limitations

- Runners cannot run Docker builds, container actions, service containers or
  jobs requiring sudo (see [docs/threat-model.md](docs/threat-model.md)).
- Rootless DinD is not VM isolation; all containers share the host kernel.
- `aggregate` resource mode does not give individual runners independent
  limits.
- Zero-downtime upgrades are not guaranteed; see
  [docs/upgrades.md](docs/upgrades.md).
- Enterprise-level scale set registration is not validated and therefore not
  supported.

## Threat model

[docs/threat-model.md](docs/threat-model.md)

## Security reporting

See [SECURITY.md](SECURITY.md). Please do not open public issues for
vulnerabilities.

## License

Apache-2.0. See [LICENSE](LICENSE).