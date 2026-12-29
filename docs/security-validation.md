# Security validation

This document describes how to validate the security posture of a deployed
`github-runner-autoscaler` installation, and what each check does and does
not prove.

## Validation layers

### 1. Inside the runner (workflow)

`examples/workflows/security-validation.yaml` asserts, from inside a
provisioned runner:

- not running as root,
- no Docker sockets exposed (`/var/run/docker.sock`, `/run/docker.sock`,
  `/run/ci-docker/docker.sock`),
- no GitHub App credentials mounted,
- `NoNewPrivs: 1` (privilege escalation prevented),
- `CapEff: 0` and `CapBnd: 0` (no effective or bounding capabilities),
- `Seccomp: 2` (seccomp filtering enabled),
- job workspace writable,
- sudo cannot elevate,
- no controller authentication variables or Docker TLS client credentials
  present,
- no unexpected host mounts.

Validation failures do not print sensitive values.

**Passing this workflow alone is not evidence that the host cannot be
compromised.** It verifies container-level guarantees only.

### 2. On the host (infrastructure)

`examples/rootless-dind/verify.sh` inspects the deployed infrastructure and
exits non-zero when any check fails:

- Compose configuration valid, no `build:` directives.
- Controller: running, numeric non-root uid and gid, unprivileged, read-only
  filesystem, `CapDrop` ALL with empty `CapAdd`, `no-new-privileges`, no
  published ports or host networking, no host Docker socket, only the
  expected mounts (read-only socket volume, state volume, App key).
- DinD: running, no published ports, private socket volume present; the
  nested daemon is reachable, identifies as rootless and has no TCP
  listener.
- Every runner on the nested daemon: `managed=true` label, uid 1001,
  `CapDrop` ALL, empty `CapAdd`, `no-new-privileges`, unprivileged, no
  published ports; any container on the nested daemon without the
  ownership label fails.

A missing controller, DinD container or nested daemon is a failure, not a
warning. Runner checks on an idle stack are reported as `NOT EXECUTED` and
counted separately: they are neither passes nor failures. The script is
ShellCheck-clean and covered by `examples/rootless-dind/verify_test.sh`
(stubbed `docker`, run in the Security workflow).

### 3. External Docker inspection (trusted operator)

Checks that require trusted Docker inspection (not possible from inside an
unprivileged runner).

Runner containers do **not** run on the host Docker daemon. In the default
deployment (`examples/rootless-dind`) they run on the nested rootless daemon
inside the `docker` Compose service; with `examples/external-rootless-docker`
they run on the external rootless daemon. A host-level `docker ps` shows only
the controller and DinD containers, so an empty result there proves nothing.
Point every inspection at the daemon the controller uses:

```bash
# Default deployment: run from examples/rootless-dind (the Compose project).
nested() { docker compose exec -T docker docker -H unix:///run/ci-docker/docker.sock "$@"; }

# External rootless daemon: use its socket instead, for example
#   nested() { DOCKER_HOST=unix:///run/user/<uid>/docker.sock docker "$@"; }
```

The CI workflows (`integration.yaml`, `e2e.yaml`) reach the nested daemon
the same way, through a disposable client container that mounts the socket
volume read-only (`docker run --rm --user 1000:1000 -v
<project>_docker-socket:/run/ci-docker:ro --entrypoint sh <dind-image> -c
'docker -H unix:///run/ci-docker/docker.sock ...'`).

```bash
# Runner containers carry ownership labels and nothing else is touched.
nested ps -a --filter label=io.github-runner-autoscaler.managed=true

# No Docker socket inside any runner.
nested exec <runner> test ! -S /var/run/docker.sock

# Runners run as the unprivileged runner user (1001:123).
nested inspect <runner> --format '{{.Config.User}}'

# No ports published for runners.
nested inspect <runner> --format '{{.HostConfig.PortBindings}}'
```

### 4. Image provenance (consumers)

Verify release images before deployment:

```bash
# Signature (keyless, GitHub OIDC). Restricted to the trusted publishing
# workflow so a signature from any other workflow is rejected.
cosign verify \
  --certificate-oidc-issuer=https://token.actions.githubusercontent.com \
  --certificate-identity='https://github.com/xmrflipflop/github-runner-autoscaler/.github/workflows/publish.yaml@refs/heads/main' \
  ghcr.io/xmrflipflop/github-runner-autoscaler@sha256:DIGEST

# Provenance attestation.
cosign verify-attestation \
  --type https://slsa.dev/provenance/v1 \
  ghcr.io/xmrflipflop/github-runner-autoscaler@sha256:DIGEST

# Alternatively, verify the build provenance with the GitHub CLI.
gh attestation verify --owner xmrflipflop \
  oci:ghcr.io/xmrflipflop/github-runner-autoscaler@sha256:DIGEST
```

## Automated test suites

