# AGENTS.md — github-runner-autoscaler

Persistent context for future sessions working on this repository.

## Project

Standalone Go autoscaling controller for ephemeral GitHub Actions runners,
using the official GitHub Runner Scale Set Client (`github.com/actions/scaleset`).
Published as a distroless non-root Docker image; deployed via Docker Compose
with rootless DinD (default) or an external rootless daemon.

## Key upstream facts (verified 2026-12)

- `github.com/actions/scaleset` **v0.5.0** is the pinned release. In its
  `listener`, an error returned from `Scale` stops `Listener.Run` (the
  message is redelivered only after a restart). Its API:
  `NewClientWithGitHubApp`, `EnsureScaleSet` pattern via
  `GetRunnerScaleSet`/`CreateRunnerScaleSet`, `MessageSessionClient`,
  `GenerateJitRunnerConfig`, `RemoveRunner` (maps the service's
  `JobStillRunningException` to `scaleset.JobStillRunningError`; wrapped as
  `gh.ErrRunnerBusy`), and the `listener` package (`listener.New`,
  `Listener.Run(ctx, Scaler)`, `InitialMessageID = -1`).
  `DefaultRetryConfig` is a **function** (`DefaultRetryConfig()`), not a value.
  `GetRunnerScaleSet` and `GetRunnerByName` report "absent" as `(nil, nil)`,
  NOT `NotFoundError`; always nil-check the result
  (`GetRunnerGroupByName` does return an error when absent).
- GitHub App permissions for scale sets: repository-level needs repository
  *Administration: Read & write* only; organisation-level needs the
  organisation permission *Self-hosted runners: Read & write*. There is no
  "Self-hosted scale sets" permission.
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
- Admission semantics (verified live, E2E run 52183388844): the message
  carrying a `JobAvailable` already counts that job in `TotalAssignedJobs`
  (assigned against `X-ScaleSetMaxCapacity` BEFORE acquisition). The
  capacity header (read by the listener when it issues each `GetMessage`;
  `SetMaxRunners` affects only the NEXT poll) is the admission gate;
  declining an offer does not reduce admission (GitHub requeues it).
  `TotalAvailableJobs`/`TotalAcquiredJobs` are undocumented: logged, used
  only to order demand discovery.
- Docker create semantics: the client cancels on deadline but the daemon
  does not abort/roll back an in-progress creation; a container can appear
  after the failed call (and after a restart). Only 400/404 rejections
  (`docker.ErrCreateRejected`) prove nothing was created.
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
  installation; skipped by default when E2E_* env vars are absent). The
  single-scale-set tests run in LEGACY env mode; `TestMultiScaleSetLive`
  and `TestAdmissionSaturationLive` run from a CONFIG_FILE.
  `E2E_SECOND_GITHUB_URL` (var) puts the second scale set in another repo;
  `E2E_REQUIRE_CROSS_REPOSITORY=true` (the workflow default,
  `require_cross_repository` input) makes it mandatory and fails without
  executed jobs in both repos (`CROSS-REPOSITORY VALIDATION: EXECUTED`
  marker, checked by the summary step). Release qualification requires it
  and publish.yaml `qualify` ENFORCES it (see Release section).
  Test repos: github-runner-autoscaler-e2e-test and
  github-runner-autoscaler-e2e-test-2 (both private; the latter is set as
  E2E_SECOND_GITHUB_URL in the `e2e` environment). Since 2026-12-28 the
  `e2e` environment allows deployments from `main` and tags `v*` only and requires a
  reviewer (xmrflipflop, self-review allowed: single maintainer), so E2E
  can no longer run on feature branches; approve the pending deployment.
