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
  adds a TCP listener unless you pass explicit `dockerd` args; the Compose
  example overrides `entrypoint: ["dockerd"]` with
  `command: ["--host=unix:///run/ci-docker/docker.sock"]` and sets
  `DOCKER_TLS_CERTDIR=""` to avoid TLS cert generation and TCP ports.
  Rootless socket lives at `$XDG_RUNTIME_DIR/docker.sock` (uid 1000).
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
  (requires a rootless Docker daemon at DOCKER_HOST).
- E2E: `go test -tags e2e ./test/e2e/...` (requires a dedicated GitHub test
  installation; skipped by default).
- Lint config: `.golangci.yml` (golangci-lint v2 schema).

## Architecture notes

- Controller depends on two small interfaces (`RunnerProvisioner`,
  `JITConfigProvider`) so Docker/GitHub are swappable and unit-testable.
- Capacity: `desired = min(max_runners, assigned_jobs + min_idle_runners)`
  from authoritative GitHub statistics; never count job events.
- Lifecycle: provisioning -> idle -> running -> cleaning; running->idle is
  invalid (one job per runner). Failed/cleaning states exist for recovery.
- Ownership labels: `io.github-runner-autoscaler.{managed,instance,scale-set-id,runner-name,job-id}`.
  Never delete containers without `managed=true` + matching instance.
- Secrets: `internal/security.SecretRegistry` redacts logs/errors; JIT
  configs are registered and never logged or mounted as files.
- State: `internal/state` persists only non-secret runner records, atomic
  writes, corrupt/foreign state ignored.

## Conventions

- Fail closed on ambiguous/unsafe config; no silent fallbacks.
- Pin image digests in examples; controller and runner images upgrade
  independently.
- The scale set is never deleted automatically.
- PAT auth is opt-in (`ALLOW_PAT_AUTH=true`) and discouraged.
- Do not add capabilities back to runner containers.

## Known environment limitations (this sandbox)

- No usable Docker daemon for builds: sandbox lacks user namespaces and
  iptables/nftables permissions, so rootless dockerd and buildkit mounts
  fail. Image builds and integration tests must run in CI or a proper host.
- `gh` CLI is authenticated as `xmrflipflop` with repo/workflow scopes.