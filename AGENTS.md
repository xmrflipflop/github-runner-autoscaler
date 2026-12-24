# AGENTS.md — github-runner-autoscaler

Persistent context for future sessions working on this repository.

## Project

Standalone Go autoscaling controller for ephemeral GitHub Actions runners,
using the official GitHub Runner Scale Set Client (`github.com/actions/scaleset`).
Published as a distroless non-root Docker image; deployed via Docker Compose
with rootless DinD (default) or an external rootless daemon.

## Key upstream facts (verified 2026-12)

- `github.com/actions/scaleset` **v0.5.0** is the pinned release. Its API:
  `NewClientWithGitHubApp`, `EnsureScaleSet` pattern via
  `GetRunnerScaleSet`/`CreateRunnerScaleSet`, `MessageSessionClient`,
  `GenerateJitRunnerConfig`, and the `listener` package (`listener.New`,
  `Listener.Run(ctx, Scaler)`, `InitialMessageID = -1`).
  `DefaultRetryConfig` is a **function** (`DefaultRetryConfig()`), not a value.
- `github.com/docker/docker` **v28.5.2+incompatible** is the pinned SDK.
  - `container.HostConfig` embeds `Resources` (value, not pointer).
  - `container.Summary.State` is `container.ContainerState` (string type).
  - Rootless detection: daemon `Info().SecurityOptions` contains
    `name=rootless` (see moby `daemon/info.go fillSecurityOptions`).
  - Use `errdefs.IsNotFound` (containerd/errdefs), not the deprecated
    `client.IsErrNotFound`; use `ImageInspect`, not `ImageInspectWithRaw`.
  - `UsernsMode` (not `UserNSMode`).
- Official runner image: `ghcr.io/actions/actions-runner`. Startup:
  entrypoint `/home/runner/run.sh` with `ACTIONS_RUNNER_INPUT_JITCONFIG`.
  Runner user is `1001:123` (runner:docker). Image contains passwordless
  sudo — prevented from escalating by dropped caps + no-new-privileges.
- Rootless DinD image: `docker:<ver>-dind-rootless`. The entrypoint ALWAYS
  adds a TCP listener unless you pass explicit `dockerd` args. Running
  `dockerd` directly (as the old Compose example did) BYPASSES
  `dockerd-entrypoint.sh`, which performs the essential rootless setup via
  rootlesskit — that is NOT equivalent. The correct form is
  `entrypoint: ["dockerd-entrypoint.sh"]` with
  `command: ["dockerd", "--host=unix:///run/ci-docker/docker.sock"]` plus
  `DOCKER_TLS_CERTDIR=""`. Rootless socket lives at
  `$XDG_RUNTIME_DIR/docker.sock` (uid 1000). Named volumes start root-owned,
  so a one-time init service must chown the socket/state dirs for uid 1000.
- Statistics semantics (verified against the SDK README and
  examples/dockerscaleset): `TotalAssignedJobs` ALREADY includes running
  jobs (`TotalAssignedJobs >= TotalRunningJobs`). Use it ALONE for capacity;
  adding `TotalRunningJobs` double-counts demand.
- Latest runner release at implementation time: v2.339.1.

## Build / test

```bash
export GOTOOLCHAIN=local   # prevent unexpected toolchain downloads
make build fmt vet test test-race lint
govulncheck ./...
go mod verify
```

- Unit tests: `go test ./...` (no Docker/GitHub needed).
- Integration: `go test -tags integration ./test/integration/...`
  (requires a rootless Docker daemon at DOCKER_HOST). The suite builds a
  compatible fixture image locally (with `/home/runner/run.sh`) when
  INTEGRATION_RUNNER_IMAGE is unset; an unavailable daemon is a hard failure,
  never a silent skip.
- E2E: `go test -tags e2e ./test/e2e/...` (requires a dedicated GitHub test
  installation; skipped by default when E2E_* env vars are absent).
- Lint config: `.golangci.yml` (golangci-lint v2 schema).

## Architecture notes

- Controller depends on two small interfaces (`RunnerProvisioner`,
  `JITConfigProvider`) so Docker/GitHub are swappable and unit-testable.