- E2E GitHub access preflight (`test/e2e/preflight_test.go`): before any
  controller starts, each harness lists the Default group's scale sets
  through the scale set's own client (registration token -> Actions
  service); 404/401 fail at once with a diagnosis and are remembered per
  (repository, App, installation), other errors retry for 2 min. Without
  it, run 52314221031 (App secrets replaced 2026-12-28 13:30 UTC; the new
  installation did not cover the test repository -> 404 on
  `registration-token`) burned 15m readiness per test into the 120m
  `go test` timeout. CI runs the offline `TestUnit*` E2E helper tests.
- Repository rulesets on `main`: "protect main" (PR + 1 approval, no
  deletion/force push; admins may bypass for PR merges) and "require CI and
  Security checks" (the 3 CI + 4 Security job names, GitHub Actions app
  15368, NO bypass). Renaming any of those jobs requires updating the
  ruleset, otherwise every PR is blocked.
- Compose drift: `python3 test/compose/hardening_test.py` (CI lint) keeps
  examples/multi-scale-set identical in hardening to examples/rootless-dind
  (`extends` cannot be used: Compose interpolates the whole base file).
- Lint config: `.golangci.yml` (golangci-lint v2 schema).

## Architecture notes

- Multi-scale-set (docs/multi-scale-set.md): `CONFIG_FILE` selects the
  versioned YAML (`internal/config/file.go`, strict go.yaml.in/yaml/v4
  `NewLoader` with explicit `WithKnownFields`/`WithUniqueKeys`; pointer
  fields distinguish omitted from 0; `TestFileYAMLDecodingSemantics` pins
  the decoded values; v3 is only an indirect test dependency of testify);
  unset -> legacy env translated to ONE scale set with local ID `default`
  (`adopt_legacy_runners` implied). Legacy scale-set env vars + CONFIG_FILE
  are rejected. One implementation: `controller.Manager` (manager.go) owns
  the single event loop, startup recovery/ownership checks, the global
  scheduling pass, readiness, drain; one `controller.Controller` per scale
  set keeps the 1.x lifecycle code (tracker, retries, state section, scoped
  GitHub client); `session.go` runs one supervisor per scale set (resolve
  remote scale set via EnsureScaleSet, official listener, reconnect with
  SessionBackoff 1s..5m + jitter). A Scale error ends ONLY that scale set's
  session now; it no longer stops the controller.
- Scheduler: pure `reconcile.ScheduleRotating` (job demand first,
  round-robin cursor, warm pools only from capacity not reserved for job
  demand nor committed to outstanding polls, idle warm runners yield when
  jobs wait or over capacity) + `reconcile.AdvertiseRotating` (admission):
  base (serving runners) + unserved assigned jobs + free shares (waiting
  scale sets first) + probes from ONE global budget
  (`global.admission.max_probe_slots`, default 1; NOT one per scale set:
  that over-admitted N jobs). Invariant: Σ max(outstanding poll, advertised)
  - base <= free + probe budget; when earlier commitments exceed it nothing
  new is admitted. `observedSession.GetMessage` sends `c.advertised` read and
  recorded atomically (`beginPoll`/`endPoll`), ignoring the listener's value.
  `Manager.admission` (admission.go, ONE mutex, lock order before c.mu)
  serialises every poll commitment change (beginPoll/endPoll/pollDelivered,
  setSession/markSessionDown, handleMessageGen's messageProcessed) with
  schedule's advertise step (poolStates snapshot -> AdvertiseRotating ->
  setAdvertisedLocked); never held across network calls. Without it a poll
  started with the PREVIOUS advertisement between snapshot and update
  (`TestAdmissionPassIsAtomicWithPollCreation`, hooks `planned`/`contended`).
  Warm-pool grants (provisioned outside the coordinator) count each scale
  set's standing advertisement (`PoolState.Advertised`) as committed.
  `setAdvertised` takes the coordinator; inside a pass use
  `setAdvertisedLocked`. Metrics `admission_assigned_unserved_jobs` /
  `scale_set_assigned_unserved_jobs` = TotalAssignedJobs - serving runners
  (assigned, NOT acquired: GitHub counts before acquisition).
  Probe leases (`reconcile.ProbeLeases`) expire after the holder completed a
  poll carrying it (or 3 min). `admitOffers` declines offers beyond
  max(lastPolled, advertised). The provisioning record IS the reservation.
