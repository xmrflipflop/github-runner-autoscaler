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
semantics. In-flight provisioning operations are counted so duplicate
messages, concurrent reconciliation and retries cannot cause uncontrolled
runner creation. The SDK's `X-ScaleSetMaxCapacity` mechanism is used through
the listener's `MaxRunners` configuration.

## Runner lifecycle

```text
Requested -> Provisioning -> Registered/Idle -> Running -> Completed -> Cleaning -> Removed
                     \------------> Failed <-----------/
```

- A runner executes exactly one job; `running -> idle` is an invalid
  transition and is rejected.
- Completed runners are removed, never restarted for another job.
- Failed and abandoned runners are reconciled on the next pass.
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