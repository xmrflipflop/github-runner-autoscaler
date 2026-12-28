# Architecture

## Components

```text
cmd/github-runner-autoscaler   CLI entrypoint: run, validate-config, preflight, --version
internal/config                typed configuration: versioned YAML (CONFIG_FILE) or legacy
                               environment, one unified multi-scale-set model (fails closed)
internal/security              secret redaction registry + redacting slog handler
internal/github                Scale Set SDK wrapper: per-scale-set scoped clients, shared
                               token caches, scale set ensure, JIT configs, deregistration
internal/docker                hardened runner provisioner (Docker API); scale-set-scoped
                               views enforcing the ownership identity
internal/reconcile             lifecycle state machine, capacity policy, expiry, recovery,
                               global round-robin scheduler (pure)
internal/controller            Manager (event loop, recovery, scheduling, readiness, drain),
                               one Controller and session supervisor per scale set
internal/state                 versioned atomic reconciliation state per scale set (no secrets)
internal/health                liveness/readiness HTTP endpoints
internal/telemetry             optional Prometheus-format metrics (stdlib only)
test/integration               Docker daemon integration tests (build tag: integration)
test/e2e                       live GitHub E2E tests (build tag: e2e; skipped by default)
examples/                      deployment examples and consumer workflows
docs/                          operational and security documentation
```

## Control flow

```mermaid
sequenceDiagram
    participant GH as GitHub Scale Set API
    participant L as listener (SDK)
    participant C as controller
    participant D as Docker daemon (rootless)

    C->>GH: ensure scale set (create or discover)
    C->>GH: open message session
    loop long polling
        L->>GH: GetMessage (statistics + events)
        GH-->>L: message
        L->>C: Scale(message)
        C->>GH: AcquireJobs(requestIDs)
        C->>D: create+start hardened runner (JIT config)
        GH-->>L: JobStarted / JobCompleted
        L->>C: Scale(job events)
        C->>D: remove runner container
        C->>GH: (statistics converge to desired capacity)
    end
```

## Capacity policy

Desired capacity is computed from the authoritative statistics GitHub returns
with each poll, never by counting job events (events can be truncated,
delayed, duplicated or redelivered):

```text
desired = min(max_runners, assigned_jobs + min_idle_runners)
```