- Ownership labels add `scale-set-local-id` and `github-url` (normalised
  scope key). `docker.ClassifyLabels` -> Owned / Unverified / Conflict /
  NotOwned: current format needs ALL of scope, remote ID (== resolved, else
  persisted `SetExpectedScaleSetID`), name (EqualFold), runner name; legacy
  (adopter only) = no local ID AND no scope label + 1.x remote ID/name.
  Unverified (identity unknown) = tracked+counted, `Remove` refuses
  (`ErrOwnershipUnverified`). `Owns` = Owned||Unverified. CreateRunner
  refuses without a resolved identity. Startup refuses anything not
  attributable to exactly one scale set; at runtime it is quarantined
  (counted globally, blocks the claimed scale set, never touched).
- State v2: per-scale-set sections with Identity (github_url key, name,
  remote ID); v1 -> `Legacy` section, adopted by the adopter. Newer version
  refused; foreign instance with records refused. Lock taken BEFORE Open.
- `controller.GitHubScaleSet` is the per-scale-set GitHub seam (*gh.Client
  implements it via `OpenSession` returning `gh.MessageSession`);
  test/integration simulates GitHub through it on the real daemon.
- Per-scale-set runner networks were evaluated, NOT implemented (runners
  share the default bridge; documented as a limitation).

- Controller depends on small interfaces (`RunnerProvisioner`,
  `JITConfigProvider`, `RunnerRegistry`, `GitHubScaleSet`) so Docker/GitHub
  are swappable and unit-testable.
- Shared inventory: `Manager.tick` -> ONE `ListAll` -> `attribute` ->
  `Controller.tick(ctx, share, ok)` per scale set (rotating order) ->
  `account` (unattributed = quarantined + untracked; untracked also charged
  to its scale set; represented = record with the container ID or a
  container-less provisioning record with its runner name; `m.removed`
  excludes confirmed removals). A pass with grants not following a tick
  calls `refreshAccounting` first. Failed inventory -> `inventoryOK=false`
  -> no grants, `Blocked` admission. `newTestManager` sets
  `inventoryOK=true` (as after `recover`).
- Ambiguous creations: held until `ambiguousCreateHold` (4m) AND
  `minAbsentObservations` (2) complete inventories without the container
  (`Tracker.MarkAmbiguous/ObserveAbsent/AgeAmbiguous`); container-less
  provisioning intents in state are held from the restart. The timed
  release is a documented trade-off, NOT a hard guarantee: a container the
  daemon creates after the release exceeds the limit until retired
  (identity deregistered at release -> never ready -> retired after the
  registration timeout). Re-attachment to the failed record increments
  `scale_set_late_creations_total` + warning
  (`TestLateContainerAfterReservationExpiry`). Never claim an unconditional
  hard limit in docs.
- Session generations: `setSession` increments `sessionGen` and clears
  `lastStats`; `markSessionDown` clears it too; `scaler` carries the gen;
  `handleMessageGen` ignores stats/acquisition of superseded sessions;
  health is true only after the initial statistics were processed.
- Remote replacement: after a failed session, `verifyRemote` ->
  `VerifyScaleSet` (404/empty/other name = definitive) -> `invalidateRemote`
  (scaleSetID 0, `invalidatedID` kept for deregistration); `resolve` refuses
  a different ID while `Physical()>0` or pending deregistrations; identity
  must be durable before use.
- Persistence policy: provisioning/identity/migration fail closed;
  `flushIntent` (cleanup, deregistration) proceeds but calls
  `stateWriteFailed` (state unhealthy -> Eligible false); `schedule`
  retries the flush first.
