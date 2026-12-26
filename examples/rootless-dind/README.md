# Rootless DinD deployment example

Deploys the `github-runner-autoscaler` controller alongside a dedicated
rootless Docker-in-Docker daemon, using only published images. No local
compilation or image builds are required.

## Architecture

```text
Host rootful Docker daemon
    |
    +-- docker (docker:<ver>-dind-rootless, privileged — required for
    |   user namespace creation; runs dockerd as unprivileged uid 1000)
    |     - private Unix socket at /run/ci-docker/docker.sock (named volume)
    |     - no published TCP ports
    |     |
    |     +-- ephemeral hardened runner containers (created/destroyed per job)
    |
    +-- controller (ghcr.io/<owner>/github-runner-autoscaler, non-root,
        read-only, no capabilities)
          - connects to the nested daemon over the private socket volume
          - authenticates to GitHub with the mounted App private key
```

When idle, only the `docker` and `controller` containers remain.

## Prerequisites

- Docker Engine with Compose v2 (`docker compose version`).
- A GitHub App with:
  - **Repository-level scale sets:** repository permission *Administration:
    Read & write* (needed to create/manage the scale set).
  - **Organisation-level scale sets:** organisation permission *Self-hosted
    runners: Read & write*.
  - Installed on the target repository or organisation.
- The App private key saved to `secrets/github-app.pem`, readable by uid
  1000 (see [Private key ownership](#private-key-ownership)).
- An approved, digest-pinned runner image reference (`RUNNER_IMAGE`).

## Deploy

```bash
cd examples/rootless-dind
cp .env.example .env
# Edit .env: GITHUB_URL, GITHUB_APP_CLIENT_ID, GITHUB_APP_INSTALLATION_ID,
# CONTROLLER_IMAGE (digest), RUNNER_IMAGE (digest).

mkdir -p secrets
# Save your GitHub App private key (PEM) here, readable by uid 1000.
# As uid 1000 (`id -u` prints 1000):
install -m 600 /path/to/github-app.pem secrets/github-app.pem
# As any other user:
#   sudo install -m 400 -o 1000 -g 1000 /path/to/github-app.pem secrets/github-app.pem

docker compose config --quiet
docker compose pull
docker compose up -d
docker compose ps
docker compose logs -f controller
```

### Private key ownership

The controller runs as uid 1000 (`user: "1000:1000"`) and reads the key
through a read-only bind mount, which keeps the host file's owner and mode.
The key must therefore be readable by uid 1000 on the host, and by nobody
else: owned by uid 1000 with mode `0600` or `0400`. A key owned by another
user with mode `0600` makes the controller fail at startup with
`permission denied`. Do not make the key group- or world-readable to work
around this; change its owner instead.

The mount sets `create_host_path: false`: if `secrets/github-app.pem` is
missing, `docker compose up` fails instead of Docker creating an empty
root-owned directory at that path.

### Logs and core dumps

Every service logs through the `json-file` driver, rotated at 10 MiB with
three files kept (at most 30 MiB per container). The controller runs with
`ulimits: core: 0`: its memory holds the private key, installation tokens
and JIT configurations, and a host `core_pattern` handler such as
systemd-coredump would otherwise store a dump on the host.

## Verify

```bash
./verify.sh
```

The script checks the deployed infrastructure against the security
invariants in `docs/security-validation.md` without dumping sensitive
configuration (every query uses a targeted `docker inspect` template; no
environment or full inspect output is printed). It covers:

- Compose: configuration validates; no `build:` directives.
- Controller: running; numeric non-root uid (names, `root`, uid/gid 0 and
  an unset user all fail); not privileged; read-only root filesystem;
  `CapDrop` contains `ALL`; `CapAdd` empty; `no-new-privileges`; no
  published ports or host network; no host Docker socket; only the allowed
  mounts (`docker-socket` volume read-only at `/run/ci-docker`,
  `controller-state` volume, read-only `github-app.pem` bind).
- DinD: running; no published ports; socket volume exists and is mounted.
- Nested daemon (via `docker exec <dind> docker -H unix:///run/ci-docker/docker.sock`):
  reachable; rootless (`SecurityOptions` contains `name=rootless`); no
  `tcp://` host and no listening TCP socket in the dind network namespace
  (Docker's embedded DNS on `127.0.0.11` excepted); every container carries
  the `io.github-runner-autoscaler.managed` label (the strict-limit probe is
  labelled `managed=false` and is not flagged).
- Each managed runner: `CapDrop` `ALL`, `CapAdd` empty, `no-new-privileges`,
  not privileged, uid `1001`, no published ports, `managed=true` label.

Each check reports `PASS`, `FAIL` or `NOT EXECUTED`. A check FAILS when the
invariant is violated **or** its data cannot be obtained (missing container,
unreachable daemon, docker error). Per-runner checks are `NOT EXECUTED` on
an idle stack with no runner container; they are counted separately and do
not fail the run. The exit status is non-zero when any check failed.

The script's own tests use a stubbed `docker` command and need no daemon:

```bash
./verify_test.sh
```

## Optional overlays

Strict per-runner resource limits:

```bash
docker compose -f compose.yaml -f compose.runner-limits.yaml up -d
```

Metrics collection:

```bash
docker compose -f compose.yaml -f compose.observability.yaml up -d
```

Overlays are optional: all essential security controls are present in the
default configuration.

## Notes and limitations

- The `docker` (DinD) container is **privileged**. This is unavoidable for
  rootless DinD under standard Docker configurations: rootlesskit needs to
  create user/network namespaces. Do not apply controller hardening options
  to it. See `docs/threat-model.md` for the residual risk.
- Runner containers cannot run Docker builds, container actions, service
  containers or jobs requiring sudo (see `docs/threat-model.md`).
- Updating the DinD image interrupts all nested runners; treat it as a
  separate maintenance operation (`docs/upgrades.md`).
- The scale set is **never** deleted by the controller on shutdown. Deleting
  it is an explicit administrative operation.