`assigned_jobs` includes queued and running jobs per GitHub's current API
semantics. With several scale sets the formula applies per scale set and a
global scheduler shares `global.max_runners` between them (work-conserving
round-robin, job demand before warm pools); each session advertises its
runners plus a share of the free global capacity through
`listener.SetMaxRunners`, never the whole global capacity (see
[multi-scale-set.md](multi-scale-set.md#capacity)). In single-scale-set mode
the global limit equals `MAX_RUNNERS` and behaviour is unchanged.
`MAX_RUNNERS` bounds the physical runner count
(`Tracker.Physical`): provisioning records, including creations whose
outcome is ambiguous, idle and running runners, and cleaning or unknown
records that still reference a container. Only records confirmed to hold no
container are excluded, so duplicate messages, retries, failed removals and
recovered containers of unknown state cannot push the number of containers
past the limit. Containers no tracker represents (quarantined, or owned but
not adopted yet) count as well, from one shared Docker inventory per pass;
ambiguous creations hold their reservation until a bounded window passed and
repeated complete inventories still lack the container (see
[multi-scale-set.md](multi-scale-set.md#physical-capacity-accounting)).
That window cannot prove absence: a container the daemon creates after it
is adopted and counted but exceeds the limit until it is retired (the
documented residual risk, reported by `scale_set_late_creations_total`).

Job admission is separate from physical capacity: the capacity each session
advertises (`X-ScaleSetMaxCapacity`) bounds what GitHub assigns. Every long
poll sends the scheduler's latest advertisement (recorded as the
outstanding poll's commitment atomically with every scheduling pass, through
one admission coordinator that is never held across a network call), and the sum of commitments beyond existing
runners stays within free capacity plus a global probe budget
(`global.admission.max_probe_slots`, default 1); see
[multi-scale-set.md](multi-scale-set.md#job-admission-and-advertised-capacity).

## Event loop

A single controller event loop (owned by the Manager) makes every lifecycle
decision for every scale set. Listener messages of all scale sets and
reconciliation ticks (every 30 seconds) are processed strictly one at a
time, so provisioning, adoption, cleanup and capacity decisions are totally
ordered across scale sets, and global capacity reservation is atomic (a
grant becomes a persisted provisioning record before the next decision).
GitHub and Docker calls made from the loop are bounded by timeouts, and a
scale set whose GitHub calls time out has them suspended briefly, so one
slow scope cannot stall the others. The runner tracker hands out copies, never live references.

**Failure isolation.** Every external call has an effective timeout (GitHub
API calls 30 s, REST status lookups 15 s, Docker list 30 s, create 2 min,
remove 1 min, scale set registration 2 min). On top, one scale set's
maintenance GitHub calls (status lookups, deregistrations) are bounded by a
per-operation budget (20 s): once spent, its remaining calls are deferred to
a later pass (a deferred lookup is a failed lookup: nothing is inferred), so
a degraded scale set cannot monopolise the loop; ticks visit scale sets in a
rotating order. Cancellation (shutdown) reaches every call through the
context. Event-loop latency is measured per operation kind
(`event_loop_operation_seconds{kind}`, `event_loop_queue_wait_seconds`,
`event_loop_backlog`). Measurement: in the unit test of 20 consistently slow
(40 ms) lookups of one scale set with a 100 ms budget, a tick took at most
the budget plus one call and another scale set's message waited under
600 ms; without the budget the same tick would take 800 ms per pass, and up
to 20 x 15 s with real timeouts. Residual limitation: Docker calls are
shared by all scale sets (one daemon), so a slow daemon still delays every
scale set; a bounded asynchronous worker model was not needed by these
measurements and is not implemented.

**Deferred: asynchronous workers.** Moving GitHub and Docker calls out of the
event loop is deliberately deferred to pilot deployment measurements; the
maintenance budgets and latency metrics above stay as they are. Decide with
production data: sustained `event_loop_queue_wait_seconds` in the
multi-second buckets, a growing `event_loop_backlog`, or a
`event_loop_operation_seconds{kind="message"}` tail approaching the long
poll's message handling time would justify bounded workers; short waits
with occasional slow ticks would not. The admission coordinator is
independent of this choice: it guards in-memory bookkeeping only.

Each tick, independent of GitHub messages:

1. takes ONE Docker inventory of the instance, attributes every container
   (strict ownership classification), and reconciles each scale set against
   its share: exited and vanished runners, ambiguous creations
   (matched by runner-name label), untracked managed containers (adopted as
   unknown); running runners whose container exited are given a bounded
   grace window for the (possibly lost) GitHub completion event and are
   cleaned up when it expires;
2. resolves runners whose readiness is not established (unconfirmed
   provisioning runners, and unknown runners after a restart or adoption)
   from GitHub's authoritative runner status (online/busy, REST runners
   API); online and not busy runners become idle and schedulable, busy
   runners running;
3. retries every pending cleanup on a bounded per-runner backoff, including
   containers that are still running;
4. applies idle, lifetime, not-connected and retention timers, and retries
   pending runner-identity deregistrations;
5. restores global physical accounting from the same inventory and re-runs
   capacity reconciliation from the last authoritative statistics, so failed
   provisioning is retried without a new GitHub message. A failed inventory
   blocks provisioning and admission until one succeeds.

On shutdown, provisioning stops for every scale set, the session
supervisors close their sessions, and the loop is stopped and joined before
drain and the final state write. Recoverable Docker failures are never
returned to the listener: in the Scale Set client an error from `Scale`
stops the listener. When a listener does stop (a GitHub error, an expired
session), only that scale set's supervisor reconnects, with bounded
exponential backoff and jitter; the other scale sets are unaffected.

## Runner lifecycle

```text
Requested -> Provisioning -> Registered/Idle -> Running -> Completed -> Cleaning -> Removed
                     \------------> Failed <-----------/
```

- A runner executes exactly one job; `running -> idle` is an invalid
  transition and is rejected.
- Completed runners are removed, never restarted for another job.
- Failed and abandoned runners are reconciled on the next pass.
- Neither a Docker container start nor the existence of a runner identity
  is proof of readiness: `GenerateJitRunnerConfig` creates the identity
  (offline) before the runner process connects, and the Scale Set SDK's
  runner reference carries no online/busy state. Readiness comes from the
  GitHub REST runners API (`status` online/offline, `busy`), authenticated
  with an installation token minted from the same App credentials (or the
  PAT). New runners stay in *provisioning* (holding capacity, never
  schedulable) until GitHub reports them online, or a job event arrives.
- Runners whose state cannot be established (containers recovered after a
  restart, persisted *idle* records, adopted containers) are tracked as
  *unknown* and resolved from the same status: online and not busy ->
  idle; busy -> running (never retired by scale-down or timers). They are
  never classified from container age or start time.
- A runner GitHub reports **not connected** (identity absent, or present
  but offline) and not busy, continuously for longer than
  `RUNNER_REGISTRATION_TIMEOUT`, is removed: it cannot be executing a job.
  This covers failed registration, expired JIT configurations and unknown
  runners that never reconnect. The window is continuous: a failed status
  lookup **resets** it (an unavailable API is not evidence of inactivity),
  and a fresh lookup immediately before removal must still report the
  runner offline or absent. Without a status source, unknown runners are
  retained.
- Identity cleanup has a single path. Whenever a runner's container is
  confirmed gone without a reported job completion (failed registration,
  unexpected termination, external deletion, a persisted record whose
  container is missing at startup, exited containers removed at startup or
  by reconciliation, an ambiguous creation confirmed absent, a failed JIT
  configuration request, which GitHub may have served before the response
  was lost), its GitHub identity is deregistered, only if it belongs to this scale set (checked
  through the Scale Set API), with bounded retries. Pending deregistrations
  are persisted in the state file and resumed after a restart. Completed
  ephemeral runners deregister themselves.
- A runner tracked as *running* whose container exited is preserved while
  its GitHub completion event may still arrive, but only within a bounded
  grace window: the exit is timestamped once and the runner is cleaned up
  when the window expires without the event.
- Idle runners past `RUNNER_IDLE_TIMEOUT` or `RUNNER_MAX_LIFETIME`, and
  surplus idle runners during scale-down, are retired (running jobs are
  deferred, not killed). The local *idle* phase can be stale (GitHub may
  have assigned a job whose `JobStarted` message is still in flight), so
  retirement is revalidated:
  1. a fresh GitHub status lookup must succeed and report the runner not
     busy; a busy runner is tracked as *running* and a failed lookup
     preserves the runner for a later attempt;
  2. the runner is withdrawn from scheduling by deregistering its identity
     before its container is touched. This is the upstream-supported
     mechanism (the same one ARC uses): once the identity is gone no job
     can be assigned to it, and the Actions service refuses the removal
     with `JobStillRunningException` while a job is assigned or running, in
     which case the runner is preserved as *running*;
  3. only then is the container removed.

  **Residual remote assignment race.** The controller relies on the
  Actions service to decide the assignment-versus-deregistration race
  atomically (refusing the removal once a job is assigned). That
  server-side guarantee cannot be verified from the client. Should the
  service ever accept the deregistration while an assignment is in flight,
  the runner would leave the pool before running the job, and GitHub would
  have to requeue it or fail it as "runner lost". No client-side ordering
  can remove this window: there is no separate drain or cordon API for
  scale set runners.

## Restart reconciliation

On startup the controller:

1. validates configuration and dependencies, takes the state lock, reads
   persistent state;
2. takes ONE Docker inventory and classifies every container against the
   configured identities, verified against the remote identities recorded in
   state (no GitHub call): owned, legacy-adoptable (the adopter only),
   unverified (remote identity not recorded yet: tracked and counted, never
   removed), or not attributable (startup is refused with instructions,
   nothing is removed);
3. reconciles each scale set's persisted records against its share of that
   inventory: re-adopts healthy runners (idempotent), holds unresolved
   provisioning intents, removes confirmed stale/exited containers (verified
   ownership only), resumes pending deregistrations (once the scale set is
   resolved);
4. restores global physical accounting from the same inventory;
5. starts the session supervisors, which resolve (discover, or create when
   absent; never delete) each remote scale set and verify it against the
   containers before the scale set may provision;
6. resumes autoscaling.

Where runner state cannot be determined safely, containers are retained and
retried rather than deleted. Healthy active jobs survive normal controller
restarts.

## State persistence failure policy

| Operation | Durability requirement | On a failed write |
| - | - | - |
| Provisioning (JIT identity, container) | provisioning record durable BEFORE the GitHub call | nothing is created; the record is dropped; provisioning stops until a write succeeds |
| Resolving / replacing the remote identity | identity durable before the scale set uses it | resolution fails; the supervisor retries |
| Legacy (1.x) state migration | durable at startup | startup fails |
| Ambiguous creation reservation | the provisioning record is already durable; the hold is re-derived from it after a restart | none needed |
| Container removal (cleanup intent) | classified safe: idempotent, ownership-checked, re-derived from Docker inventory and the older on-disk record after a crash | removal proceeds; state marked unhealthy; provisioning blocked |
| Identity deregistration (pending intent) | classified safe: idempotent, verified by GitHub to belong to the scale set; the older on-disk record re-derives it after a crash | deregistration proceeds; a failure stays pending in memory and is persisted with the next successful write |

Any failed write marks persistent state unhealthy immediately (`state`
readiness, `state_healthy 0`, `state_write_failures_total`), blocks new
provisioning, preserves active jobs, and lets only the classified-safe
cleanup continue. Each scheduling pass retries the write; the first success
restores health and provisioning automatically. Residual: a pending
deregistration of an untracked exited container that never reached the disk
is lost if the process crashes before any successful write; GitHub expires
offline ephemeral identities on its own.

## Persistence

Only minimal non-secret state is persisted (`STATE_DIR`): per scale set
(keyed by its local ID) the remote identity (normalised scope, scale set
name, remote ID), runner names, container IDs, job IDs, phases and
timestamps, and pending identity deregistrations. The file is versioned
(version 2; version 1 files of single-scale-set controllers are migrated,
never discarded; files of a newer version are refused, never overwritten).
Writes are atomic (temp file + rename) and synced (file and directory). Intents are flushed before the
side effect they announce: a provisioning record before the JIT
configuration request and container creation (provisioning stops if it
cannot be written), a cleaning record before container removal, and a
pending deregistration before the GitHub call. A crash in between leaves a
record the next start reconciles. Corrupt state is ignored rather than
trusted; state of another instance is refused while it still references
runners. Without
`STATE_DIR` the controller runs ephemeral and relies solely on Docker
ownership labels plus GitHub state for recovery.

At startup the controller takes an exclusive `flock` on `controller.lock`
in `STATE_DIR`, before reading the state file, and fails closed if another
process holds it. **Scope:** the
lock only protects against two controller processes on the same host
sharing the same state directory. It is not distributed scale set
ownership or leader election: two controllers on different hosts, or with
different state directories, configured for the same scale set are not
prevented by it (the ownership labels still stop one instance from
deleting the other's containers, but both would compete for the scale set's
jobs and message session). Run exactly one controller per scale set.
Ephemeral mode (no `STATE_DIR`) takes no lock.

## Backend abstraction

The core autoscaling logic depends on two small interfaces
(`RunnerProvisioner`, `JITConfigProvider`) rather than on Docker or the
Scale Set SDK directly, allowing additional infrastructure backends to be
supported without reworking the controller. Docker remains the only
implemented backend.