- Failure isolation: per-operation GitHub budget
  (`Manager.githubPassBudget`, 20s; `Controller.passSpent`, `startPass`);
  event-loop metrics via `do(ctx, kind, fn)` (kinds message/tick/control).
- Capacity: `desired = min(max_runners, assigned_jobs + min_idle_runners)`
  per scale set from authoritative GitHub statistics (`TotalAssignedJobs`
  alone); never count job events. `global.max_runners` bounds the sum of
  `Tracker.Physical()` (+ unattributed containers); per scale set
  `max_runners` bounds its own `Tracker.Physical()`: provisioning
  records (including ambiguous creations without a container ID), idle and
  running runners, and cleaning/unknown records that still reference a
  container. Only records confirmed to hold no container (failed, or
  cleaning/unknown without an ID) are excluded. Failed records are
  garbage-collected after a retention window; provisioning retries use
  bounded exponential backoff.
- Concurrency: a single event loop (`Manager.eventLoop`) owns every
  lifecycle decision of every scale set. Listener messages (`Scale` ->
  `Manager.do` -> `handleMessage`) and reconciliation ticks run strictly one
  at a time. `Tracker.Get`/`All`
  return copies; mutate only through Tracker methods (`Move`,
  `SetContainer`, `MarkRunning`, ...). `Manager.serve` stops
  provisioning, joins the supervisors and the loop before `drain` and the
  final state write. Unit tests call `handleMessage`/`schedule` directly
  (`newTestManager` in controller_test.go); serve tests run the real
  upstream listener over scripted `fakeSession`s (`serveWith`).
- Integration `TestMultiScaleSetControllerOnRealDaemon` snapshots
  containers AFTER `d.stop` (a completion drained during stop frees a slot;
  the earlier snapshot made main run 52188538089 fail).
- Never return recoverable Docker errors from `Scale`: in scaleset v0.5.0
  any `Scale` error stops the listener and the controller. Failed removals
  stay in `cleaning` and the tick retries them.
- Lifecycle: provisioning -> idle -> running -> cleaning; running->idle is
  invalid (one job per runner). `cleaning->cleaning` is valid so redelivered
  completion messages resume an interrupted cleanup (idempotent retries).
  `failed->unknown|cleaning` re-attaches a container discovered for an
  ambiguous creation. `PhaseUnknown` exists for runners whose state cannot
  be established; they are never resolved from container age/start time.
- Readiness of a runner = GitHub REST runner status (`internal/github/runners.go`:
  GET .../actions/runners?name=, exact match; installation token minted from
  the App credentials, or the PAT). Identity existence is NOT readiness
  (verified live: GenerateJitRunnerConfig creates the identity offline before
  the process connects; the SDK's RunnerReference has only id/name/scale
  set). `observeRunner` (unconfirmed provisioning + unknown, throttled 15s):
  online&&!busy -> idle, busy -> running, absent/offline -> not-ready window
  (`Runner.NotReadySince`), lookup error -> `LookupFailing` AND the window
  is RESET (an API outage is never proof of inactivity), nothing inferred.
  `reapExpired` -> `retireNotReady` removes runners not-ready beyond
  RUNNER_REGISTRATION_TIMEOUT only after a FRESH unthrottled lookup still
  reports offline/absent (`Tracker.NotReadyExpired`); with no status
  source the old provisioning-only timeout applies and unknown runners are
  retained.
- Idle retirement (idle timeout, max lifetime, surplus in `scaleTo`) goes
  ONLY through `retireIdle`: fresh `RunnerStatus` (error -> preserve, busy
  -> `markBusy`/running), then `withdrawAndRemove`: `DeregisterRunner`
  BEFORE the container is removed (`gh.ErrRunnerBusy` -> preserved as
  running; other errors -> preserved), `Runner.Deregistered` stops a second
  deregistration. Attempts are throttled per runner (`retireChecks`, 15s).
  No registry -> idle runners are never retired. `MarkRunning` is
  idempotent for running runners (delayed JobStarted fills the job ID).
  Residual: the assignment-vs-deregistration race is decided by the Actions
  service (documented in docs/architecture.md); there is no drain API.
