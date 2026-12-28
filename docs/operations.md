# Operations

## Day-2 commands

```bash
# Status and logs.
docker compose ps
docker compose logs -f controller

# Validate configuration without starting anything.
docker compose run --rm controller validate-config

# Runtime preflight (Docker connectivity, rootless mode, runner image).
docker compose run --rm controller preflight

# Version.
docker compose run --rm controller --version
```

## Health endpoints

The controller serves (on `HEALTH_ADDR`, default `127.0.0.1:8080` inside
the controller's network namespace):

- `GET /healthz` — liveness. Always 200 while the process runs.
- `GET /readyz` — readiness. 503 until the controller completes its startup
  sequence (valid configuration, Docker availability, runner image
  verification, ownership checks and restart reconciliation of every scale
  set) AND at least one scale set has resolved its remote scale set and
  established its message session. Readiness is never reported merely
  because the process started.

Readiness is **dynamic**, not a one-way latch: it is re-evaluated every two
seconds and is the startup gate AND independent signals, each shown in the
response `details` map and each recovering automatically:

| Detail | Ready when |
| - | - |
| `docker` | The latest Docker operation succeeded. It drops when Docker reconciliation fails and recovers on the next successful Docker operation (reconciliation, runner creation or removal), independent of GitHub message handling. The daemon is shared by all scale sets. |
| `event_loop` | The single decision loop completed an iteration within three reconcile intervals (it ticks every 30s), i.e. it is not wedged. |
| `state` | The latest persistent state write succeeded. |
| `scheduler` | Global capacity accounting is complete (no managed container belongs to an unknown scale set) and the latest scheduling pass could persist its provisioning intents. |
| `scale_sets` | At least one scale set is healthy: its remote scale set is resolved and its message session polled successfully within the last 3 minutes. |
| `github_session` | Legacy environment mode only (the 1.x name): identical to `scale_sets`. |

The response also lists every scale set under `scale_sets` with
`scale_set_resolved`, `github_session` and the last `error`, and sets
`degraded: true` when any scale set is unhealthy. A degraded controller is
still ready: healthy scale sets keep operating, and one unavailable
repository never makes the controller unready or causes restarts. Each
scale set's session reconnects independently with bounded exponential
backoff and jitter.

An idle scale set is **not** unhealthy: readiness does not depend on job
availability.

To probe from the host without publishing the port:

```bash
docker compose exec controller /github-runner-autoscaler 2>/dev/null || true
# Or from a debug container on the same network:
docker run --rm --network <project>_default curlimages/curl:latest \
  http://controller:8080/readyz
```

## Metrics

When `METRICS_ADDR` is set, Prometheus-format metrics are served at `/metrics`
on that address. Namespace: `github_runner_autoscaler_`. Metrics cover
desired/idle/running/provisioning runner counts (totals), failed starts,
completed jobs, provision latency, reconciliation/API failures and last
successful reconciliation, plus global capacity and scheduler metrics and
per-scale-set metrics labelled `scale_set="<id>"` (see
[multi-scale-set.md](multi-scale-set.md#observability)). Labels are limited
to configured scale set IDs and fixed enumerations; metrics never contain
secrets and never use runner names or job IDs as labels. The endpoint is not
published by default.

## Scale sets

Adding, draining, removing and re-identifying scale sets, and migrating from
the environment configuration, are described in
[multi-scale-set.md](multi-scale-set.md#adding-draining-and-removing-scale-sets).
Every log entry of a scale set carries `scale_set=<id>`.

## Runner diagnostics

Runner container logs are available until the container is removed. The
runner containers live on the nested rootless daemon (default deployment),
not on the host daemon:

```bash
# From examples/rootless-dind:
docker compose exec -T docker docker -H unix:///run/ci-docker/docker.sock logs <container-id>
```

Because runners are removed after each job, capture diagnostics **before**
removal if needed (e.g. `docker compose logs` immediately after a failed
job, or configure a logging driver on the nested daemon). The controller
does not retain runner logs itself; document your retention policy
accordingly.

## Capacity and scale-to-zero

With `MIN_IDLE_RUNNERS=0` (default) the scale set converges to zero runner
containers when idle. Verify:

```bash
# From examples/rootless-dind (runners live on the nested daemon):
docker compose exec -T docker docker -H unix:///run/ci-docker/docker.sock \
  ps -q --filter label=io.github-runner-autoscaler.managed=true
# expect: no output when idle
```

A host-level `docker ps` never shows runner containers in this deployment.
With an external rootless daemon, run the same `ps` against that daemon's
socket.

## Drain

There is no separate administrative drain command; graceful shutdown
(`SIGTERM`) performs the drain:

- stops the reconciliation loop and waits for it to exit,
- stops initiating new provisioning,
- preserves running, idle and unknown-state runners (GitHub may assign a job
  to an idle runner at any moment; deleting it could kill that job),
- retries pending cleanups within `SHUTDOWN_TIMEOUT`; cleanups whose removal
  is not confirmed stay persisted and resume on the next start,
- persists state and closes the message session,
- never deletes the scale set.

The controller logs `drain complete` with the number of runners remaining
before exiting. An external "drain complete" claim is only valid after
observing that log line.

## Reconciliation after failures

| Failure | Behaviour |
| - | - |
| Container start failure | Container ID retained; runner moved to cleaning and removed; capacity held until removal is confirmed; provisioning retried with backoff |
| Container creation failure / lost API response / timeout | Capacity held (also across a restart); reconcile re-attaches the container by its runner-name label (tracked as unknown), or releases the reservation only after 4 minutes AND two consecutive complete inventories without it. A definitive daemon rejection (invalid request, missing image) releases at once |
| Docker inventory fails | Nothing reconciled or inferred; running runners preserved; provisioning and new admission blocked (`docker`, `scheduler` readiness false); resumes after the next successful inventory |
| State directory unwritable | Provisioning blocked (no durable intent); confirmed-safe cleanup proceeds; `state` readiness false; resumes automatically after the next successful write |
| Remote scale set deleted or recreated while running | After the session fails, GitHub is asked whether the scale set still exists; a definitive "absent" makes the scale set unhealthy (no provisioning), keeps its runners counted and re-resolves it; a replacement is adopted only once the old runners and pending deregistrations drained (fails closed meanwhile). Transient GitHub errors change nothing |
| Session reconnect | Cached demand invalidated; no provisioning or retirement for that scale set until the new session's initial statistics were processed |
| JIT configuration failure | No container exists; runner marked failed; capacity reconciliation retries from the last statistics on every tick (30s) with backoff |
| Runner never connects (failed registration, expired JIT configuration) | GitHub reports the identity offline or absent; the runner is never idle; after `RUNNER_REGISTRATION_TIMEOUT` of continuous authoritative not-connected reports, re-confirmed by a fresh lookup, the identity is deregistered and the container removed. Lookup failures restart the window and never remove. |
| Unknown runner after a restart | Resolved from GitHub's runner status: online+idle -> idle (then normal scale-down/timers), busy -> running (preserved), not connected beyond the timeout -> removed and deregistered |
| Unexpected runner exit | Detected on reconcile; container removed; capacity reclaimed after confirmed removal; runner identity deregistered from GitHub |
| Idle runner reaches idle timeout / max lifetime / is surplus while a job is being assigned (JobStarted delayed) | Fresh GitHub status first: busy -> tracked as running and preserved; lookup failure -> preserved and retried. Otherwise the identity is deregistered before the container is touched; GitHub refusing (job assigned or running) -> preserved as running |
| Runner container deleted outside the controller, or missing/exited at startup | Record released; identity deregistered (ownership-scoped); pending deregistrations are persisted and resumed after a restart |
| Removal failure | Runner stays in cleaning (holding capacity); retried every tick with bounded per-runner backoff, also when the container is still running |
| Daemon restart | Healthy running containers preserved; stale containers removed; autoscaling resumes |
| Controller restart | State recovered from Docker ownership labels + persisted state; active jobs preserved |
| GitHub network failure | Listener retries with bounded exponential backoff and jitter, respecting rate-limit instructions |
| Token expiry | SDK refreshes admin tokens; sessions refresh automatically |
| API rate limiting | SDK retry configuration honours `Retry-After` and rate-limit headers |
| Duplicate/out-of-order messages | Lifecycle transitions validated; duplicates are idempotent |
| Image pull failure | Provisioning fails closed; error logged; retried later |
| Partial cleanup failure | Logged; retried on next reconcile; never deletes unmanaged resources |

## Quarantined containers

A container is quarantined when its ownership cannot be verified: a label of
the complete identity is missing or contradicts the configured scale set
(scope, remote scale set ID or name, runner name), it carries a scope label
but no local ID, several scale sets claim it, or it is labelled for a scale
set that is no longer configured. At startup such containers refuse startup
with the list and the reason; at runtime they are quarantined. A quarantined
container:

- counts against `global.max_runners` (`global_quarantined_containers`,
  `scale_set_quarantined_containers{scale_set}`), and `scheduler` readiness
  drops;
- blocks provisioning of the scale set it claims (if any); other scale sets
  continue within the remaining capacity;
- is never removed, stopped or adopted automatically; its error log line
  names the container, its runner label, and the exact mismatch.

Manual recovery (on the daemon that runs the runners; for the default
deployment `docker compose exec -T docker docker -H unix:///run/ci-docker/docker.sock ...`):

1. Inspect it: `docker inspect <id> --format '{{json .Config.Labels}} {{.State.Status}}'`.
2. Decide who owns it. If a job may still be running on it, wait for the job
   to finish (or cancel the run in GitHub) before touching it.
3. If it belongs to a scale set you still run elsewhere (another instance,
   a previous configuration), restore that configuration and let it drain.
4. Otherwise stop and remove it: `docker rm -f <id>`. If its runner name
   (label `io.github-runner-autoscaler.runner-name`) is still registered in
   the repository's or organisation's runner list, remove that runner in
   GitHub (Settings -> Actions -> Runners) as well.
5. The next reconciliation pass (30 s) releases the capacity and restores
   readiness.

A container is *unverified* (not quarantined) when its labels are complete
but its scale set's remote identity is not known yet (first start without
recorded state): it is tracked and counted, and removed (if exited) only
after the session supervisor resolved the remote scale set and it matched.

## Live E2E release qualification

v1.1.0 and later releases require a successful live E2E run with
cross-repository validation: dispatch `.github/workflows/e2e.yaml` (trusted
`e2e` environment) with `require_cross_repository=true` (the default). The
run fails when `E2E_SECOND_GITHUB_URL` is missing or names the same
repository, when any test skips, or when no test executed jobs in both
repositories; its summary records the `CROSS-REPOSITORY VALIDATION: EXECUTED`
lines and the `SATURATION RESULT` of the bounded-admission scenario.
`require_cross_repository=false` is for development runs only. The workflow
is dispatch-only and never runs on pull request code.

### Release qualification

The requirement is enforced: `publish.yaml` job `qualify`
(`.github/scripts/qualify-release.sh`) gates `promote` for every stable
release, including release recovery. It looks for a successful `e2e.yaml`
run of this repository whose commit has the **same source tree as the
release commit**, ignoring only Markdown files (`*.md`, which neither the
image, see `.dockerignore`, nor any test reads: this covers Release Please's
`CHANGELOG.md` and the commit that records E2E results) and
`.release-please-manifest.json`. Everything else must be identical,
including `e2e.yaml` and `test/e2e`, so the evidence came from exactly the
reviewed workflow and tests, whichever branch it was dispatched from. The
run's `e2e-go-test-json` artifact (kept 30 days) must show no failed or
skipped test, `TestMultiScaleSetLive` and `TestAdmissionSaturationLive`
passed, and the `CROSS-REPOSITORY VALIDATION: EXECUTED` and
`SATURATION RESULT` markers. The job uses the workflow token with
`actions: read` only; E2E credentials never reach `publish.yaml`
(`test/workflow/e2e_credentials_test.py` keeps them confined to the
dispatch-only `e2e.yaml`). Edge builds and prereleases (including release
drills) do not require qualification. The job summary names the qualifying
run.

Procedure for a stable release:

1. Merge the changes to `main`. Run E2E on the merged commit (or on the
   pull request branch when merging it leaves the source tree unchanged,
   e.g. a branch up to date with `main`).
2. Record the results in `docs/security-validation.md` if desired (Markdown
   does not invalidate the evidence).
3. Merge the Release Please pull request. `qualify` finds the run and the
   release is promoted.

If `qualify` fails (no run, a source change after the run, an expired
artifact), nothing is promoted and the signed candidate stays in the
registry: dispatch `e2e.yaml` on a commit with the release's source tree
(for example the release tag), then promote the candidate with **Release
recovery** (below), which runs the same gate.

**Securing the `e2e` environment.** Its secrets are available to any
workflow run of a branch that references the environment, so restrict who
can obtain them in the repository settings: limit *Deployment branches and
tags* to `main` and the qualification refs, and add *Required reviewers*.
This repository allows the branch `main` and the tags `v*` (release tags, for
re-qualifying a release after `main` moved on) and requires the maintainer's
approval of every E2E deployment; runs dispatched on other branches are
rejected. The repository's own workflows never expose them to pull request
code (no `pull_request_target`, `e2e.yaml` is dispatch-only; enforced by
`e2e_credentials_test.py`).

## Release recovery and drills

When a release publish fails after its candidate was built, signed and
attested (for example during promotion), recover it without rebuilding:
Actions -> **Release recovery** -> Run workflow on `main`, with the release
commit SHA, the candidate index digest from the failed run's summary
("Digest") and the version. It works after `main` has moved on; every check
runs before a consumer tag is written:

- tag `v<version>` exists and resolves to the commit, which is in `main`'s
  history;
- the candidate holds exactly `linux/amd64` + `linux/arm64`, and each
  platform's `org.opencontainers.image.version`/`.revision` labels equal the
  version and commit (an edge candidate, labelled `dev`, is rejected);
- the Cosign signature and SPDX SBOMs carry the `publish.yaml@refs/heads/main`
  identity and workflow SHA `<commit>`; the provenance's source digest is
  `<commit>`;
- the candidate passes the native amd64/arm64 tests;
- release qualification: live E2E evidence for the release source tree (see
  [Release qualification](#release-qualification)).

Promotion scripts and guards come from the current `main`. A recovery and a
normal release publish never run concurrently: both call `publish.yaml` with
`channel: release`, which serialises on the `publish-image-release` group
(the recovery caller takes no lock of its own).

**Release drill** (exercise recovery with a disposable prerelease):

1. On `main` at commit A, run **Release drill** with `drill_id` N. It creates
   tag `v0.0.0-drill.N` at A (no GitHub Release, so Release Please ignores it)
   and runs the full release pipeline. Drill versions are promoted only as
   `0.0.0-drill.N`: never `latest`/`<major>`/`<major.minor>` and never
   `sha-<A>`. Note the candidate digest D from the run summary.
2. After `main` advances to B, run **Release recovery** with commit A, digest
   D and version `0.0.0-drill.N`. Expect: no test/build/sign jobs,
   `verify_recovered` and `native` pass, `promote` reports the
   `0.0.0-drill.N` tag as an unchanged no-op (same digest), nothing else is
   written.
3. Negative: run it with commit A, version `0.0.0-drill.N` and the **edge**
   index digest of A (`docker buildx imagetools inspect
   ghcr.io/<repo>:sha-edge-<A>`). Expect `verify_recovered` to fail on the
   OCI version label (`dev`), with `native` and `promote` skipped.
4. Negative: run it with a version that has no tag (e.g. `0.0.0-drill.999999`).
   Expect `prepare` to fail ("release tag ... does not exist").
5. Clean up: `gh api -X DELETE repos/<repo>/git/refs/tags/v0.0.0-drill.N`.
   The `0.0.0-drill.N` image tag can be deleted from the GHCR package page.

### Do not re-run publish runs that predate the edge ordering guard

**Re-run jobs** / **Re-run failed jobs** replays a run with the workflow
files and `.github/scripts/promote.sh` of the commit it was created for,
not those of the current `main`. The guard that only moves `edge` forward
along the history first ships in `main` at commit `78c0fd9` (PR #10). A
re-run of a **Publish edge image**, **Release Please** or **Release drill**
run created for an earlier commit executes the old `promote.sh`, which
moves `edge` unconditionally: it would point `edge` back at an older build.

Do not re-run those runs. Instead:

- `edge`: wait for, or trigger with a new commit, the next push to `main`;
  its publish runs the guarded script.
- A release: use **Release recovery** (above). It runs from `main` and
  promotes with the current `main`'s scripts and guards.

Re-running a run created for `78c0fd9` or later is safe: a re-run of an
older edge publish leaves `edge` unchanged with a warning.

## Backups

If `STATE_DIR` is used, back up the state directory (it contains only
non-secret runner names, container IDs and phases):

```bash
docker run --rm -v <project>_controller-state:/state:ro alpine:3.20 \
  tar czf /tmp/state.tgz -C /state .
```

Recovery: restore the archive into a fresh state volume before starting the
controller. Corrupt or foreign state is ignored automatically, so a bad
restore degrades to label-based reconciliation rather than failing.

## Log rotation

The rootless DinD Compose example bounds the logs of every service
(`json-file`, `max-size: 10m`, `max-file: 3`, at most 30 MiB per container).
For other deployments configure the same per service or set the daemon's
default logging driver (e.g. `local` with `max-size`/`max-file`). The
controller itself writes structured logs to stdout only. Runner containers
are created with the same rotation (`json-file`, 10m x 3) on the runner
daemon.