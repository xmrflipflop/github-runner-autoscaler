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
| `global.max_runners` | int > 0 | required | Hard limit on runner containers that exist or may exist across all scale sets. |
| `global.max_concurrent_provisioning` | int > 0 | `2` | Limit on unresolved provisioning (records in the provisioning phase) across all scale sets. |
| `global.scheduling` | string | `round-robin` | Scheduling policy; only `round-robin`. |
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
- Each scale set gets its own scoped Scale Set SDK client (the SDK binds a
  client to one configuration URL). Installation-token caches used for runner
  status lookups are shared only between scale sets with the same API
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

"Physical" counts every runner container that exists or may exist:
provisioning records (including ambiguous creations whose Docker response was
lost), registered idle runners, running jobs, unknown recovered runners,
cleanup-pending containers, and managed containers that belong to no
configured scale set. Capacity is released only after Docker confirms a
container is absent. A scale set whose GitHub session failed keeps its
runners counted.

Reservation is atomic across scale sets: the scheduling pass runs inside the
single event loop and each grant immediately becomes a persisted provisioning
record that counts as physical. There is no separate reservation counter, so
nothing can be double-counted when a provisioning record turns into a
container, and nothing leaks when provisioning fails (the record follows the
existing failure rules: released when confirmed absent, held while
ambiguous).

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

## Job acquisition and advertised capacity

Each message session tells GitHub how many jobs its scale set can run
(`maxCapacity`, sent as `X-ScaleSetMaxCapacity` on every poll); GitHub
assigns at most that many jobs to the scale set, and a job assigned but not
picked up in time is cancelled and requeued (up to three times). Advertising
the whole global capacity to every session would let GitHub assign more jobs
than the controller can run. Instead, after every scheduling pass the
controller sets each session's capacity with the supported
`listener.SetMaxRunners`:

```text
advertised(S) = min(S.max_runners,
                    runners of S that can serve a job
                    + S's round-robin share of the free global capacity
                    (or 1 probe slot when S has room but no share))
```

- The shares of free capacity never sum to more than the free capacity.
- A scale set blocked behind busy ones advertises one probe slot so GitHub
  assigns it a waiting job; without it, its demand would never become visible
  and it could starve. Over-advertisement is therefore bounded by one job per
  such scale set; that job waits for the next freed slot, which the
  round-robin scheduler grants in turn.
- A changed value takes effect on the session's next poll, so a long poll
  already in flight still uses the previous value.
- The controller acquires the jobs GitHub offers a session (as before); the
  offer is already bounded by the capacity that session advertised.
- Session failures leave no stale reservations: reservations are runner
  records, not session state. A replaced session continues with the scale
  set's existing runners.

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

- A scale set lists and removes only containers with its local ID, a matching
  scope, and (once resolved) a matching remote scale set ID. The remote
  numeric ID alone is never trusted: identical IDs in different scopes are
  told apart by the local ID and scope labels.
- Removal re-inspects the container and refuses any ownership mismatch.
  Unmanaged containers and containers of other instances are never touched.
- Deregistration always uses the scale set's own scoped client and verifies
  the identity belongs to that scale set's remote ID.
- Containers of a removed or unknown scale set stay counted against the
  global limit; startup refuses to run with them
  ([removing scale sets](#adding-draining-and-removing-scale-sets)), and one
  appearing at runtime blocks provisioning and drops `scheduler` readiness.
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
3. ownership checks across Docker and state (below);
4. per scale set: reconcile persisted records against Docker containers,
   restore job IDs, resume cleanup and pending deregistrations;
5. only then start sessions and scheduling, so global capacity accounting is
   complete before the first provisioning decision.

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
| `…_global_over_capacity_runners`, `…_global_unattributed_containers` | over-capacity after a reduced limit; containers of no configured scale set |
| `…_scheduler_passes_total`, `…_scheduler_grants_total`, `…_scheduler_yields_total`, `…_scheduler_failures_total`, `…_scheduler_blocked_job_demand` | scheduler decisions and failures |
| `…_scale_sets_configured`, `…_scale_sets_healthy` | scale set health summary |
| `…_scale_set_max_runners{scale_set}`, `…_scale_set_desired_runners{scale_set}`, `…_scale_set_physical_runners{scale_set}` | per scale set capacity |
| `…_scale_set_runners{scale_set,phase}` | running, idle, provisioning, unknown, cleaning |
| `…_scale_set_assigned_jobs{scale_set}`, `…_scale_set_advertised_capacity{scale_set}` | demand and advertised capacity |
| `…_scale_set_github_session_healthy{scale_set}`, `…_scale_set_resolved{scale_set}` | GitHub session health |
| `…_scale_set_provisioning_failures_total`, `…_scale_set_cleanup_failures_total`, `…_scale_set_github_api_failures_total`, `…_scale_set_reconciliation_failures_total`, `…_scale_set_jobs_completed_total` | per scale set counters |
| `…_scale_set_last_successful_reconciliation_unixtime`, `…_scale_set_pending_deregistrations` | reconciliation and identity cleanup |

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
| `refusing to start: runner ownership cannot be established unambiguously` | A removed or re-identified scale set, or 1.x runners without an adopter, still own runners. Follow the listed instructions (restore the entry with `max_runners: 0` and drain; set `adopt_legacy_runners`). |
| `/readyz` `degraded: true`, `scale_sets.<id>.error` | That scale set cannot reach GitHub (credentials, installation access, permissions, label drift of an existing scale set). It retries with backoff; the others are unaffected. |
| A scale set never gets runners while others do | Check its `…_scale_set_assigned_jobs` (GitHub assigned nothing: label/`runs-on` mismatch) and `…_scale_set_advertised_capacity`; `max_runners: 0` drains it. |
| `physical runners exceed the global limit (reduced configuration)` | Expected after lowering a limit; it resolves as running jobs finish. |
| `managed container belongs to no configured scale set` | A container with this instance ID but an unknown local ID appeared; provisioning is blocked until it is removed or its scale set is configured again. |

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