- Identity cleanup has ONE path, `releaseIdentity` (after attemptRemoval,
  vanished containers, recovery of missing/exited containers, untracked
  exited containers, ambiguous creations confirmed absent, failed JIT
  config requests: the service may have created the identity before the
  response was lost), skipped when
  `Runner.Completed`/`Deregistered` or the name has no runner label.
  `DeregisterRunner` only removes identities GetRunnerByName shows in this
  scale set (`gh.ErrRunnerNotOwned` otherwise); bounded retries in
  `pendingDeregister`, mirrored in `state.Snapshot.PendingDeregistrations`
  and reloaded by `recover`. E2E GitHub-side checks must run BEFORE harness
  cleanup, which deregisters leftovers itself.
- Readiness signals (`Controller.ReadinessDetails`): `docker` (latest Docker
  op), `github_session` (polls via the `observedSession` listener-client
  wrapper, stale after 3m), `event_loop` (heartbeat, stale after 3 ticks).
- `controller.lock` (flock in STATE_DIR) only stops two processes on one
  host sharing a state dir; it is NOT distributed ownership/leader election.
- Runner names embed a UUID (`runner-<uuid>`) so they stay unique across
  controller restarts; an in-memory counter would collide with leftovers.
- Each reconciliation tick (every 30s, independent of GitHub messages):
  reconcile Docker state (exited/vanished runners, ambiguous creations by
  runner-name label, untracked containers adopted as unknown), retry every
  `cleaning` record on a bounded per-runner backoff (also when the
  container is still running), apply timers, and re-run `scaleTo` from the
  last statistics. It never removes a runner tracked as running.
- Removal is confirmed before capacity is released: records are dropped
  only after `Remove` succeeds (not-found counts as confirmation).
  `CreateRunner` returns the container ID when start fails so the
  controller can track and remove it; drain keeps unconfirmed cleanups
  persisted for the next start.
- Ownership labels: `io.github-runner-autoscaler.{managed,instance,scale-set-id,scale-set-name,runner-name,job-id}`.
  Never delete containers without `managed=true` + matching instance +
  matching scale set id. Scale set discovery validates group, labels and
  `DisableUpdate` policy before adoption.
- Secrets: `internal/security.SecretRegistry` is concurrency-safe (mutex),
  supports transient secrets with TTL expiry, and redacts nested structured
  log attributes. JIT configs are registered as transient and never logged
  or mounted as files.
- State: `internal/state` persists only non-secret runner records, atomic
  fsynced writes, corrupt/foreign state ignored. Intents are flushed BEFORE
  side effects: `scaleTo` flushes the provisioning record before
  `GenerateJITConfig` (flush failure -> record dropped, error returned,
  nothing created); `attemptRemoval` (cleaning) and `releaseIdentity`
  (pending deregistration) flush via `flushIntent`, which only warns
  (cleanup proceeds; the older on-disk record still drives recovery).
  Recovery reconciles three sources
  (GitHub events, Docker containers, persisted state); local state is a
  recovery aid, not the sole authority.
- Remote Docker endpoints require mutual TLS (`DOCKER_TLS_VERIFY=1` +
  `DOCKER_CERT_PATH`); plaintext TCP is rejected. Strict resource-limit mode
  verifies EFFECTIVE enforcement at startup: a disposable `managed=false`
  probe (runner image, runner HostConfig, private cgroupns) reads
  memory/swap/cpu/pids limits from cgroup v2 or v1 inside the container; the
  HostConfig echoed by the daemon is not evidence. The Docker client is
  accessed through the `dockerAPI` interface so these paths are unit
  tested with a fake.