| Suite | Command | What it exercises | Where it runs | Latest successful run |
| - | - | - | - | - |
| Unit + race | `go test ./...`, `go test -race ./...` | Capacity accounting, lifecycle graph, event-loop serialisation (real `serve`/event loop goroutines with fakes), ambiguous provisioning, cleanup retries, retirement revalidation and withdrawal, continuous not-ready window, identity cleanup and its persistence, shutdown ordering, strict-limit probe parsing, API version negotiation | CI on every PR | CI on every PR and push to `main` |
| Integration | `INTEGRATION_REQUIRED=true go test -tags integration ./test/integration/...` | Real container create/label/remove, refusal to remove unmanaged containers, failed-startup cleanup, strict mode (enforced, or refused naming the resource); multi-scale-set ownership on the shared daemon (identical names and remote IDs, cross-scale-set removal refused, legacy adoption); the real controller with three scale sets and simulated GitHub (global and per-scale-set limits sampled on the daemon, restart recovery into the right scale sets, refused startup for a removed scale set owning runners) | `integration.yaml`, a matrix over both Compose stacks (`rootless-dind`, `multi-scale-set`) started from empty volumes; the multi-scale-set leg also runs `validate-config`, `preflight` and the legacy-variable rejection through the stack's hardened controller service (image built from the tested commit); release gate in `publish.yaml`. Required mode fails on any skip or when nothing executed. | 52223901637 (remediation branch, `bd12cd2`): both stacks 22 executed, 22 passed, 0 skipped (adds `TestAmbiguousIntentAndQuarantineOnRealDaemon`, `TestStateFailureBlocksProvisioningOnRealDaemon`). Previous: 52120940154 (`3e52112`): 20/20; `main` run 52188538089 failed on a test race fixed by the remediation (see below) |
| Resource limits | `resource-limits.yaml` (aggregate DinD budget; strict `-tags "integration limits"` on a host rootless daemon with delegated cgroups) | Limits enforced under load in both modes | push/PR touching limits | 51706263559 (`cc331a0`): both jobs passed |
| E2E | `go test -tags e2e ./test/e2e/...` | Real GitHub jobs on the official runner image: dispatch and completion, scale to zero, `MAX_RUNNERS` under load, cancellation, controller restart mid-job, stale runner recovery, effective in-runner security controls, unconnectable runner never ready, restart with a warm idle runner (scale-down through withdrawal), restart during registration (all in legacy environment mode); `TestMultiScaleSetLive` from a `CONFIG_FILE`: three scale sets under a global limit of 3 (limits 3/2, one with broken credentials), simultaneous dispatch, spare capacity, restart with active jobs in two scale sets, cancellation, isolated failure as degraded readiness, runner scope (labels and GitHub registration), in-runner security, return to zero and identity cleanup | `e2e.yaml` (manual `workflow_dispatch`, `require_cross_repository=true` by default) against a dedicated test installation; see the workflow header for required secrets | 52223904830 (remediation branch, `bd12cd2`): 12/12 live tests + 12 offline unit tests passed, 0 skipped, cross-repository required and executed (`TestMultiScaleSetLive`, `TestAdmissionSaturationLive`); see "Multi-scale-set remediation validation". Previous: 52183388844 (multi-scale-set branch, `b79c94d`): 11/11 live tests passed (10 legacy-mode + `TestMultiScaleSetLive` with 6/6 scenarios), 0 skipped, **cross-repository**: scale set a in `github-runner-autoscaler-e2e-test`, scale set b in `github-runner-autoscaler-e2e-test-2` (one App installation, `E2E_SECOND_GITHUB_URL`); sampled maximum 3 runners globally, 3 and 2 per scale set. Previous: 52120443748 (`a7a2f8e`), 11/11 with both scale sets in one repository. Earlier: 51932930687 (`7013bd1`, this remediation): 10/10 live tests passed, 0 skipped; the logs show surplus retirement withdrawing the identity before container removal and the fresh pre-removal check on the not-ready path; previous: 51709657101 (`b81ae2b`), 10/10 live tests passed, 0 skipped |
| Publish pipeline | `publish.yaml` via `edge.yaml`, `release-please.yaml`, `release-drill.yaml`, `release-recovery.yaml` | Build once, both platforms, Trivy per platform, Cosign signature + SPDX + provenance, verify, native amd64/arm64 run of the signed candidate, guarded promotion, anonymous pull + verify | GitHub Actions | Edge 51900425348 (`1a3e42d`): every job passed incl. `native` amd64+arm64 and `promote`. Drill 51781986106 (`78a34ce`). Recovery after `main` advanced 51784657575 (`3f9d5d4`) |
| Scripts | `bash examples/rootless-dind/verify_test.sh`, `bash test/workflow/promote_test.sh`, `bash test/workflow/qualify_test.sh`, `python3 test/workflow/publish_graph_test.py`, `python3 test/workflow/e2e_credentials_test.py`, `shellcheck` | `verify.sh` decisions; tag promotion guards (immutable tags, `latest` monotonicity, prereleases, `edge` commit ordering); release qualification gate (E2E evidence for the release source tree); promote job graph; E2E credential confinement | Security and CI workflows; publish gate | CI on every PR |

## Claims classification

Each property is classified as:

- **configured**: present in the code or example configuration;
- **tested**: exercised by an executed automated test (the column names it
  and, for live suites, the run);
- **unsupported**: deliberately rejected;
- **unverified**: implemented, but not yet exercised end to end against
  real infrastructure.

The table reflects the current state. The appendix below is a historical
log: its "not executed" and "unverified" notes describe the state at the
time of each review round and have since been superseded where this table
says so.