- Capacity: `desired = min(max_runners, assigned_jobs + min_idle_runners)`
  from authoritative GitHub statistics (`TotalAssignedJobs` alone); never
  count job events. Capacity accounting uses `Tracker.Active()`, which
  excludes failed and unknown records so a provisioning failure cannot
  permanently consume capacity. Failed records are garbage-collected after
  a retention window; provisioning retries use bounded exponential backoff.
- Lifecycle: provisioning -> idle -> running -> cleaning; running->idle is
  invalid (one job per runner). `cleaning->cleaning` is valid so redelivered
  completion messages resume an interrupted cleanup (idempotent retries).
  `PhaseUnknown` exists for runners whose state cannot be established after
  a restart; they are retained and never removed automatically.
- Runner names embed a UUID (`runner-<uuid>`) so they stay unique across
  controller restarts; an in-memory counter would collide with leftovers.
- A continuous reconciliation loop (`reconcileDocker`, every 30s) runs
  independent of GitHub job messages and reclaims exited/crashed runners.
  It never removes a runner the tracker believes is running (the job
  completion path is authoritative) and never removes unknown-state runners.
- Ownership labels: `io.github-runner-autoscaler.{managed,instance,scale-set-id,scale-set-name,runner-name,job-id}`.
  Never delete containers without `managed=true` + matching instance +
  matching scale set id. Scale set discovery validates group, labels and
  `DisableUpdate` policy before adoption.
- Secrets: `internal/security.SecretRegistry` is concurrency-safe (mutex),
  supports transient secrets with TTL expiry, and redacts nested structured
  log attributes. JIT configs are registered as transient and never logged
  or mounted as files.
- State: `internal/state` persists only non-secret runner records, atomic
  writes, corrupt/foreign state ignored. Recovery reconciles three sources
  (GitHub events, Docker containers, persisted state); local state is a
  recovery aid, not the sole authority.
- Remote Docker endpoints require mutual TLS (`DOCKER_TLS_VERIFY=1` +
  `DOCKER_CERT_PATH`); plaintext TCP is rejected. Strict resource-limit mode
  verifies enforcement with a disposable probe container at startup.

## Conventions

- Fail closed on ambiguous/unsafe config; no silent fallbacks.
- Pin image digests in examples; controller and runner images upgrade
  independently.
- The scale set is never deleted automatically.
- PAT auth is opt-in (`ALLOW_PAT_AUTH=true`) and discouraged.
- Do not add capabilities back to runner containers.

## Release and image publishing

- Releases are automated with **Release Please** (`release-please-config.json`,
  `.release-please-manifest.json`) driven by Conventional Commits. Release PRs
  and `CHANGELOG.md` are maintained automatically; never hand-edit released
  changelog sections.
- `.github/workflows/release-please.yaml` runs on push to `main`; when a
  release is created it **directly invokes** the reusable
  `.github/workflows/publish.yaml` with the Release Please outputs. Do NOT
  rely on a tag-push trigger: a `GITHUB_TOKEN`-created tag does not trigger
  other workflows.
- `.github/workflows/edge.yaml` publishes the `edge` + `sha-<sha>` tags on
  push to `main` (trusted branches only; never from fork PR code).
- `publish.yaml` builds the image ONCE, runs the validation gate (unit, race,
  integration, govulncheck, Trivy), signs with Cosign (keyless OIDC),
  generates SBOM + provenance attestations, and only then promotes the SAME
  immutable digest to version tags and `latest`. `latest` is updated only for
  successful non-prerelease releases; a concurrency group serialises publishes
  so `latest` cannot be overwritten out of order.
- All GitHub Actions are pinned to full commit SHAs. Verify with actionlint.
- Dependency updates use **Renovate** (`renovate.json`), not Dependabot.
- The old tag-based `.github/workflows/release.yaml` was removed; do not
  reintroduce a tag-push release trigger.

## Known environment limitations (this sandbox)

- No usable Docker daemon for builds: sandbox lacks user namespaces and
  iptables/nftables permissions, so rootless dockerd and buildkit mounts
  fail. Image builds and integration tests must run in CI or a proper host.
- `gh` CLI is authenticated as `xmrflipflop` with repo/workflow scopes.