- Canonical Compose (`examples/rootless-dind/compose.yaml`): `x-logging`
  anchor (json-file, 10m x 3) on every service; controller
  `ulimits: core: 0`; private key as a long-form bind with
  `create_host_path: false` (missing key fails `up`; CI jobs that start
  only init+docker need no key). The key must be readable by uid 1000.
- Memory limits never include swap: strict mode sets `MemorySwap = Memory`
  and Compose sets `memswap_limit = mem_limit` (Docker's default allows swap
  equal to the memory limit, doubling it).
- Strict mode is impossible on the default rootless DinD deployment (nested
  rootless dockerd has no delegated cgroup controllers -> SwapLimit=false ->
  refuses to start, by design). It needs a host rootless daemon under a
  systemd user instance with `Delegate=cpu cpuset io memory pids`.
  `.github/workflows/resource-limits.yaml` proves both modes under load
  (aggregate: DinD cgroup; strict: `-tags "integration limits"`
  `TestStrictLimitsEnforcedUnderLoad` on such a host daemon, installed from
  pinned static Docker binaries because the CI host has no Docker apt repo).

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
- `publish.yaml` job graph: `prepare` (resolve `COMMIT_SHA` once; it must
  equal `github.sha`) -> `test` + `integration` (reusable
  `integration.yaml`, `required: true`, against the rootless DinD Compose
  stack) -> `build` (push ONCE to `candidate-<sha>-<run_id>-<attempt>`,
  assert exactly linux/amd64 + linux/arm64) -> `scan` (Trivy per platform
  digest) -> `sign` (Cosign keyless, syft SPDX attestations, build
  provenance) -> `verify` (cosign verify / verify-attestation, gh
  attestation verify) -> `promote` (`.github/scripts/promote.sh`:
  `imagetools create` from the digest; then anonymous pull + verify).
  No consumer tag exists before `promote`. Before promote, `native` (matrix
  ubuntu-24.04 / ubuntu-24.04-arm, NO registry credentials) pulls the exact
  signed CANDIDATE digest anonymously, cosign-verifies signature + SPDX
  attestation, checks `--version` names the commit and runs
  `validate-config` + `preflight` via the Compose controller service on
  rootless DinD. promote needs native and its `if:` requires
  `needs.native.result == 'success'` on both paths, so a failed
  architecture leaves latest and all consumer tags unchanged
  (`test/workflow/publish_graph_test.py` evaluates the `if:` for every
  upstream result combination; runs in CI lint and the publish validation
  gate). The anonymous verify-tags/pull/cosign checks after promotion
  remain in promote.
- Release qualification: publish.yaml `qualify` (needs prepare, no `if:`,
  contents+actions read, workflow token only) runs
  `.github/scripts/qualify-release.sh COMMIT CHANNEL PRERELEASE`; promote
  requires `needs.qualify.result == 'success'`. Stable releases (normal and
  recovery) need a successful e2e.yaml run whose commit's tree == the
  release tree via local two-dot `git diff` ignoring `**/*.md` and
  `.release-please-manifest.json` (NOT the compare API: merge-base
  semantics), plus its `e2e-go-test-json` artifact (30-day retention): no
  fail/skip, TestMultiScaleSetLive + TestAdmissionSaturationLive passed,
  CROSS-REPOSITORY EXECUTED + SATURATION RESULT markers. Edge/prerelease =
  no-op. Callers grant `actions: read`. Tests: `qualify_test.sh` (fake
  `fake-gh-qualify.sh`), `publish_graph_test.py`, `e2e_credentials_test.py`
  (E2E secrets/environment only in dispatch-only e2e.yaml; no
  pull_request_target). Failed qualification -> run E2E on that tree, then
  release-recovery.yaml.
