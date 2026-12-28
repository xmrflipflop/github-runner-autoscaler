# Multiple scale sets

One controller process can manage any number of independent runner scale
sets — several repositories of a personal account, several repositories of
an organisation, several organisations, or several scale sets in one
repository or organisation — on ONE dedicated rootless Docker daemon, under
one global runner limit. The deployment stays the same: one controller
container, one rootless DinD container, the one-time volume initialisation
service, and ephemeral runner containers created on demand
([examples/multi-scale-set](../examples/multi-scale-set/README.md)).

GitHub has no account-level runner registration for personal accounts:
runners register to a repository or an organisation. To serve several
personal repositories, configure one repository-level scale set per
repository; one GitHub App installation covering all of them is enough.

Contents: [Architecture](#architecture) ·
[Configuration file](#configuration-file) · [Inheritance](#default-inheritance) ·
[Authentication](#authentication-profiles) · [Capacity](#capacity) ·
[Scheduling fairness](#scheduling-fairness) ·
[Job acquisition](#job-acquisition-and-advertised-capacity) ·
[Ownership](#container-ownership-and-isolation) ·
[State and recovery](#persistent-state-and-recovery) ·
[Managing scale sets](#adding-draining-and-removing-scale-sets) ·
[Migration](#migrating-from-environment-configuration) ·
[Observability](#observability) · [Troubleshooting](#troubleshooting) ·
[Limitations](#security-and-resource-limitations)

## Architecture

```text
Repository A ── Scale set A ── Session A ──┐
Repository B ── Scale set B ── Session B ──┤
Repository C ── Scale set C ── Session C ──┘
                                          │
                         Single autoscaler controller
                         ├── Authentication profiles
                         ├── Per-scale-set lifecycle state
                         ├── Global capacity scheduler
                         ├── Reconciliation
                         └── Persistent state
                                          │
                                  Private Unix socket
                                          │
                              Rootless Docker daemon
                               ├── Runner A1
                               ├── Runner B1
                               ├── Runner C1
                               └── Runner A2
```

Inside the process (`internal/controller`):

- **Manager** (`manager.go`) owns the single event loop. Listener messages of
  every scale set and the reconciliation tick are processed strictly one at
  a time, so lifecycle and capacity decisions are serialised across scale
  sets, exactly as they were for one scale set. It also owns startup
  recovery and ownership checks, the global scheduling pass, readiness and
  graceful shutdown.
- **Controller** (`controller.go`, one per scale set) keeps everything that
  belongs to one scale set: its scoped GitHub client, remote scale set ID,
  lifecycle tracker, provisioning backoff, cleanup and deregistration retry
  state, persisted state section, health and metrics. All existing
  lifecycle safeguards (readiness from authoritative GitHub status,
  withdrawal before removal, fresh lookups before retirement, ambiguous
  creation handling, durable intents) apply per scale set unchanged.
- **Session supervisors** (`session.go`, one goroutine per scale set) resolve
  the remote scale set and keep its message session open with the official
  `listener.Listener`. When the session fails (GitHub outage, expired
  credentials, any error that stops the upstream listener), only that scale
  set reconnects, after bounded exponential backoff with jitter (1 s
  doubling to 5 min, +25 % jitter). Other scale sets keep running.
- **Scheduler** (`internal/reconcile/scheduler.go`) is a pure function that
  decides grants, warm-pool withdrawals and the capacity each session
  advertises. It is exhaustively unit-tested, including randomised
  invariant checks and a starvation simulation.

Slow external calls never block other scale sets indefinitely: every GitHub
call made from the event loop is bounded (30 s; REST status lookups 15 s),
Docker calls are bounded (list 30 s, create 2 min, remove 1 min), and after a
GitHub call of one scale set times out, that scale set's further GitHub calls
are suspended for 30 s (counted as failed lookups: nothing is inferred and no
runner is removed), so one slow GitHub scope delays the shared loop by at most
one timeout per pass.

## Configuration file

Set `CONFIG_FILE` to a versioned YAML file. Scale sets, authentication and
capacity come from the file; shared infrastructure settings (Docker
endpoint, runner image, resource limits, state directory, logging, health)
still come from the environment ([configuration.md](configuration.md)).

```yaml
version: 1

global:
  max_runners: 4
  max_concurrent_provisioning: 2
  scheduling: round-robin
  admission:
    max_probe_slots: 1

defaults:
  authentication: personal-github-app
  runner_group: Default
  min_idle_runners: 0
  max_runners: 2
  max_concurrent_provisioning: 2
  registration_timeout: 5m
  idle_timeout: 10m
  max_lifetime: 6h

authentication:
  personal-github-app:
    type: github-app
    client_id: "YOUR_APP_CLIENT_ID"
    installation_id: 12345678
    private_key_file: /run/secrets/github-app.pem
  organisation-github-app:
    type: github-app
    client_id: "YOUR_OTHER_APP_CLIENT_ID"
    installation_id: 87654321
    private_key_file: /run/secrets/organisation-app.pem

scale_sets:
  - id: repo-a
    github_url: https://github.com/xmrflipflop/repo-a
    name: docker-ci
    labels: [docker-ci]
    max_runners: 3
  - id: repo-b
    github_url: https://github.com/xmrflipflop/repo-b
    name: docker-ci
    labels: [docker-ci]
  - id: repo-c
    github_url: https://github.com/xmrflipflop/repo-c
    name: docker-ci
    labels: [docker-ci]
    max_runners: 1
  - id: organisation-ci
    github_url: https://github.com/example-organisation
    authentication: organisation-github-app
    name: organisation-ci
    labels: [organisation-ci]
    max_runners: 2
```

### Reference

| Key | Type | Default | Meaning |
| - | - | - | - |
| `version` | int | required | Schema version. Only `1` is supported. |
| `global.max_runners` | int > 0 | required | Limit on runner containers that exist or may exist across all scale sets (enforced at every decision; see [ambiguous creations](#physical-capacity-accounting) for the one bounded, reported exception). |
| `global.max_concurrent_provisioning` | int > 0 | `2` | Limit on unresolved provisioning (records in the provisioning phase) across all scale sets. |
| `global.scheduling` | string | `round-robin` | Scheduling policy; only `round-robin`. |
| `global.admission.max_probe_slots` | int, 0..`max_runners` | `1` | Global demand-discovery probe budget: the maximum number of jobs admitted (advertised to GitHub) beyond free physical capacity across all scale sets ([admission](#job-admission-and-advertised-capacity)). `0` admits nothing beyond free capacity. |
| `defaults.*` | | | Values inherited by scale sets (see below). |
| `authentication.<name>.type` | string | required | `github-app` (the only type in file mode). |
| `authentication.<name>.client_id` | string | required | GitHub App client ID (an App ID is accepted too). |
| `authentication.<name>.installation_id` | int > 0 | required | Installation ID. |
| `authentication.<name>.private_key_file` | path | required | Mounted PEM private key, readable by uid 1000. |
| `scale_sets[].id` | string | required | Stable local identity (state, ownership labels, logs, metrics): 1-40 lower-case letters, digits, inner hyphens. |
| `scale_sets[].github_url` | https URL | required | Repository (`https://<host>/<owner>/<repo>`) or organisation (`https://<host>/<org>`). Enterprise-level registration is rejected. |
| `scale_sets[].name` | string | required | Remote scale set name; workflows use it in `runs-on`. |
| `scale_sets[].labels` | list | `[name]` | Scale set labels (no empty or duplicate labels). |
| `scale_sets[].authentication` | profile name | `defaults` | Authentication profile. |
| `scale_sets[].runner_group` | string | `Default` | Runner group. |
| `scale_sets[].min_idle_runners` | int ≥ 0 | `0` | Warm-pool target (not a reservation). |
| `scale_sets[].max_runners` | int ≥ 0 | `global.max_runners` | Per-scale-set limit. `0` drains the scale set. |
| `scale_sets[].max_concurrent_provisioning` | int > 0 | `2` | Per-scale-set limit on unresolved provisioning. |
| `scale_sets[].registration_timeout` | duration | `5m` | Bound on a runner never reported online (authoritative, fresh lookup required). |
| `scale_sets[].idle_timeout` | duration | `10m` | Idle runners beyond it are retired (safely withdrawn). |
| `scale_sets[].max_lifetime` | duration | `6h` | Idle runners beyond it are retired; running jobs are never interrupted. |
| `scale_sets[].adopt_legacy_runners` | bool | `false` | This scale set inherits runners of a single-scale-set (1.x) deployment ([migration](#migrating-from-environment-configuration)). At most one. |

Durations are strings (`"90s"`, `"5m"`, `"6h"`); bare numbers are rejected
because their unit would be ambiguous.

### Validation

The file is decoded strictly and the complete configuration is validated
before any external resource is touched. Rejected:

- unknown fields, duplicate keys, more than one YAML document, an empty file,
  a missing or unsupported `version`;
- no scale sets; duplicate `id`s; an `id` unsafe for labels/metrics/state;
- two local IDs for the same remote scale set: GitHub URLs are normalised
  (case, trailing slash, `www.`, default port) and compared together with the
  scale set name;
- missing or undefined authentication profiles, unsupported types, missing or
  unparseable private keys, a profile used for scale sets on different
  GitHub hosts;
- non-https URLs, user info, queries, enterprise URLs, paths that name
  neither an organisation nor a repository;
- negative limits, `global.max_runners` ≤ 0, `min_idle_runners` above the
  scale set's `max_runners`, the sum of `min_idle_runners` above
  `global.max_runners`, non-positive concurrency or timeouts, unsupported
  scheduling;
- **ambiguous combinations**: with `CONFIG_FILE` set, any legacy scale set
  variable (`GITHUB_URL`, `GITHUB_APP_*`, `SCALESET_*`, `RUNNER_GROUP`,
  `MIN_IDLE_RUNNERS`, `MAX_RUNNERS`, `MAX_CONCURRENT_PROVISIONING`,
  `RUNNER_REGISTRATION_TIMEOUT`, `RUNNER_IDLE_TIMEOUT`, `RUNNER_MAX_LIFETIME`)
  is an error, as is `ALLOW_PAT_AUTH=true` (PAT authentication is only
  available in legacy environment mode).

`validate-config` prints the effective configuration: global limits (with
the sum of per-scale-set limits), every authentication profile with the
scale sets using it, and every scale set with its inherited values and their
origin. It never prints key contents, tokens or JIT configurations. Exit
codes are unchanged: `2` for invalid configuration.

## Default inheritance

For each inheritable setting (`authentication`, `runner_group`,
`min_idle_runners`, `max_runners`, `max_concurrent_provisioning`,
`registration_timeout`, `idle_timeout`, `max_lifetime`) the effective value is:

1. the value set on the scale set, if present — **including an explicit
   `0`**;
2. otherwise the value in `defaults`, if present;
3. otherwise the built-in default (table above).

Omitted and explicit zero are distinguished: `max_runners: 0` on a scale set
drains it even if `defaults.max_runners` is 2. `validate-config` reports each
value's origin (`scale_set`, `defaults`, `built-in`).

## Authentication profiles

- One profile per App installation and GitHub host. Scale sets that use the
  same profile share it; one installation with access to three personal
  repositories serves all three scale sets.
- Each scale set gets its own scoped Scale Set SDK client instance (the SDK
  binds a client to one configuration URL), so SDK-managed tokens are never
  shared between scale sets. The controller's REST installation-token cache
  (runner status lookups) is shared only between scale sets with the same API
  endpoint, App and installation, never across hosts or installations.
- Keys are read from mounted files, registered for redaction, and never
  exposed to runners. Every profile's key needs its own read-only mount.
- Permissions are unchanged and least-privilege: repository scale sets need
  repository *Administration: Read & write*; organisation scale sets need
  organisation *Self-hosted runners: Read & write*. See
  [authentication.md](authentication.md).
- PAT authentication (`ALLOW_PAT_AUTH=true`, `GITHUB_APP_TOKEN_FILE`) remains
  available only in legacy environment mode and is disabled by default.

## Capacity

For every scale set the existing formula is unchanged:

```text
desired = min(scale_set.max_runners, assigned_jobs + scale_set.min_idle_runners)
```

`assigned_jobs` is that scale set's `TotalAssignedJobs` (which already
includes running jobs). A job is assigned to exactly one scale set, so the
statistics of different sessions never count the same job twice; jobs that
are merely *available* (not assigned) are not counted as demand.

The scheduler enforces, at every decision:

```text
total physical runners  <= global.max_runners
physical runners of S   <= S.max_runners          (for every scale set S)
unresolved provisioning <= global and per-scale-set concurrency limits
```

### Physical capacity accounting

"Physical" counts every runner container that exists or may exist. The
accounting keeps separate concepts:

| Concept | What it counts | Counted against |
| - | - | - |
| Confirmed physical containers | tracker records holding a container ID: provisioning, idle, running, unknown (recovered), cleanup-pending | their scale set and global |
| Unresolved creation reservations | provisioning records without a container ID: an intent whose creation is in flight, ambiguous (lost or timed-out Docker response), or found unresolved after a restart | their scale set and global |
| Untracked owned containers | containers attributed to a scale set that its tracker does not represent yet (appeared after reconciliation, or cannot be adopted) | their scale set and global |
| Quarantined containers | containers whose ownership cannot be verified (incomplete or conflicting labels, unconfigured local ID, claimed by several scale sets) | global |
| Available capacity | `global.max_runners` minus all of the above | |
| Inventory validity | whether the latest complete Docker inventory succeeded | gates provisioning and admission |

A tracked runner and its container count once: a container is represented by
the record carrying its ID, or by the container-less provisioning record with
its runner name. The invariant maintained by every decision is

```text
confirmed physical containers
+ unresolved reservations not represented by containers
+ untracked and quarantined containers          <= global.max_runners
```

The only exceptions are a reduced limit (administrator) and containers
appearing from outside the controller's decisions (quarantined, or a delayed
creation after its reservation was released, see below); both stop further
provisioning and admission and are reported
(`global_over_capacity_runners`, `global_quarantined_containers`).

**Shared inventory.** Every 30 s reconciliation pass lists the daemon ONCE,
attributes each container to exactly one scale set (or quarantines it),
reconciles every scale set against its share (in a rotating order), and
restores global accounting from the same listing after reconciliation. A
scheduling pass triggered by a message that would provision first refreshes
accounting from a fresh listing. When a listing fails, the inventory is
invalid: nothing is reconciled, nothing is inferred from the missing listing,
existing runners are preserved, provisioning and new admission stop
(`docker` and `scheduler` readiness drop, `global_inventory_valid 0`), and
everything resumes automatically after the next successful listing.

**Ambiguous creations.** The Docker client cancels a create request when its
2-minute deadline expires, but the daemon does not abort or roll back a
creation already in progress; a container can therefore appear after the
failed call returned, and after a controller restart. Definitive absence
cannot be established from the client side. The controller therefore:

- releases the reservation at once only when the daemon definitively
  rejected the request (invalid parameter, missing image: nothing was
  created);
- otherwise holds it until BOTH 4 minutes (2 x the create timeout) passed
  AND two consecutive complete inventories did not contain a container with
  its runner name; only then is it released (and the identity the JIT
  configuration created is deregistered);
- re-attaches a container that appears in time to its reservation (counted
  once), and adopts one appearing later through its labels (counted again);
- holds a container-less provisioning intent found in state after a restart
  the same way, from the restart.

**Residual risk: temporary over-capacity after a late creation.** The
timed release is a deliberate trade-off, not proof of absence: a daemon that
is still processing the request after 4 minutes and two inventories can
create the container after its slot was given to another runner, so
`global.max_runners` (and the scale set's `max_runners`) is then exceeded by
that container until it is removed. Holding reservations until a container
appears would instead lose a slot permanently (across restarts too) for
every creation that never materialises. When it happens:

- the late container is adopted through its labels (re-attached to its
  released record, or adopted as untracked after that record was
  garbage-collected, 10 minutes after creation) and counted exactly once;
- it is reported: warning `container of an ambiguous creation appeared after
  its capacity reservation was released` and
  `scale_set_late_creations_total` (re-attached case), plus
  `global_over_capacity_runners`;
- while over capacity no runner is provisioned and nothing is admitted
  beyond existing runners and already-assigned jobs (no free share, no
  probe), and idle warm-pool runners are withdrawn;
- the container is removed by the normal paths: its runner identity was
  deregistered when the reservation was released, so it never becomes ready
  and is retired after `registration_timeout` (fresh GitHub lookup), or
  removed as soon as it exits. If that deregistration failed, the runner may
  register and run one job before it is removed.

The over-capacity is therefore bounded by the number of late creations
(each needs a create request the daemon kept processing for more than 4
minutes after the client gave up) and lasts at most about
`registration_timeout` plus one reconciliation interval per late container.
`TestLateContainerAfterReservationExpiry` reproduces it.

Reservation is atomic across scale sets: the scheduling pass runs inside the
single event loop and each grant immediately becomes a persisted provisioning
record that counts as physical (job admission, which listener goroutines
commit concurrently, is made atomic separately: see
[job admission](#job-admission-and-advertised-capacity)). Global and per-scale-set limits are decided by
the same pure computation from the same snapshot. There is no separate
reservation counter, so nothing can be double-counted when a provisioning
record turns into a container.

When limits are reduced (global or per scale set) and physical capacity
exceeds them, provisioning stops, idle warm-pool runners are withdrawn
safely, running jobs are never terminated, and the over-capacity is reported
(`github_runner_autoscaler_global_over_capacity_runners`, warning logs).

## Scheduling fairness

Each scheduling pass (after every message of any scale set and every 30 s
reconciliation tick) works in this order:

1. **Assigned job demand first.** Free global slots are granted one at a time
   to eligible scale sets with unserved assigned jobs, rotating from a cursor.
   The cursor advances past the last scale set served, so the next freed slot
   goes to the next scale set in turn.
2. **Warm pools second.** Only capacity left after reserving every eligible
   scale set's remaining job demand fills `min_idle_runners` targets.
3. **Warm pools yield.** When job demand waits for global capacity, idle
   warm-pool runners of other scale sets are withdrawn through the normal safe
   retirement path (fresh GitHub status, deregistration before removal); the
   freed slot goes to the waiting jobs on the next pass.

Guarantees:

- Work conserving: a scale set may use any capacity the others do not need,
  up to its own limit.
- No starvation: two or more scale sets that keep submitting jobs share freed
  slots in turn (round-robin); a scale set's waiting jobs are served within
  one rotation of freed slots.
- Running jobs are never preempted; only idle warm-pool runners yield.
- A scale set that is unhealthy (not resolved, session down), backing off
  after provisioning failures, or draining receives no grants; this never
  blocks healthy scale sets.

Limitations (by design in this release): no weights or priorities, no
preemption, no quota hierarchy, no plugins. Fairness is per freed slot, not
per job duration: a scale set with long jobs holds its runners longer.

## Job admission and advertised capacity

Physical runner capacity and GitHub job admission are distinct: the
controller bounds the containers it creates, but GitHub decides which jobs it
assigns to a scale set. Semantics of the pinned `github.com/actions/scaleset`
v0.5.0, verified in its source and against the live service:

| Question | Answer |
| - | - |
| `TotalAssignedJobs` | jobs assigned to the scale set, including running ones; the demand statistic. **An offered job is already counted here when its `JobAvailable` message arrives** (live E2E run 52183388844: the message carrying the offer reported `assigned_jobs 1` while no runner existed). |
| `TotalAvailableJobs`, `TotalAcquiredJobs` | reported in every statistics object; the SDK documents neither. The controller logs them (`available_jobs`, `acquired_jobs` in `capacity check`) and uses `TotalAvailableJobs > 0` only to order demand discovery, never as demand. |
| `X-ScaleSetMaxCapacity` | sent by `GetMessage` with each long poll (the listener reads its value when it issues the poll); GitHub assigns against it. **This is the admission decision.** |
| Outstanding polls | `listener.SetMaxRunners` only affects the NEXT poll; a poll (held up to ~50 s by the service, at most 2 min by the client) keeps the capacity it was issued with. |
| Selective acquisition | `AcquireJobs` takes explicit request IDs; not acquiring an offered job leaves it to GitHub, which cancels the assignment and requeues the job (README "Job Reassignment", up to three times). Because the job is already counted as assigned, declining does not reduce admission. |
| Demand with capacity 0 | `TotalAssignedJobs` cannot grow beyond the advertised capacity, so a scale set advertising nothing shows no new demand; whether `TotalAvailableJobs` reveals queued jobs then is not documented (not relied on). |
| Session replacement | a new session starts with fresh statistics (`Session().Statistics`, processed as the listener's initial message). |

The admission policy (`reconcile.advertise`), applied after every scheduling
pass:

```text
base(S)       = runners of S that exist or are being created and can serve a job
commitment(S) = max(capacity of S's outstanding poll, advertised(S)) - base(S)
budget        = free physical capacity + global.admission.max_probe_slots
sum over S of commitment(S) <= budget
```

1. Jobs already assigned without a runner stay advertised (never below
   GitHub's own count).
2. **Free shares**: free physical capacity is advertised round-robin from the
   cursor, scale sets whose statistics show waiting jobs first; every share is
   backed by a free runner slot.
3. **Probes**: up to `max_probe_slots` scale sets (default 1, in total - not
   per scale set) that have room but no share advertise one extra slot so
   GitHub assigns them a waiting job and their demand becomes visible.
   Without a probe a scale set blocked behind a busy one would never show
   demand and could starve. A probe is leased until its holder completed a
   long poll carrying it (at most 3 minutes); then the probe cursor moves on,
   waiting scale sets first, so probes rotate across all waiting scale sets.
   Only healthy scale sets with current statistics that are not backing off
   receive probes; an unhealthy scale set never holds one (its demand is
   invalidated), and a probe-admitted job of a scale set that cannot serve it
   is released by GitHub's assignment timeout.
4. **Outstanding polls**: every poll sends the scheduler's latest
   advertisement, read and recorded as the poll's commitment atomically
   (`observedSession` wraps `GetMessage`), so capacity a poll still holds is
   never advertised again to another scale set. When earlier commitments
   exceed the budget (capacity consumed after a poll was issued, a reduced
   limit, newly discovered containers), nothing new is admitted until the
   polls return (`admission_excess`).
5. **Atomic admission across scale sets**: listeners issue polls
   concurrently with the event loop. One admission coordinator (a single
   in-memory lock) serialises every poll commitment change (poll start,
   return, delivery, message processing, session replacement) with the
   pass's snapshot of all commitments, its plan and the update of every
   scale set's advertisement. A poll therefore either is in the snapshot
   (its capacity stays committed) or carries the new advertisement; it can
   never start with an advertisement the pass is moving to another scale
   set. The lock is never held across a network call: polls, GitHub and
   Docker calls run outside it, so a session waits at most for one pass's
   in-memory computation. Warm-pool grants, which are provisioned after
   network calls, treat every scale set's standing advertisement (what its
   next poll would carry) as committed, like an outstanding poll.
   `TestAdmissionPassIsAtomicWithPollCreation` pauses a pass after its
   snapshot and starts a poll with the previous advertisement, in strict
   (`max_probe_slots: 0`) and bounded-probe mode.
6. **Acquisition check**: before acquiring offered jobs, the controller
   compares GitHub's assigned count with the scale set's allowance (the
   larger of the delivering poll's capacity and the current advertisement);
   offers beyond it are declined (GitHub requeues them,
   `scale_set_declined_job_offers_total`). Offers of a superseded session are
   never acquired.
7. Over a reduced global limit, or while the inventory is invalid, no share
   and no probe is advertised; existing runners are always advertised
   (lowering an advertisement never preempts work).

**Maximum excess admission.** At most `max_probe_slots` jobs are admitted
(assigned by GitHub) beyond free physical capacity across all scale sets,
plus commitments made before capacity was consumed elsewhere, which drain as
outstanding polls return. With the previous policy the excess was one job per
scale set (48 jobs with 50 scale sets sharing 2 slots, see the regression
test). The bound relies on GitHub honouring `X-ScaleSetMaxCapacity`; the
controller cannot enforce GitHub-side scheduling, which is why the
acquisition check exists. `max_probe_slots: 0` admits nothing beyond free
capacity: a scale set whose demand is invisible then waits until free
capacity is shared with it (it is served as soon as any slot frees, by the
free-share rotation).

**Accounting freshness.** Provisioning always uses a fresh inventory (a
pass that did not take one refreshes accounting before granting). Free
shares and probes advertised by message-triggered passes between ticks use
the accounting of the latest inventory (at most one 30 s tick old): a
container created outside the controller in that window can be
over-admitted until the next tick, never over-provisioned. A poll that
returned a message keeps its capacity committed until the event loop
processed the message.

Jobs admitted by a probe wait for the next freed slot, which the job-first
round-robin grants in turn; if that takes longer than GitHub's assignment
timeout the assignment is cancelled and the job requeued (logged as a
`canceled` job completion; the live saturation test records them).

## Container ownership and isolation

Every runner container carries the full ownership identity:

| Label | Value |
| - | - |
| `io.github-runner-autoscaler.managed` | `true` |
| `io.github-runner-autoscaler.instance` | `CONTROLLER_INSTANCE_ID` |
| `io.github-runner-autoscaler.scale-set-local-id` | the scale set `id` |
| `io.github-runner-autoscaler.github-url` | normalised registration scope (lower-case URL) |
| `io.github-runner-autoscaler.scale-set-id` | remote scale set ID (once resolved) |
| `io.github-runner-autoscaler.scale-set-name` | remote scale set name |
| `io.github-runner-autoscaler.runner-name` | runner name (`runner-<uuid>`, unique on the daemon) |

Ownership is a strict classification (`docker.ClassifyLabels`); missing
labels are never accepted because other labels match:

| Class | Condition | Treatment |
| - | - | - |
| owned | managed, instance, local ID, normalised scope, remote scale set ID equal to the resolved (or, before resolution, the persisted) ID, scale set name (case-insensitive), runner name | tracked, counted, may be removed |
| legacy (adopter only) | no local ID AND no scope label, remote ID and name of the 1.x scale set, runner name | as owned / unverified |
| unverified | everything matches but the remote identity is not known yet (neither resolved nor recorded in state) | tracked and counted, **never removed** until the identity is established |
| conflict / quarantine | claims a scale set but a label is missing or contradicts it (also a current-format container without a local ID: never treated as legacy), claimed by several scale sets, or labelled for an unconfigured scale set | counted globally, never removed, never adopted |

- Removal re-inspects the container and requires the owned class.
  Unmanaged containers and containers of other instances are never touched.
- Containers are only created with the resolved remote identity, so a
  current-format container always carries it.
- Deregistration always uses the scale set's own scoped client, only with a
  verified remote ID (the resolved one, or one GitHub reported deleted), and
  GitHub confirms the identity belongs to it.
- At startup any container that cannot be attributed refuses startup with
  an actionable list (nothing is removed). At runtime it is quarantined:
  counted against the global limit, `scheduler` readiness drops, and
  provisioning of the scale set it claims (if any) stops while other scale
  sets continue within the remaining capacity. Manual recovery:
  [operations](operations.md#quarantined-containers).
- Runners never receive the Docker socket, controller state or credentials
  (unchanged hardened profile).

**Networking.** Runners of all scale sets use the daemon's default bridge
network, as in single-scale-set deployments: a job could reach network
services that a job of another repository exposes on its runner. Separate
per-scale-set networks were evaluated; they would add isolation between
repositories but not against the shared daemon, kernel and resource budget,
and are not part of this release. Treat co-hosted repositories as one trust
domain (see [limitations](#security-and-resource-limitations)).

## Persistent state and recovery

State file version 2 (`STATE_DIR/state.json`):

```json
{
  "version": 2,
  "instance_id": "docker-ci-01",
  "scale_sets": {
    "repo-a": {
      "github_url": "https://github.com/xmrflipflop/repo-a",
      "scale_set_name": "docker-ci",
      "scale_set_id": 12345,
      "runners": [{"name": "runner-…", "container_id": "…", "job_id": "…", "phase": "running"}],
      "pending_deregistrations": ["runner-…"]
    }
  }
}
```

Provisioning records are written (fsynced, atomic rename) before GitHub or
Docker are called; cleanup and deregistration intents before their side
effects. Startup order:

1. take the state directory lock (before the file is read);
2. load the state (a file written by a newer controller is refused, never
   overwritten; a file of another instance that still references runners is
   refused);
3. take ONE Docker inventory and classify every container against the
   configured identities, verified against the remote identities recorded
   in state (startup makes no GitHub call);
4. ownership checks across Docker and state (below); anything that cannot be
   attributed refuses startup;
5. per scale set: reconcile persisted records against its share of the same
   inventory, restore job IDs, resume cleanup (verified containers only) and
   pending deregistrations (once the remote identity is resolved), hold
   unresolved provisioning intents;
6. restore global accounting from the same inventory;
7. only then start sessions and scheduling, so global capacity accounting is
   complete before the first provisioning decision.

**Session generations.** Every new message session starts a generation and
invalidates the scale set's cached demand: until its initial statistics were
processed by the event loop, the scale set's demand is unknown, so another
scale set's scheduling pass can neither provision nor retire for it from the
previous session's statistics, and it is not reported healthy. Delayed
messages of a superseded session never update demand or acquire jobs (their
job started/completed events are still applied). Physical runners and
provisioning records are untouched by session changes.

**Replaced remote scale sets.** After a session of a resolved scale set
fails, the controller asks GitHub whether the cached remote scale set still
exists (`GetRunnerScaleSetByID`). Only a definitive answer (HTTP 404, an
empty response, or another name under that ID) invalidates the identity;
network, authentication and rate-limit errors never do. An invalidated scale
set becomes unhealthy, stops provisioning and admission, keeps its runners
counted, and re-resolves the configured scale set (which, like at startup,
creates it when absent). If the new remote ID differs while runners or
pending deregistrations of the old identity remain, resolution fails closed
and is retried; once they drained (identities of the deleted scale set are
deregistered against it), the empty scale set adopts the replacement.

**State persistence failures.** Operations are classified by durability
requirement (see [architecture](architecture.md#state-persistence-failure-policy)):
provisioning, identity bindings (resolution, adopting a replacement) and the
legacy migration never proceed without a durable write; confirmed-safe
cleanup (container removal, ownership-checked deregistration) proceeds,
because the older on-disk record still drives recovery. Any failed write
marks state unhealthy at once (`state` readiness, `state_healthy 0`) and
blocks provisioning until a write succeeds again.

## Adding, draining and removing scale sets

Live reload is not supported: edit `config.yaml`, run `validate-config`, then
recreate the controller (`docker compose up -d`). Restarting the controller
never requires restarting the rootless daemon, and running jobs survive it.

- **Add** an entry: it is validated, its remote scale set is discovered or
  created, its session starts, and it joins global scheduling.
- **Change capacity**: new limits apply to future provisioning. Running jobs
  are never terminated; excess idle runners are retired safely; temporary
  over-capacity is reported and blocks provisioning until resolved.
- **Remove** an entry — drain first:
  1. set `max_runners: 0` and `min_idle_runners: 0` for the scale set and
     recreate the controller (it advertises zero capacity, provisions
     nothing, retires idle runners, lets running jobs finish);
  2. wait until it owns no runners
     (`github_runner_autoscaler_scale_set_physical_runners{scale_set="<id>"} 0`,
     or no container with label `io.github-runner-autoscaler.scale-set-local-id=<id>`);
  3. delete the entry and recreate the controller. Its empty state section
     is dropped. The remote scale set is never deleted automatically; delete
     it in GitHub if no longer needed.

  If the entry is removed while state or Docker still show runners of it,
  the controller **refuses to start** and lists them with these instructions.
  Nothing is removed, nothing is provisioned.
- **Change identity** (`id`, `github_url` or `name` of a scale set that owns
  runners): refused at startup, because ownership is never transferred
  silently. Drain the old entry and add a new one with a new `id`. If the
  remote scale set was deleted and recreated in GitHub (new remote ID) while
  the scale set still owns runners, that scale set stays unresolved (logged,
  `scale_sets.<id>.error` in `/readyz`) until its runners are drained; the
  other scale sets are unaffected.

## Migrating from environment configuration

Existing single-scale-set deployments keep working without changes: when
`CONFIG_FILE` is unset, the legacy variables are translated into the same
model with one scale set whose local ID is `default` (`adopt_legacy_runners`
implied), the global limits equal to `MAX_RUNNERS` and
`MAX_CONCURRENT_PROVISIONING`, and the 1.x message session owner. On the
first start the version 1 state is migrated to version 2 and 1.x runner
containers (which carry no local ID) are adopted. Running jobs are
preserved. If an adopted container's remote scale set ID label does not match
the scale set the configuration resolves to, the scale set stays unresolved
(fail closed, reported in `/readyz`) instead of acting on another scale set's
runner.

To move to a configuration file:

1. Write `config.yaml` with the existing scale set (same `github_url`,
   `name`, labels and runner group) and either `id: default` or
   `adopt_legacy_runners: true`. Add other scale sets as needed.
2. Mount the file and set `CONFIG_FILE`; **remove** the legacy variables
   from the controller environment (they are rejected with `CONFIG_FILE`).
   The [multi-scale-set example](../examples/multi-scale-set/README.md) is a
   ready Compose file; reuse the same volumes (state and socket) if you
   switch Compose projects, or keep your existing project and change only the
   controller service.
3. `validate-config`, then recreate the controller.

Without an adopter, legacy state or containers make startup fail closed with
instructions; they are never discarded. See [upgrades.md](upgrades.md) for
rollback.

## Observability

Logs: every entry of a scale set carries `scale_set=<id>`.

Metrics (when `METRICS_ADDR` is set), labelled only by configured scale set
IDs and fixed enumerations, never by job IDs, runner names or tokens:

| Metric | Meaning |
| - | - |
| `github_runner_autoscaler_global_max_runners` | configured global limit |
| `…_global_physical_runners`, `…_global_available_capacity` | physical runners (all scale sets) and remaining capacity (negative when over) |
| `…_global_provisioning_reservations` | unresolved provisioning |
| `…_global_pending_job_demand`, `…_global_active_jobs` | assigned jobs without a runner; runners executing jobs |
| `…_global_over_capacity_runners`, `…_global_unattributed_containers`, `…_global_quarantined_containers` | over-capacity; containers no tracker represents (quarantined + untracked); quarantined containers |
| `…_global_inventory_valid`, `…_state_healthy`, `…_state_write_failures_total` | latest Docker inventory succeeded; persistent state writable |
| `…_admission_advertised_capacity`, `…_admission_outstanding_poll_capacity` | sum of advertised capacities; sum of capacities of outstanding long polls |
| `…_admission_assigned_unserved_jobs`, `…_admission_committed`, `…_admission_budget`, `…_admission_excess` | jobs GitHub counts as assigned (`TotalAssignedJobs`) beyond the runners that exist or are being created for them (assigned, not necessarily acquired: GitHub counts a job as assigned before it is acquired); commitments beyond base; free capacity + probe budget; commitments beyond the budget |
| `…_admission_probe_slots`, `…_admission_probe_slots_max` | probes advertised; configured budget |
| `…_event_loop_operation_seconds{kind}`, `…_event_loop_queue_wait_seconds`, `…_event_loop_backlog` | event-loop latency (kind: message, tick, control), wait before an operation ran, operations waiting |
| `…_scheduler_passes_total`, `…_scheduler_grants_total`, `…_scheduler_yields_total`, `…_scheduler_failures_total`, `…_scheduler_blocked_job_demand` | scheduler decisions and failures |
| `…_scale_sets_configured`, `…_scale_sets_healthy` | scale set health summary |
| `…_scale_set_max_runners{scale_set}`, `…_scale_set_desired_runners{scale_set}`, `…_scale_set_physical_runners{scale_set}` | per scale set capacity |
| `…_scale_set_runners{scale_set,phase}` | running, idle, provisioning, unknown, cleaning |
| `…_scale_set_assigned_jobs{scale_set}`, `…_scale_set_advertised_capacity{scale_set}` | demand and advertised capacity |
| `…_scale_set_github_session_healthy{scale_set}`, `…_scale_set_resolved{scale_set}` | GitHub session health |
| `…_scale_set_provisioning_failures_total`, `…_scale_set_cleanup_failures_total`, `…_scale_set_github_api_failures_total`, `…_scale_set_reconciliation_failures_total`, `…_scale_set_jobs_completed_total` | per scale set counters |
| `…_scale_set_last_successful_reconciliation_unixtime`, `…_scale_set_pending_deregistrations` | reconciliation and identity cleanup |
| `…_scale_set_demand_known`, `…_scale_set_probe`, `…_scale_set_outstanding_poll_capacity`, `…_scale_set_assigned_unserved_jobs`, `…_scale_set_quarantined_containers`, `…_scale_set_declined_job_offers_total` | per scale set admission and quarantine |
| `…_scale_set_late_creations_total{scale_set}` | containers of timed-out creations that appeared after their reservation was released (temporary over-capacity, see [physical capacity accounting](#physical-capacity-accounting)) |

The 1.x metric names (`desired_runners`, `idle_runners`, …) remain, now as
totals across scale sets.

`/readyz` (unchanged endpoint, 200/503):

```json
{
  "live": true,
  "ready": true,
  "degraded": true,
  "details": {"configuration": true, "docker": true, "event_loop": true,
              "state": true, "scheduler": true, "scale_sets": true},
  "scale_sets": {
    "repo-a": {"scale_set_resolved": true, "github_session": true},
    "repo-b": {"scale_set_resolved": false, "github_session": false,
               "error": "scale set registration failed: …"}
  }
}
```

- `ready` requires startup completion, Docker, the event loop, state writes,
  complete capacity accounting (`scheduler`) and at least one healthy scale
  set (`scale_sets`).
- `degraded` reports that some scale set is unhealthy while the controller is
  ready; healthy scale sets keep operating. One unavailable repository never
  makes the controller unready or restart it.
- Legacy environment mode also reports the 1.x `github_session` detail.

## Troubleshooting

| Symptom | Cause and action |
| - | - |
| `CONFIG_FILE is set, but legacy scale set variables are also set (…)` | Remove those variables from the controller environment. |
| `refusing to start: runner ownership cannot be established unambiguously` | A removed or re-identified scale set, 1.x runners without an adopter, or containers with incomplete/conflicting ownership labels. Follow the listed instructions (restore the entry with `max_runners: 0` and drain; set `adopt_legacy_runners`; [quarantined containers](operations.md#quarantined-containers)). |
| `/readyz` `degraded: true`, `scale_sets.<id>.error` | That scale set cannot reach GitHub (credentials, installation access, permissions, label drift of an existing scale set). It retries with backoff; the others are unaffected. |
| A scale set never gets runners while others do | Check its `…_scale_set_assigned_jobs` (GitHub assigned nothing: label/`runs-on` mismatch) and `…_scale_set_advertised_capacity`; `max_runners: 0` drains it. |
| `physical runners exceed the global limit (reduced configuration)` | Expected after lowering a limit; it resolves as running jobs finish. |
| `container quarantined: ownership cannot be verified` | A container of this instance with an unknown local ID, incomplete or conflicting labels appeared at runtime. It holds global capacity, blocks provisioning of the scale set it claims (others continue) and is never touched automatically: [operations](operations.md#quarantined-containers). |
| `remote scale set no longer exists` | Deleted or recreated in GitHub; re-resolved automatically, a replacement is adopted once the old runners drained. |
| `Docker inventory failed` / `persistent state write failed` | Provisioning and new admission are paused until the daemon answers / the state is writable again; running jobs are preserved. |

## Security and resource limitations

- All scale sets share one daemon, its aggregate CPU, memory and PID budget,
  its default bridge network and the host kernel. In aggregate mode one
  repository's jobs can consume resources another repository's jobs need.
  `global.max_runners` limits the number of runners, not their resource use;
  per-runner limits need strict mode ([configuration.md](configuration.md)).
- Separate scale sets are operational separation, not hostile-tenant
  isolation. Use separate deployments (separate daemons, ideally separate
  hosts) for workloads of materially different trust levels.
- The privileged outer rootless DinD container remains an architectural
  limitation ([threat-model.md](threat-model.md)).
