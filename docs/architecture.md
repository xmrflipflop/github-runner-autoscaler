# Architecture

## Components

```text
cmd/github-runner-autoscaler   CLI entrypoint: run, validate-config, preflight, --version
internal/config                typed environment configuration + validation (fails closed)
internal/security              secret redaction registry + redacting slog handler
internal/github                Scale Set SDK wrapper: auth, scale set ensure, JIT configs
internal/docker                hardened runner provisioner (Docker API)
internal/reconcile             lifecycle state machine, capacity policy, expiry, recovery
internal/controller            orchestration: listener loop, scaling, draining, metrics
internal/state                 minimal atomic reconciliation state (no secrets)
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
semantics. `MAX_RUNNERS` bounds the physical runner count
(`Tracker.Physical`): provisioning records, including creations whose
outcome is ambiguous, idle and running runners, and cleaning or unknown
records that still reference a container. Only records confirmed to hold no
container are excluded, so duplicate messages, retries, failed removals and
recovered containers of unknown state cannot push the number of containers
past the limit. The SDK's `X-ScaleSetMaxCapacity` mechanism is used through
the listener's `MaxRunners` configuration.

## Event loop

A single controller event loop makes every lifecycle decision. Listener
messages and reconciliation ticks (every 30 seconds) are processed strictly
one at a time, so provisioning, adoption, cleanup and capacity decisions are
totally ordered. The runner tracker hands out copies, never live references.
Each tick, independent of GitHub messages:

1. reconciles Docker state: exited and vanished runners, ambiguous creations
   (matched by runner-name label), untracked managed containers (adopted as
   unknown); running runners whose container exited are given a bounded
   grace window for the (possibly lost) GitHub completion event and are
   cleaned up when it expires;
2. confirms runner registration with GitHub for containers that started but
   were never authoritatively confirmed (a started container is not proof of
   registration); confirmed runners become idle and schedulable;
3. retries every pending cleanup on a bounded per-runner backoff, including
   containers that are still running;
4. applies idle, lifetime, registration and retention timers;
5. re-runs capacity reconciliation from the last authoritative statistics,
   so failed provisioning is retried without a new GitHub message.

On shutdown the loop is stopped and joined before drain and the final state
write. Recoverable Docker failures are never returned to the listener: in
the Scale Set client an error from `Scale` stops the listener.

## Runner lifecycle

```text
Requested -> Provisioning -> Registered/Idle -> Running -> Completed -> Cleaning -> Removed
                     \------------> Failed <-----------/
```

- A runner executes exactly one job; `running -> idle` is an invalid
  transition and is rejected.
- Completed runners are removed, never restarted for another job.
- Failed and abandoned runners are reconciled on the next pass.
- A Docker container start is **not** proof of GitHub registration. New
  runners stay in *provisioning* (holding capacity) until GitHub
  authoritatively confirms registration (a registration lookup or a job
  event); runners that never confirm are removed at
  `RUNNER_REGISTRATION_TIMEOUT`.
- Runners whose state cannot be established (for example containers
  recovered after a restart, or persisted *idle* records that no
  authoritative source confirms) are tracked as *unknown*. They are never
  classified from container age or start time and never removed by timers;
  only a GitHub job event or a confirmed container exit resolves them.
- A runner tracked as *running* whose container exited is preserved while
  its GitHub completion event may still arrive, but only within a bounded
  grace window: the exit is timestamped once and the runner is cleaned up
  when the window expires without the event.
- Idle runners past `RUNNER_IDLE_TIMEOUT` and runners past
  `RUNNER_MAX_LIFETIME` are reaped (running jobs are deferred, not killed).

## Restart reconciliation

On startup the controller:

1. validates configuration and dependencies,
2. discovers or recovers the intended scale set (never recreates it),
3. establishes controller ownership (instance label),
4. discovers containers carrying its ownership labels,
5. reconciles Docker state with GitHub runner/job state,
6. re-adopts healthy runners (idempotent),
7. removes confirmed stale/exited containers,
8. resumes autoscaling.

Where runner state cannot be determined safely, containers are retained and
retried rather than deleted. Healthy active jobs survive normal controller
restarts.

## Persistence

Only minimal non-secret state is persisted (`STATE_DIR`): runner names,
container IDs, phases and timestamps. Writes are atomic (temp file +
rename). Corrupt or foreign state is ignored rather than trusted. Without
`STATE_DIR` the controller runs ephemeral and relies solely on Docker
ownership labels plus GitHub state for recovery.

## Backend abstraction

The core autoscaling logic depends on two small interfaces
(`RunnerProvisioner`, `JITConfigProvider`) rather than on Docker or the
Scale Set SDK directly, allowing additional infrastructure backends to be
supported without reworking the controller. Docker remains the only
implemented backend.