| Property | Status | Evidence / gap |
| - | - | - |
| `MAX_RUNNERS` bounds physical runners, including recovered unknown containers and ambiguous creations | tested (unit, race, E2E) | `TestRecoveredUnknownContainersHoldCapacity`, `TestAmbiguousCreateRecoveredThroughLabels`, `TestServeSerialisesConcurrentWork`; E2E `TestMaxConcurrency` |
| Capacity released only after confirmed container removal | tested (unit) | `TestStartFailureRetainsContainerID`, `TestCleanupRetryOnRedeliveredCompletion`, `TestDrainRetainsUnconfirmedCleanup` |
| Idle runners are retired (idle timeout, max lifetime, surplus scale-down) only after a fresh GitHub status shows them not busy and they were withdrawn from scheduling; busy or uncertain runners are preserved | tested (unit, E2E withdrawal path) | `TestRetirementPreservesBusyRunnerWithDelayedJobStarted`, `TestRetirementWithdrawalRefusedWhileJobAssigned`, `TestRetirementPreservesRunnerWhenStateUncertain`, `TestRetirementWithdrawsBeforeRemoval`, `TestRetirementWithoutStatusSourcePreserves` (each fails against the previous implementation); live withdrawal-then-removal by E2E `TestRestartWithWarmIdleRunnerScalesToZero` and `TestScaleToZero`. Residual: the assignment/deregistration race is decided by the Actions service (`docs/architecture.md`) |
| The not-ready window is continuous: a failed lookup resets it and removal needs a fresh offline/absent observation | tested (unit) | `TestAPIOutageLongerThanRegistrationTimeout`, `TestLookupFailureNeverRemoves`, `TestNotReadyRemovalRequiresFreshObservation`, `TestLookupFailureResetsNotReadyWindow` (each fails against the previous implementation); live not-ready removal by E2E `TestUnconnectableRunnerIsNeverReady` |
| Unknown runners never resolved from container age | tested (unit) | `TestReconcileNeverResolvesUnknownFromStartTime` |
| Serialised lifecycle decisions, no shared mutable tracker state | tested (unit, race) | `TestServeSerialisesConcurrentWork`, `TestGetReturnsSnapshot` |
| Continuous reconciliation of capacity and pending cleanup | tested (unit) | `TestTickRetriesProvisioningWithoutNewMessages`, `TestTickRetriesCleanupOfRunningContainer` |
| Reconcile loop stopped before shutdown state is written | tested (unit) | `TestServeJoinsEventLoopBeforeDrain` |
| Controller accepts current Docker daemons (API negotiated down) | tested (unit, live) | `TestVerifyDaemonAcceptsNewerDaemon`; the integration gate and E2E run against `docker:29.10.2-dind-rootless` |
| Fresh Compose deployment from empty volumes (init, rootless DinD) | tested (integration gate) | Every `integration.yaml` run starts from fresh volumes (per-run Compose project): 51932933378, 51709660111; init exits 0, volume roots 1000:1000 0700, DinD healthy and rootless |
| Container create/remove and ownership labels on a rootless daemon | tested (integration gate) | 51932933378: 18/18 passed, 0 skipped |
| Strict mode verifies effective cgroup enforcement | tested (unit, live) | `TestStrictProbe*`; `resource-limits.yaml` 51706263559 strict job (`TestStrictLimitsEnforcedUnderLoad` on a host rootless daemon with delegated cgroups) |
| Strict mode on nested rootless DinD without cgroup delegation | unsupported (refused at startup) | Probe names the unenforced resource |
| Per-runner limits in `aggregate` mode | unsupported (documented) | Only the outer DinD budget applies (enforced under load: 51706263559 aggregate job) |
| Runner hardening (no capabilities, `no-new-privileges`, uid 1001, unprivileged) | tested (unit, E2E) | `TestRunnerHostConfig*`; E2E `TestRunnerSecurity` (in-runner `/proc` status and security checks on the official runner image) |
| A real GitHub Actions job runs on the hardened runner container | tested (E2E) | E2E `TestDispatchAndJobCompletion`, `TestRestartDuringJob`, `TestCancellationCleanup` |
| Plaintext TCP Docker endpoints | unsupported (rejected) | `TestNewDockerClientRejectsPlaintextTCP` |
| `verify.sh` detects misconfiguration | tested (stubbed docker); unverified on a real stack | `verify_test.sh` (46 cases). Not run by any workflow against a live stack |
| Image built once, scanned per platform, signed, attested and verified before promotion | tested (live) | Edge publish 51900425348; drill 51781986106 |
| The exact signed candidate runs on native amd64 and arm64 before any consumer tag is written; a failed architecture leaves `latest` unchanged | tested (job graph, live) | `test/workflow/publish_graph_test.py`; `native` legs ran before `promote` in 51900425348 and 51781986106 |
| A stable release is promoted only with live cross-repository E2E evidence for its source tree (Markdown aside), normal and recovery path; E2E credentials confined to the dispatch-only `e2e.yaml` | tested (script, job graph) | `test/workflow/qualify_test.sh` (11 cases: tree drift, workflow drift, expired artifact, incomplete evidence, foreign runs), `publish_graph_test.py` (promote never runs unless `qualify` succeeded), `e2e_credentials_test.py`; dry run against the real API qualified `a33a7a9` from run 52223904830 and refused this branch's untested tree |
| Promotion guards (immutable tags, `latest` monotonicity, prereleases) | tested (script) | `test/workflow/promote_test.sh` (47 cases) |
| `edge` never moves back to an older commit (re-run of an older publication) | tested (script) | `test_promote_edge_rerun_of_older_publication_keeps_newer_edge`, `test_promote_edge_rebuild_of_older_commit_keeps_newer_edge`, `test_promote_edge_fails_closed_when_order_unknown` (fail against the previous unconditional `edge` move). Applies to publications from commits containing the guard; re-running a run from an older commit uses that commit's script |
| Edge and release publishes cannot race on one SHA tag | tested (script) | Separate namespaces `sha-<sha>` (release) and `sha-edge-<sha>` (edge); `test_edge_and_release_sha_tags_do_not_collide` |
| Failed release publish recoverable without rebuild/re-sign | tested (script, live drill) | `release-recovery.yaml` binds the original candidate to the release (tag -> commit, ancestry, per-platform OCI version/revision labels via `promote.sh verify-candidate`, signature/SBOM/provenance bound to the commit), runs `native`, re-promotes through the same guards. Drill 1 (2026-12-25, `78a34ce`, run 51781986106): prerelease `0.0.0-drill.1` with only its own tag; recovery with the edge digest rejected on the OCI version label (51783012353) and recovery of an untagged version rejected in prepare (51783133256), both before any write; successful recovery after `main` advanced 51784657575 |
| Second controller sharing state directory and identity refused | tested (unit, runtime) | `TestAcquireInstanceLockIsExclusive`. Scope: same host and state directory only; not distributed ownership or leader election |
| Readiness drops independently for Docker, the GitHub session and a stale event loop | tested (unit) | `TestReadinessDetails`, `TestObservedSessionRecordsPolls`, `TestReadinessIsComputed`, `TestReadyzEndpointStatus` |
| A runner is schedulable only when GitHub reports it online (identity existence is not readiness) | tested (unit, E2E) | `TestOfflineIdentityIsNotReadiness`, `TestOnlineRunnerBecomesIdle`, `TestBusyRunnerTrackedAsRunning`; E2E `TestUnconnectableRunnerIsNeverReady` |
| Unknown runners are resolved from GitHub status, never from container age, never removed while busy or while lookups fail | tested (unit, E2E) | `TestRestartWithWarmIdleRunnerScalesToZero`, `TestRestartDuringRegistration`, `TestUnknownBusyRunnerIsPreserved`, `TestUnknownWithoutStatusSourceIsRetained`; E2E `TestRestartWithWarmIdleRunnerScalesToZero`, `TestRestartDuringRegistration` |
| Abandoned runner identities are deregistered (ownership-scoped) on every confirmed container loss: failed registration, unexpected termination, external deletion, missing at startup, exited containers removed at startup or by reconciliation; pending attempts survive restarts | tested (unit, E2E) | `TestExternallyDeletedContainerDeregisters`, `TestRecoveryReleasesIdentitiesOfMissingAndExitedContainers`, `TestReconcileReleasesIdentityOfUntrackedExitedContainer`, `TestRestartResumesPendingDeregistration`, `TestDeregistrationRetriesAndOwnership`, `TestUnexpectedTerminationDeregisters`, `TestJobCompletionDoesNotDeregister`, `TestExternallyDeletedCompletedRunnerIsNotDeregistered`; E2E GitHub-side checks in `TestUnconnectableRunnerIsNeverReady`, `TestStaleRunnerRecovery`, `TestRestartWithWarmIdleRunnerScalesToZero` |
| Anonymous GHCR pull of promoted tags | tested (live, edge) | `promote` job of 51900425348 pulled both platforms and verified signatures after `docker logout`; repeated for the stable release (see `CHANGELOG.md`/release run) |
| Multi-scale-set configuration: strict YAML, inheritance with explicit zeros, rejection rules, legacy environment translation and conflicts | tested (unit, integration) | `internal/config/file_test.go` (spec example, 45 rejection cases), `config_test.go`; `validate-config` of the shipped example through the Compose controller service (52120940154) |
| Global limit and per-scale-set limits never exceeded by provisioning decisions; reservation atomic across sessions (exception: a creation completed by the daemon after its ambiguous reservation expired, see the accounting row) | tested (unit, race, integration, E2E) | `TestScheduleInvariantsRandomised` (20 000 random inputs), `TestMultiConcurrentSessionsNeverOverReserve` (three real upstream listeners, -race), `TestMultiScaleSetControllerOnRealDaemon` (daemon sampled), E2E `TestMultiScaleSetLive` sampler |
| Work-conserving round-robin; no starvation; warm pools yield to queued jobs; reduced limits never terminate running jobs | tested (unit, integration, E2E) | `TestScheduleSpecExample`, `TestScheduleNoStarvation` (fails without the probe slot), `TestScheduleRoundRobinRotates`, `TestMultiNoStarvationUnderSustainedDemand`, `TestMultiWarmPoolYieldsToQueuedJobs`, `TestMultiReducedGlobalLimitPreservesRunningJobs`; E2E spare-capacity and simultaneous-dispatch scenarios |
| Sessions advertise a share of free capacity, not the global capacity each | tested (unit) | `TestScheduleAdvertisement`, `TestMultiAdvertisementSharesFreeCapacity` (through the real listener); bounded over-advertisement documented |
| One scale set's GitHub failure leaves the others operating; degraded, not unready | tested (unit, E2E) | `TestMultiSessionFailureIsolation`, `TestMultiSessionReconnectKeepsReservations`, `TestMultiGitHubTimeoutDoesNotStallOthers`; E2E broken-credentials scale set |
| Cross-scale-set ownership: listing, removal, adoption and deregistration scoped to the owning scale set | tested (unit, integration) | `TestScaleSetOwnershipIsolation`, `TestMultiCrossScaleSetDeregistrationUsesOwnClient`, `TestMultiScaleSetDockerOwnership` |
| Removed or re-identified scale sets owning runners refuse startup; 1.x state migrated without loss | tested (unit, integration) | `TestMultiStartupRefusesRemovedScaleSetWithRunners`, `TestMultiIdentityChangeNeverTransfersOwnership`, `TestMultiResolveRefusesReplacedRemoteScaleSet`, `TestMultiLegacyMigration`, `TestMigrateVersion1`; integration refused-startup check |
| Multi-scale-set Compose hardening identical to the canonical stack | tested (script, integration) | `test/compose/hardening_test.py` (CI); fresh deployment of the multi-scale-set stack in 52120940154 |
| Cross-repository operation against real GitHub (two repositories, one App installation) | tested (E2E) | 52183388844: `TestMultiScaleSetLive` with scale sets in two private test repositories: simultaneous dispatch, shared global limit, restart with active jobs in both repositories, cancellation, runner scope checked against each repository's scale set, identity cleanup |
| Global physical accounting from one shared inventory; untracked and quarantined containers counted once; ambiguous creations held (also across restarts) for a bounded window (4 min + 2 inventories); a container appearing after the release is adopted, counted once, reported (`scale_set_late_creations_total`) and retired, exceeding the limit meanwhile (documented residual risk); failed inventory blocks provisioning | tested (unit, integration) | `TestLateContainerAfterReservationExpiry`, `TestDelayedCreationAfterTimeoutNeverOverProvisions`, `TestContainerAppearingBetweenReconciliationAndAccountingIsCounted`, `TestOwnedContainerWithoutTrackerRecordIsCounted`, `TestUntrackedContainerCountedOnce`, `TestAmbiguousCreationSurvivesRestart`, `TestInventoryFailureBlocksProvisioning`, `TestDefiniteCreateRejectionReleasesAtOnce`; real daemon `TestAmbiguousIntentAndQuarantineOnRealDaemon` (52223901637) |
| Globally bounded job admission: one probe budget, outstanding polls committed, offers beyond the allowance declined; admission atomic with concurrent poll creation (admission coordinator), standing advertisements committed against warm pools | tested (unit, race, E2E) | `TestAdmissionPassIsAtomicWithPollCreation` (pass paused after its snapshot, poll started with the previous advertisement; strict and bounded-probe mode; fails without the coordinator), `TestScheduleStandingAdvertisementBlocksOtherWarmPools`, `TestScheduleInvariantsRandomised` (50 000 inputs incl. polls/probes/blocked/standing advertisements), `TestAdmissionTenScaleSetsFourSlots`, `TestAdmissionFiftyScaleSetsTwoSlots`, `TestAdmissionOutstandingPollsHoldCapacity`, `TestAdmissionProbeRotation`, `TestPollCarriesFreshAdmissionDecision`, `TestDeliveredPollStaysCommittedUntilProcessed`, `TestOffersBeyondAllowanceAreDeclined`; live `TestAdmissionSaturationLive` (52223904830). Bound relies on GitHub honouring `X-ScaleSetMaxCapacity` |
| Strict ownership: incomplete/conflicting labels quarantined or refused, unverified containers never removed, cross-scale-set removal/deregistration refused | tested (unit, integration) | `TestClassifyRequiresCompleteIdentity`, `TestLegacyAdoptionValidation`, `TestRemoveRequiresVerifiedOwnership`, `TestStartupRefusesIncompleteOwnership`, `TestUnverifiedContainersAreNotRemovedUntilResolved`, `TestRuntimeQuarantineRetainsCapacity`, `TestQuarantinedScaleSetAdmitsNothing`; real daemon quarantine (52223901637) |
| Stale demand never used after a session ends or is replaced | tested (unit) | `TestStaleDemandAfterReconnect`, `TestStaleDemandNeverRetires`, `TestEndedSessionDemandInvalidatedAtOnce`, `TestSupersededSessionNeitherUpdatesDemandNorAcquires` |
| State write failure: provisioning blocked, classified-safe cleanup proceeds, automatic recovery | tested (unit, integration) | `TestProvisioningFailsClosedWithoutDurableIntent`, `TestStateWriteFailureBeforeDockerCleanup`, `TestStateWriteFailureBeforeDeregistration`, `TestCrashAfterExternalCleanupRecovers`; real daemon `TestStateFailureBlocksProvisioningOnRealDaemon` (52223901637) |
| Replaced remote scale set re-resolved; fails closed while old runners remain; drains and adopts | tested (unit) | `TestRemoteScaleSetReplacement`, `TestReplacedRemoteAfterRestartDrains`, `TestVerifyResult`. Not exercised live (deleting the scale set mid-run) |
| One slow scale set does not monopolise the event loop | tested (unit) | `TestSlowScaleSetDoesNotMonopoliseEventLoop` (per-pass GitHub budget; latency metrics recorded) |
| Per-scale-set runner network isolation | unsupported (documented) | Runners of all scale sets share the daemon's default bridge network (`docs/multi-scale-set.md`) |
| Renovate tracks example image tags and digests | configured, validated | `renovate-config-validator --strict` and a local extract dry run; requires the Mend Renovate App to be installed |