- Release recovery (`release-recovery.yaml` -> publish.yaml `recovery=true`)
  runs from main only (guard job) and works after main advanced: only in
  recovery may commit_sha != github.sha; prepare requires tag `v<version>`
  -> commit_sha (annotated tags dereferenced) and commit_sha an ancestor of
  github.sha; verify_recovered runs `promote.sh verify-candidate IMAGE
  DIGEST VERSION SHA` (exactly amd64+arm64; per-platform OCI
  version/revision labels; rejects edge candidates labelled `dev`), then
  signature + SPDX bound via `--certificate-github-workflow-sha` and
  provenance `--source-digest`. prepare/verify_recovered/promote check out
  github.sha (current main's scripts); only `native` checks out the
  historical commit. release-recovery.yaml takes NO concurrency group (caller
  and callee on the same group deadlocked); mutual exclusion with normal
  releases is publish.yaml's `publish-image-<channel>` group.
- `release-drill.yaml` (main only): tag `v0.0.0-drill.<n>` at github.sha (no
  GitHub Release; release-please 17.13.1 only matches releases/tags equal
  to the manifest version) + publish.yaml prerelease; promote.sh gives
  `0.0.0-drill.<n>` ONLY its version tag. Procedure: docs/operations.md
  "Release recovery and drills".
- `edge` is an `ordered` tag in promote.sh: it moves only forward along the
  history (current tag's OCI revision label vs candidate via
  `gh api repos/$GITHUB_REPOSITORY/compare/<cur>...<sha>` with `GH_TOKEN`
  in the promote job): behind -> skip with warning, same commit -> move,
  diverged/unreadable/API error -> fail closed. Tests use
  `test/workflow/fake-gh.sh`. Re-runs of runs from older commits execute
  THAT commit's script; the guard is first in main at 78c0fd9, so publish
  runs created for earlier commits must NOT be re-run (docs/operations.md).
- Promotion guards (tested by `test/workflow/promote_test.sh`): immutable
  `sha-<sha>`/`<version>` tags never move to a different digest (except
  `sha-<sha>` already built from the same commit by the other channel);
  `latest`/`<major>`/`<major.minor>` are never moved to a semver-older
  version (skipped with a warning for backports); prereleases (also
  detected from a SemVer suffix) get only `<version>`. Concurrency groups
  are per channel (`publish-image-<channel>`) so an edge publish cannot
  cancel a queued release.
- Integration gate: `INTEGRATION_REQUIRED=true` turns every skip into a
  failure; `test/tools/testsummary` fails when nothing executed or anything
  skipped. The Compose `init` service runs as root with only CHOWN/FOWNER,
  no network, and sets the socket/state volume roots to 1000:1000 0700.
- Renovate tracks `examples/*/.env.example` images in `image:tag@digest`
  form (config:recommended ignores `examples/` by default; `ignorePaths`
  overrides it). Runtime dependency PRs use `chore(deps)`, which
  `release-please-config.json` maps to a visible "Dependencies" section
  (patch release); Actions/CI-only bumps use `ci(deps)` and never release.
  The Mend Renovate GitHub App must be installed; config alone never runs.
- All GitHub Actions are pinned to full commit SHAs. Verify with actionlint.
- Dependency updates use **Renovate** (`renovate.json`), not Dependabot.
  minor/patch/digest/pin updates automerge (`automergeType: pr`,
  `platformAutomerge: false`: Renovate merges only when ALL checks pass;
  native auto-merge is not relied on). The 1-approval rule on main blocks
  Renovate's own merge unless the owner approves or exempts the app.
  Majors stay manual.
- The old tag-based `.github/workflows/release.yaml` was removed; do not
  reintroduce a tag-push release trigger.

## Known environment limitations (this sandbox)

- No usable Docker daemon for builds: sandbox lacks user namespaces and
  iptables/nftables permissions, so rootless dockerd and buildkit mounts
  fail (a daemon answers `docker info` but cannot extract image layers).
  Image builds, Compose, integration and E2E tests must run in CI or a
  proper host.
- Go is not on PATH: use `export PATH=$HOME/sdk/go1.27.5/bin:$HOME/go/bin:$PATH`.
- `gh` CLI is authenticated as `xmrflipflop` with repo/workflow scopes.