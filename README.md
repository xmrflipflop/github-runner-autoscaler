# github-runner-autoscaler

A security-focused autoscaling controller for ephemeral GitHub Actions
runners, powered by GitHub's official
[Runner Scale Set Client](https://github.com/actions/scaleset). Docker-based
execution without Kubernetes.

> **Independent project.** `github-runner-autoscaler` is not an official
> GitHub product. It uses GitHub's official Scale Set Client library and the
> official `ghcr.io/actions/actions-runner` image, but is maintained
> independently.

## Project status

Unit, race and script tests run on every change. The Docker integration gate
(a fresh rootless DinD Compose deployment from empty volumes), the resource
limit checks and the live end-to-end suite against real GitHub jobs on the
hardened runner container have completed successful runs, and the image
pipeline publishes only signed, attested, natively tested multi-platform
digests. The [validation matrix](docs/security-validation.md#automated-test-suites)
lists the latest successful run of each suite, and the
[claims classification](docs/security-validation.md#claims-classification)
records what is tested, unsupported or still unverified, including the
remaining limitations.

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
- **Many repositories, one budget.** One controller can serve several
  repositories, organisations or scale sets from a versioned YAML file, on
  one dedicated rootless daemon, under a global runner limit with
  work-conserving round-robin scheduling
  ([multiple scale sets](docs/multi-scale-set.md); the limit has one
  documented exception for lost Docker creation responses, see
  [physical capacity accounting](docs/multi-scale-set.md#physical-capacity-accounting)).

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
| Capacity | `MAX_RUNNERS` limit on runner containers that exist or may exist (including ambiguous creations and recovered containers of unknown state), enforced at every decision; capacity released only after confirmed removal; all lifecycle decisions serialised in one event loop. One bounded exception: a creation the daemon completes after its reservation expired (see Known limitations) |
| Ownership | Every managed container carries `io.github-runner-autoscaler.*` labels; unmanaged resources are never deleted |
| Secrets | Redaction registry scrubs keys, tokens and JIT configs from logs and errors |

Residual risks (shared kernel, privileged DinD container, job credentials)
are documented in the [threat model](docs/threat-model.md). This architecture
is **not** a hostile multi-tenant sandbox.

## Prerequisites

- Docker Engine with Compose v2 on the deployment host.
- A GitHub App with:
  - **Repository-level scale sets:** repository permission *Administration:
    Read & write* (*Metadata: Read-only* is granted automatically).
  - **Organisation-level scale sets:** organisation permission *Self-hosted
    runners: Read & write*.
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
2. Set permissions (see [docs/authentication.md](docs/authentication.md)):
   repository permission *Administration: Read & write* for repository-level
   scale sets, or organisation permission *Self-hosted runners: Read & write*
   for organisation-level scale sets.
3. Generate a private key and download the PEM.
4. Install the App on the target repository or organisation and note the
   installation ID and client ID.

## Configuration reference

Two configuration modes share one implementation:

- **Single scale set** (`CONFIG_FILE` unset): environment variables with safe
  defaults, as in every release so far. See
  [docs/configuration.md](docs/configuration.md) and
  [examples/rootless-dind/.env.example](examples/rootless-dind/.env.example).
- **Multiple scale sets** (`CONFIG_FILE=/etc/autoscaler/config.yaml`): a
  versioned YAML file with named GitHub App authentication profiles, global
  and per-scale-set capacity, and default inheritance; shared infrastructure
  settings stay in the environment. See
  [docs/multi-scale-set.md](docs/multi-scale-set.md) and
  [examples/multi-scale-set/config.example.yaml](examples/multi-scale-set/config.example.yaml).

GitHub has no account-level runner registration for personal accounts: to
serve several personal repositories, configure one repository-level scale
set per repository (one GitHub App installation can cover all of them).
Workflows keep targeting their scale set name, e.g. `runs-on: docker-ci`.

## Docker Compose deployment

Supported examples:

1. [Rootless DinD](examples/rootless-dind/README.md) — self-contained, the
   default. Requires a privileged DinD container (documented exception).
2. [Multi-scale-set rootless DinD](examples/multi-scale-set/README.md) — the
   same architecture and hardening (enforced by a CI drift test) with
   several scale sets from `config.yaml`.
3. [External rootless Docker](examples/external-rootless-docker/README.md) —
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
# On the host: examples/rootless-dind/verify.sh (non-zero exit on any failure)
# Integration (rootless daemon): INTEGRATION_REQUIRED=true make test-integration
# End to end (dedicated GitHub test installation): make test-e2e
# Full procedures and test suites: docs/security-validation.md
```

## Release process and image publishing

Releases are fully automated with [Release Please](https://github.com/googleapis/release-please-action)
and [Conventional Commits](https://www.conventionalcommits.org/). No manual
Git tags are created.

### Tagging strategy

| Tag | Meaning | Updated by |
| - | - | - |
| `edge` | Latest successfully validated build from `main`. | `edge.yaml` (push to main) |
| `sha-<full-commit-sha>` | Traceable **release** build of a commit. | Release publishes |
| `sha-edge-<full-commit-sha>` | Traceable **edge** build of a commit (separate namespace so edge and release publishes of the same commit cannot race on one tag). | `edge.yaml` |
| `latest` | Latest successfully validated **stable** release. | Release publish (stable only) |
| `0.1.0`, `0.1`, `0` | Semantic version tags. | Release publish |

All images are multi-platform (`linux/amd64`, `linux/arm64`) and published to
`ghcr.io/xmrflipflop/github-runner-autoscaler`.

### How a release happens

1. Conventional commits (`feat:`, `fix:`, `feat!:` …) land on `main`.
2. `release-please.yaml` opens/updates a **release pull request** that bumps
   the version and maintains `CHANGELOG.md`.
3. Merging the release PR makes Release Please create the Git tag and GitHub
   release, then **directly invokes** the reusable `publish.yaml` workflow
   using its outputs. (GitHub does not let a `GITHUB_TOKEN`-created tag trigger
   another workflow, so publishing is invoked explicitly rather than relying
   on a tag-push trigger.)
4. `publish.yaml` runs the validation gate (unit, race, govulncheck, source
   scan, and the integration suite in required mode against the rootless
   DinD Compose stack), pushes the image **once** to a unique candidate tag,
   checks it contains exactly `linux/amd64` and `linux/arm64`, scans each
   platform with Trivy, signs it with Cosign (keyless, GitHub OIDC), attaches
   SPDX SBOM and build provenance attestations, verifies the signature and
   attestations, runs that exact candidate on native `linux/amd64` and
   `linux/arm64` runners without registry credentials (`--version`,
   `validate-config`, `preflight` against rootless DinD), and only then
   promotes the **same immutable digest** to the consumer tags. A failed
   architecture leaves every consumer tag, including `latest`, unchanged.

### Security properties

- Images are **never** published from untrusted pull request code: the
  publishing workflows have no `pull_request` trigger and run only on trusted
  branches.
- No consumer tag exists before every validation, signing and verification
  step succeeds; any failure leaves the previous tags untouched.
- Immutable tags (`sha-<sha>`, `sha-edge-<sha>`, `<version>`) are never moved
  to a different digest; `latest`, `<major>` and `<major.minor>` are never
  moved to an older version; pre-releases get only their exact version tag.
  These guards are covered by `test/workflow/promote_test.sh`.
- Publishes are serialised per channel. Edge and release publishes of the
  same commit write different SHA tag namespaces, so they cannot race.
- A failed release publish can be recovered with the **Release recovery**
  workflow (`release-recovery.yaml`), also after `main` has moved on: it
  binds the original candidate to the requested release (the `v<version>`
  tag must resolve to the release commit; both platforms' OCI version and
  revision labels must match, which rejects edge candidates; signature,
  SBOMs and provenance must name that commit), re-runs the native
  architecture tests and re-promotes it — no rebuild, no re-sign, immutable
  tags never overwritten. It is exercised with a disposable
  `0.0.0-drill.<n>` prerelease (`release-drill.yaml`, see
  [docs/operations.md](docs/operations.md#release-recovery-and-drills)).
- `edge` only moves forward along the history. Publish runs created for
  commits before that guard (before `78c0fd9`) must not be re-run: a re-run
  uses that commit's unguarded script (see
  [docs/operations.md](docs/operations.md#do-not-re-run-publish-runs-that-predate-the-edge-ordering-guard)).
- All GitHub Actions are pinned to full commit SHAs; workflow permissions are
  least-privilege per job.
- The final publish step verifies the promoted tags can be pulled and their
  signatures verified without credentials (requires the GHCR package to be
  public).

The rewritten pipeline has not yet completed a publish; see the
[claims classification](docs/security-validation.md#claims-classification).

### Verifying an image

```bash
# Verify the Cosign signature (restricted to the trusted publishing workflow).
cosign verify \
  --certificate-oidc-issuer=https://token.actions.githubusercontent.com \
  --certificate-identity='https://github.com/xmrflipflop/github-runner-autoscaler/.github/workflows/publish.yaml@refs/heads/main' \
  ghcr.io/xmrflipflop/github-runner-autoscaler@sha256:<digest>

# Verify the build provenance attestation.
gh attestation verify --owner xmrflipflop \
  oci:ghcr.io/xmrflipflop/github-runner-autoscaler@sha256:<digest>
```

Previous immutable digests remain available for rollback (see
[docs/upgrades.md](docs/upgrades.md)).

### Dependency management

[Renovate](renovate.json) proposes dependency updates (Go modules, GitHub
Actions, Docker base images and the image pins in the example `.env.example`
files) as pull requests; non-major updates are automerged once CI passes,
major updates are reviewed manually. It runs only when the Mend Renovate
GitHub App is installed on the repository; see
[docs/upgrades.md](docs/upgrades.md). Approved updates
flow into subsequent releases through the normal Conventional Commit flow.
Images are never deployed to consumer infrastructure automatically.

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
- A timed-out container creation holds its slot for 4 minutes and two
  Docker inventories, then the slot is reused. If the daemon still completes
  that creation later, the runner limit is exceeded by that container until
  it is retired (its runner identity was already removed, so it never
  becomes ready); this is reported (`scale_set_late_creations_total`,
  `global_over_capacity_runners`) and pauses provisioning meanwhile
  ([details](docs/multi-scale-set.md#physical-capacity-accounting)).
- Enterprise-level scale set registration is not validated and therefore not
  supported.
- Scale sets in one deployment share the daemon, its aggregate resource
  budget, its default bridge network and the host kernel: they are not
  isolated from each other as hostile tenants. Use separate deployments for
  workloads of different trust levels
  ([multiple scale sets](docs/multi-scale-set.md#security-and-resource-limitations)).
- Configuration changes require recreating the controller (no live reload);
  removing a scale set requires draining it first.

## Threat model

[docs/threat-model.md](docs/threat-model.md)

## Security reporting

See [SECURITY.md](SECURITY.md). Please do not open public issues for
vulnerabilities.

## License

Apache-2.0. See [LICENSE](LICENSE).