### Remaining limitations

The two preconditions this document previously set before production use
are met: the release gate validates a fresh Compose deployment from empty
volumes (`integration.yaml`, required mode), and real GitHub Actions jobs
have run on the hardened runner container (E2E). What remains:

- The assignment-versus-deregistration race during idle retirement is
  decided server-side by the Actions service; the controller cannot verify
  its atomicity (see `docs/architecture.md`, "Residual remote assignment
  race").
- `verify.sh` has only been exercised against a stubbed `docker`.
- The edge ordering guard protects publications from commits that contain
  it; re-running a workflow run created from an older commit executes that
  commit's `promote.sh`.
- Strict per-runner limits require a host rootless daemon with delegated
  cgroup controllers; the default nested DinD deployment supports only the
  aggregate budget.
- `controller.lock` is not distributed ownership: run exactly one
  controller per scale set.
- Multiple scale sets share one daemon, its resource budget, its default
  bridge network and the host kernel (not hostile-tenant isolation).
- A container creation the daemon completes after its ambiguous reservation
  expired (4 minutes + two inventories) exceeds the runner limit until that
  container is retired; it is adopted, counted, reported
  (`scale_set_late_creations_total`) and pauses provisioning meanwhile. The
  limit is therefore enforced at every decision, not unconditionally.
- Job admission beyond free capacity relies on GitHub honouring
  `X-ScaleSetMaxCapacity`; the controller can decline offers but cannot
  prevent assignment.
- The `e2e` environment holding the E2E credentials accepts deployments from
  `main` and release tags (`v*`) only and requires a reviewer. With a single maintainer the reviewer
  is the dispatcher (self-review allowed), so the gate prevents feature-branch
  and unattended use, not a compromised maintainer account (see
  `docs/operations.md`, "Securing the `e2e` environment").
- Event-loop GitHub and Docker calls stay synchronous (bounded by budgets);
  asynchronous workers are deferred to pilot measurements.

## Ephemeral state validation

`examples/workflows/ephemeral-state-test.yaml` proves runners are ephemeral:
job 1 writes uniquely-named markers; job 2 (a different runner, because each
runner handles exactly one job) confirms the markers are absent. Complement
with external verification that container IDs differ and previous runner
containers were removed (`nested` as defined in "External Docker
inspection"):

```bash
nested ps -a --filter label=io.github-runner-autoscaler.managed=true
# expect no containers after both jobs complete
```

## Concurrency validation

`examples/workflows/concurrency-test.yaml` dispatches more jobs than
`MAX_RUNNERS`. Externally verify during the run:

```bash
# Never exceeds MAX_RUNNERS (-q: no header line in the count):
nested ps -q --filter label=io.github-runner-autoscaler.managed=true | wc -l

# Returns to zero afterwards (MIN_IDLE_RUNNERS=0):
nested ps -a --filter label=io.github-runner-autoscaler.managed=true
```

## Cancellation validation

`examples/workflows/cancellation-test.yaml` provides a cancellable
long-running job. Cancel it, then verify:

- cancellation is recognised (job shows cancelled),
- the runner is eventually removed,
- capacity is released,
- subsequent jobs execute normally,
- no abandoned registration remains beyond the documented cleanup window
  (`RUNNER_IDLE_TIMEOUT` / `RUNNER_REGISTRATION_TIMEOUT`).

## What validation cannot prove

- That the host kernel is immune to compromise.
- That the privileged DinD container cannot escape (residual risk).
- That outbound network restrictions exist (these are external controls;
  see docs/threat-model.md).
- That job credentials cannot be abused by the job that owns them.

Use validation as evidence of the controls described in the threat model,
not as a substitute for isolation boundaries where stronger guarantees are
required.
## Multi-scale-set remediation validation (pre-v1.1.0)

Current results for the remediation of the multi-scale-set review
(reviewed baseline `3230083`, remediation head `bd12cd2`, PR #14). Historical
evidence stays in the appendix.

**Regression tests against the reviewed baseline.** Baseline-compatible
equivalents of the targeted regression tests (only APIs present at
`3230083`) were run in a worktree of the baseline and against the
remediation. All seven FAIL on the baseline and PASS with the remediation:

| Test | Baseline `3230083` result |
| - | - |
| delayed creation after a timeout | 2 containers existed under `global.max_runners: 1` |
| container visible only to the daemon-wide listing | repo-b provisioned into the only slot held by repo-a's container |
| ambiguous creation across a restart | physical 0 after restart (intent dropped) |
| inventory failure before a scheduling pass | 2 runners provisioned while the Docker listing failed |
| stale demand after reconnect | 2 runners provisioned from the previous session's statistics |
| 50 scale sets sharing 2 slots, saturated | 52 advertised (one probe per scale set), bound is 3 |
| matching local ID, missing scope and remote ID labels | container accepted as owned |

Five further defects found by an independent review of the remediation
(untracked containers counted twice, a replaced remote identity wedging after
a restart, quarantined scale sets still admitting jobs, a delivered poll's
commitment released before processing, stale demand right after a session
ended) were fixed; each fix has a test shown to fail without it.

**Live E2E, warm-pool regression found and fixed.** E2E runs 52194459846
(`b4c28f7`) and 52195988228 (`96dbfc5`) passed 23 of 24 tests and failed
`TestStaleRunnerRecovery`: a scale set's own outstanding poll commitment
blocked its own warm-pool runner (desired 1, physical 0, no replacement for
8 minutes). Fixed in `bd12cd2` (`TestScheduleOwnPollDoesNotBlockOwnWarmPool`,
`TestWarmPoolReplacedWhileSessionPolls`, both failing without the fix).

**Final runs on `bd12cd2`:**

| Suite | Run | Result |
| - | - | - |
| CI (unit, race, lint, workflow and Compose tests) | 52223910499 | passed |
| Security (govulncheck, scanners) | 52223910463 | passed |
| Resource limits | 52223910653 | passed |
| Integration, both Compose stacks from fresh volumes | 52223901637 | rootless-dind 22/22, multi-scale-set 22/22, 0 skipped |
| Live E2E, cross-repository required | 52223904830 | 12/12 live + 12/12 offline, 0 skipped |

Cross-repository execution (52223904830): `TestMultiScaleSetLive` ran 3
successful runs in `github-runner-autoscaler-e2e-test` and 3 in
`github-runner-autoscaler-e2e-test-2`; `TestAdmissionSaturationLive` ran 4
and 2.

Admission under sustained saturation (`TestAdmissionSaturationLive`,
global limit 2, both scale sets limit 2, `max_probe_slots` 1; two 180 s jobs
in repository A, then two jobs each in A and B while saturated), identical
in shape across all three live runs:

| Measurement | 52223904830 |
| - | - |
| Maximum runner containers on the daemon (sampled every 2 s) | 2 (A 2, B 1) |
| Maximum physical runners (metrics) | 2 |
| Maximum sum of advertised capacity | 3 (2 runners + 1 probe) |
| Maximum assigned-but-unserved jobs (`TotalAssignedJobs` minus serving runners; recorded under the earlier, inaccurate label "acquired-but-unserved") | 1 (beyond free capacity: 1 = the probe budget) |
| Maximum probe slots advertised at once | 1 |
| Maximum admission commitments / excess | 2 / 0 |
| Maximum outstanding poll capacity | 3 |
| Inventory invalid samples | 0 |
| Assignment cancellations (requeues) | 0 |
| Waiting time A (job created -> started) | 3 s, 3 s, 2 m 48 s, 3 m 19 s |
| Waiting time B | 2 m 56 s, 3 m 26 s |
| Eventual execution | all 6 runs succeeded |

Integration real-daemon results (52223901637, both stacks): an unresolved
provisioning intent was held across a restart with global limit 1 (no
container provisioned), its late container was re-attached to the
reservation, a container without a scope label was quarantined (counted:
physical 2 over limit 1, not removed, not adopted, `scheduler` readiness
false), and provisioning stayed blocked while the state directory was
unwritable and resumed automatically.

### Final remediation (admission atomicity, late creations, qualification)

Branch `fix/admission-atomicity-final-remediation` at `d3bdb3d`:

| Suite | Run | Result |
| - | - | - |
| CI (unit, race, lint, workflow tests incl. `qualify_test.sh`, `e2e_credentials_test.py`) | 52232995916 | passed |
| Security | 52232995912 | passed |
| Resource limits | 52233066585 | passed |
| Integration, both Compose stacks from fresh volumes, required mode | 52233060465 | rootless-dind 22/22, multi-scale-set 22/22, 0 skipped |
| Live E2E, cross-repository required | 52233063495 | 48 passed, 0 failed, 0 skipped |

Regression tests: `TestAdmissionPassIsAtomicWithPollCreation` (strict and
bounded-probe mode, `-race`; without the admission coordinator it admitted 2
jobs for 1 slot and 3 for 1 slot + 1 probe),
`TestScheduleStandingAdvertisementBlocksOtherWarmPools`,
`TestLateContainerAfterReservationExpiry`.

Cross-repository execution (52233063495): `TestMultiScaleSetLive` 3
successful runs in `github-runner-autoscaler-e2e-test` and 3 in
`github-runner-autoscaler-e2e-test-2`; `TestAdmissionSaturationLive` 4 and 2.

Admission under sustained saturation (same scenario as above). What is
measured: runner containers on the daemon (sampled every 2 s) and the
controller's own scheduler view sampled every 500 ms; "assigned-but-unserved"
is `TotalAssignedJobs` minus runners that exist or are being created (GitHub
counts a job as assigned before it is acquired, so it is not an acquisition
count).

| Measurement | 52233063495 |
| - | - |
| Maximum runner containers on the daemon | 2 (A 2, B 1) |
| Maximum physical runners (metrics) | 2 |
| Maximum sum of advertised capacity | 3 (2 runners + 1 probe) |
| Maximum assigned-but-unserved jobs | 1 (beyond free capacity: 1 = the probe budget) |
| Maximum probe slots advertised at once | 1 |
| Maximum admission commitments / excess | 2 / 0 |
| Maximum outstanding poll capacity | 3 |
| Inventory invalid samples | 0 |
| Cancelled assignments (requeues) | 0 |
| Waiting time A (created -> started) | 3 s, 4 s, 2 m 50 s, 3 m 12 s |
| Waiting time B | 2 m 56 s, 3 m 25 s |
| Eventual execution | all 6 runs succeeded |

Failure-isolation measurement: unit test only (see
`docs/architecture.md`, "Failure isolation"); no live latency measurement was
taken. Not executed live: remote scale set deletion during a run, Docker
inventory outage, state directory loss in a live E2E run (covered by unit and
integration tests).

### v1.1.0 release

Failed E2E run 52314221031 (main `391f60b`) was caused by the E2E credentials,
not by the controller. The `e2e` environment's App secrets were replaced on
2026-12-28 at 13:31 UTC, and the new installation did not cover the test
repository. Every scale set registration therefore got HTTP 404 from
`POST /repos/<owner>/github-runner-autoscaler-e2e-test/actions/runners/registration-token`.
Eight tests each failed after the 15-minute readiness wait, and
`TestUnconnectableRunnerIsNeverReady` was killed by the 120-minute
`go test` timeout. PR #22 (`11fdb51`) adds a GitHub access preflight to the
harness: an HTTP 404 or 401 now fails each test immediately with a
diagnosis instead of a 15-minute wait. Its regression test is
`TestUnitAccessPreflightFailsFastOnDefinitiveAnswer`. The installation was
then fixed to cover both test repositories.

| Step | Run / evidence | Result |
| - | - | - |
| CI / Security, main `836df24` | 52464816049 / 52464816083 | passed |
| Live E2E, cross-repository required, main `836df24` | 52464894096 | 52 passed, 0 failed, 0 skipped |
| Release PR #13 CI / Security (`feeb87c`, approved `action_required` runs) | 52464923231 / 52464923253 | passed |
| Release Please + publish (qualification, both integration stacks, build, Trivy, sign, verify, native amd64/arm64, promote) | 52469507813 | passed |

Cross-repository execution (52464894096): `TestMultiScaleSetLive` ran 3 runs in
each repository; `TestAdmissionSaturationLive` ran 4 and 2. Saturation:
maximum 2 runner containers, 3 advertised (2 + 1 probe), 1
assigned-but-unserved job, 0 excess commitments, 0 invalid inventory samples,
0 cancelled assignments; all 6 runs succeeded.

Published image (verified anonymously after promotion):
`ghcr.io/xmrflipflop/github-runner-autoscaler@sha256:f38da0e279f1609aef667a3afda01a4637ccbf0b6bd73a53f9cf715c92baccfd`.
The tags `1.1.0`, `1.1`, `1`, `latest` and
`sha-b16f05399ff086bddcb4be987c496c40c7bee550` all resolve to this digest.
The index contains exactly linux/amd64 and linux/arm64. Both images carry the
OCI labels version `1.1.0` and revision `b16f053`, and run as user 65532.
Verification covered:

- the cosign signature and SPDX attestation, bound to `publish.yaml@refs/heads/main` and workflow SHA `b16f053`;
- the SLSA v1 build provenance (`release-please.yaml`, source commit `b16f053`).

The examples pin this digest in a hidden `docs(examples)` commit, which
does not trigger another release.

## Appendix: historical review evidence log (second and third rounds)

**Historical record.** This log is kept as it was written during the
second and third review rounds (December 2026). Entries such as "not
executed", "not yet run" or "unverified" describe the state at that time;
many were later executed and are now reported in the current claims table
above, which takes precedence.

For each review item: the fix, the regression test and why it fails against
the previous implementation, the execution result, and what remained
unverified at the time. "Old" results were obtained by running equivalent
tests against the previous commit (`820b042`).

| # | Fix | Regression test (old result) | Execution result | Remaining limitations |
| - | - | - | - | - |
| 1 | Compose `init` runs as root with only CHOWN/FOWNER, no network, read-only; sets socket/state volume roots to 1000:1000 0700; no `0777` | `integration.yaml` release gate asserts init exits 0, DinD healthy, ownership/modes and rootless daemon from empty volumes (old init ran as uid 1000 and could not chmod root-owned volumes) | Workflow passes actionlint; compose config validates | Not executed; needs a Docker host. Ubuntu 23.10+ runners need `kernel.apparmor_restrict_unprivileged_userns=0` (set by the job) |
| 2 | Probe ordering pull→create→start→wait→exit 0, remove deferred last; errors name the failed stage; AppArmor only when the message matches | `test/integration/probe` `TestRunOrdering` etc. (old ordering: all 6 cases fail with remove before start) | Pass | — |
| 3 | `INTEGRATION_REQUIRED=true` turns skips into failures; `test/tools/testsummary` reports counts and fails on zero executed or any skip; gate runs against the DinD Compose stack | Required mode with no daemon: 6 tests fail with the cause (old: silently skipped) | Verified locally without a daemon | Gate itself not yet executed |
| 4 | `MAX_RUNNERS` bounds `Tracker.Physical()` | `TestRecoveredUnknownContainersHoldCapacity` (old: "2 runners were created" with two unknown containers at MAX_RUNNERS=2) | Pass | — |
| 5 | Removed unknown→idle inference from start time | `TestReconcileNeverResolvesUnknownFromStartTime` (old: "phase = idle") | Pass | Unknown idle runners stay until GitHub assigns them a job or they exit |
| 6 | Single event loop; tracker returns copies | `TestServeSerialisesConcurrentWork` under `-race` (old concurrent Scale + reconcile: 6 data races, read of `ContainerID` at `reconcileDocker` vs write in `scaleTo`) | Pass with `-race -count=3` | — |
| 7 | Tick reconciles capacity, retries all cleaning records with bounded backoff, loop joined before drain; removal failures no longer returned from `Scale` (which stops the scaleset listener) | `TestTickRetriesProvisioningWithoutNewMessages`, `TestTickRetriesCleanupOfRunningContainer` (old: running cleaning container never retried), `TestServeJoinsEventLoopBeforeDrain`, `TestCleanupRetryOnRedeliveredCompletion` (old: error returned from Scale) | Pass | — |
| 8 | `CreateRunner` returns the ID on start failure; known IDs removed with confirmation; ID-less failures hold capacity until labels resolve them; drain keeps unconfirmed cleanups | `TestStartFailureRetainsContainerID`, `TestCreateRunnerStartFailureReturnsContainerID`, `TestAmbiguousCreateRecoveredThroughLabels`, `TestDrainRetainsUnconfirmedCleanup` (old drain: "unconfirmed cleanup dropped") | Pass | — |
| 9 | Push once to a unique candidate tag, assert platforms, Trivy per platform digest, sign, SPDX + provenance attestations, verify, promote the same digest | Workflow structure; guard tests | actionlint clean | Workflow not yet executed |
| 10 | Consumer tags created only by the final `promote` job via `.github/scripts/promote.sh` | `promote_test.sh` `promote_conflict_writes_nothing` | 34/34 pass; 5 fail with guards disabled | Not yet executed in CI |
| 11 | `COMMIT_SHA` resolved once; immutable-tag and `latest` monotonicity guards; prerelease handling; anonymous pull + verify | `promote_test.sh` (immutable digest conflict, semver-older latest, prerelease tags) | Pass | Anonymous pull requires a public package |
| 12 | Renovate custom managers for `.env.example` images (`tag@digest`), `examples/` un-ignored, `chore(deps)` → patch via Release Please changelog section | `renovate-config-validator --strict` (old config: invalid `matchManagers: ["docker"]`); local extract dry run lists runner, DinD and controller images and Dockerfile ARG images | Pass | Mend Renovate App must be installed; PR titles not observed |
| 13 | Strict probe reads effective cgroup limits inside a probe container; image ensured first | `TestStrictProbeDetectsUnenforcedLimits` (each resource), `TestStrictProbePullsMissingImage`; integration `TestStrictModeResourceLimits` (old: HostConfig echo accepted) | Unit pass | Not yet run on a real daemon |
| 14 | Real E2E suite (7 tests) and opt-in `e2e.yaml`; no unconditional skips | Offline `TestUnit*` helpers; live tests fail on missing prerequisites once opted in | Offline tests pass | Never executed against GitHub; requires a dedicated test installation |
| 15 | `verify.sh` rewritten, ShellCheck-clean, stubbed test harness, ShellCheck in CI | `verify_test.sh` (old script: exited after two lines on any stack; with `-e` removed it passed a stack with a root controller, host socket and non-rootless daemon) | 46/46 pass | Not yet run against a real stack |
| — | API version check uses the negotiated version | `TestVerifyDaemonAcceptsNewerDaemon`; real Docker 29.9.1 daemon (old: "negotiated Docker API version \"1.56\" is outside the supported range") | Pass | Found while implementing; outside the original review |
| — | Runner HostConfig uses an empty (private) PID mode; the daemon rejects `PidMode: "private"` with "invalid PID mode" | `TestRunnerHostConfig*` now checks the SDK's `PidMode.Valid()`/`IsPrivate()` (old: `got pid="private"`) | Unit pass; found by the first real `integration.yaml` run (51592140430): `TestContainerCreationAndRemoval`, `TestManagedContainersAreLabelled`, `TestFailedStartupCleanup` failed with "invalid PID mode: private" | Integration re-run 51598003030: 18/18 passed, 0 skipped |
| 16 | Persisted idle runners recover as unknown unless authoritative GitHub information confirms them | `TestPersistedIdleRecoversAsUnknown` (old: a recent persisted idle record was retained as idle) | Pass | Unknown runners are never timer-removed; only job events or a confirmed exit resolve them |
| 17 | Registration tracking: a started container is not proof of GitHub registration; runners stay provisioning until a `GetRunnerByName` lookup or a job event confirms them and are reaped at `RUNNER_REGISTRATION_TIMEOUT` otherwise | `TestProvisionedRunnerWaitsForRegistrationConfirmation`, `TestRegistrationConfirmationTransitionsToIdle`, `TestUnregisteredRunnerReapedAtTimeout`, `TestConfirmedRunnerIsNeverRegistrationReaped`, `TestJobStartedConfirmsRegistration` (old: container start moved the runner to idle immediately) | Pass | The lookup is best-effort and throttled per runner (15s); GitHub API outages delay confirmation but never block capacity accounting |
| 18 | Bounded recovery for exited containers whose completion event is missing: the exit is timestamped once and the runner is cleaned up after a 2-minute grace | `TestReconcileDockerBoundedExitRecovery`, `TestReconcileDockerPreservesRunningRunner` (old: the runner was deferred forever) | Pass | A completion event arriving after the grace finds the record gone (logged as untracked, idempotent) |
| 19 | Edge and release publishes use separate SHA tag namespaces (`sha-edge-<sha>` vs `sha-<sha>`) so they cannot race on one tag | `test_edge_and_release_sha_tags_do_not_collide`, `test_promote_edge_moves_edge_and_adds_sha` (old: both channels wrote `sha-<sha>`) | 35/35 pass | — |
| 20 | Release recovery: `release-recovery.yaml` re-verifies the original signed candidate digest and re-promotes it; no rebuild, no re-sign, immutable tags never overwritten | `verify_recovered` job fails closed when signature/SBOM/provenance are missing; promotion uses the same guarded `promote.sh` path | actionlint clean; not yet executed against a failed publish | Requires the candidate to still exist in the registry |
| 21 | Dynamic readiness: `/readyz` drops to 503 when the Docker dependency or reconciliation becomes unhealthy and recovers automatically | `TestReadinessIsComputed`, `TestReadyzEndpointStatus`, `TestReconciliationHealth` (old: `MarkReady` was a one-way latch; readiness never dropped) | Pass | Readiness lags dependency failures by at most one health tick (2s) plus the staleness bound (3 reconcile intervals) |
| 22 | Second controller sharing the state directory and ownership identity is refused (flock on `controller.lock`, fail closed) | `TestAcquireInstanceLockIsExclusive`, `TestAcquireInstanceLockEphemeralIsNoop` | Pass | Lock is advisory within one host; across hosts the ownership labels still guard container deletion |
| 23 | Registration confirmation used identity existence (`GetRunnerByName`); a JIT identity exists offline before the runner connects (verified live) | `TestOfflineIdentityIsNotReadiness` (old: an existing identity moved the runner to idle); E2E `TestUnconnectableRunnerIsNeverReady` | Pass | Readiness from the REST runners API (online/busy); lookup failures never remove |
| 24 | Unknown runners consumed capacity indefinitely without an idle-resolution path | `TestRestartWithWarmIdleRunnerScalesToZero`, `TestRestartDuringRegistration` (old: unknown stayed unknown and was never retired); E2E equivalents | Pass | Resolved from GitHub status; not connected beyond `RUNNER_REGISTRATION_TIMEOUT` -> removed |
| 25 | Abandoned GitHub runner identities were left registered after container removal | `TestUnexpectedTerminationDeregisters`, `TestNotConnectedRunnerRemovedAndDeregistered`; E2E identity-gone checks | Pass | Only identities in this scale set; completed runners deregister themselves |
| 26 | Readiness conflated Docker, GitHub session and loop health | `TestReadinessDetails`, `TestObservedSessionRecordsPolls` | Pass | Three independent `/readyz` details |
| 27 | Native architecture checks ran after promotion; recovery could not run after `main` advanced and deadlocked on a duplicated concurrency group; recovered candidates were not bound to the release | `test/workflow/publish_graph_test.py` (fails on the old `publish.yaml`), `promote_test.sh` `test_verify_candidate_*` | Pass (static/script, live) | Live: edge publish 51781904297 ran `native` (amd64+arm64) on the signed candidate before `promote`; drill recovery runs 51783012353 (edge candidate rejected) and 51783133256 (untagged version rejected) |
