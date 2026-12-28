# Configuration reference

The controller validates everything before creating any external resource
and fails closed on ambiguous or unsafe values. There are no configurable
switches for disabling basic runner hardening.

Two configuration modes share one implementation:

| `CONFIG_FILE` | Scale sets, authentication, capacity | Shared infrastructure |
| - | - | - |
| unset (default) | One scale set from the environment variables in the **GitHub**, **Scale set**, **Capacity** and **Runner lifecycle** sections below (local scale set ID `default`). | Environment |
| set, e.g. `/etc/autoscaler/config.yaml` | Any number of scale sets from the versioned YAML file: see [multi-scale-set.md](multi-scale-set.md) for the complete schema, default inheritance and validation rules. | Environment |

With `CONFIG_FILE` set, the single-scale-set variables (`GITHUB_URL`,
`GITHUB_APP_CLIENT_ID`, `GITHUB_APP_INSTALLATION_ID`,
`GITHUB_APP_PRIVATE_KEY_FILE`, `GITHUB_APP_TOKEN_FILE`, `SCALESET_NAME`,
`SCALESET_LABELS`, `RUNNER_GROUP`, `MIN_IDLE_RUNNERS`, `MAX_RUNNERS`,
`MAX_CONCURRENT_PROVISIONING`, `RUNNER_REGISTRATION_TIMEOUT`,
`RUNNER_IDLE_TIMEOUT`, `RUNNER_MAX_LIFETIME`) and `ALLOW_PAT_AUTH=true` are
rejected instead of being merged or ignored. Every other variable below is a
shared infrastructure setting used in both modes.

## GitHub configuration

| Variable | Default | Description |
| - | - | - |
| `GITHUB_URL` | — (required) | Scale set registration URL: `https://<host>/<org>` or `https://<host>/<owner>/<repo>` (github.com, GHE.com or GitHub Enterprise Server). Must be HTTPS. Enterprise-level (`/enterprises/...`) registration is rejected. |
| `GITHUB_APP_CLIENT_ID` | — | GitHub App client ID (App ID also works). |
| `GITHUB_APP_INSTALLATION_ID` | — | GitHub App installation ID (positive integer). |
| `GITHUB_APP_PRIVATE_KEY_FILE` | — | Path to the mounted PEM private key file. The key is read directly from the file; it is never a CLI argument, never embedded in an environment variable, never written to a temp file, never logged, never passed to runners. |
| `ALLOW_PAT_AUTH` | `false` | Opt-in for personal access token authentication. Disabled by default; when enabled, a security warning is logged and the token is never exposed to runners. |
| `GITHUB_APP_TOKEN_FILE` | — | Path to a mounted file containing a PAT (only when `ALLOW_PAT_AUTH=true`). |

## Scale set configuration

| Variable | Default | Description |
| - | - | - |
| `SCALESET_NAME` | `docker-ci` | Name of the scale set. Created if absent; discovered and reused otherwise. Never deleted automatically. |
| `SCALESET_LABELS` | (scale set name) | Comma-separated labels for workflow targeting. |
| `RUNNER_GROUP` | `Default` | Runner group the scale set belongs to. |
| `CONTROLLER_INSTANCE_ID` | `docker-ci-01` | Stable instance identifier used for ownership labels, state and reconciliation (shared infrastructure setting in both modes). Unique per controller deployment; never run two controllers for the same scale set or with the same instance ID on one daemon, and never change it while runners exist. |

## Capacity

| Variable | Default | Description |
| - | - | - |
| `MIN_IDLE_RUNNERS` | `0` | Warm pool size. Default scales to zero when idle. |
| `MAX_RUNNERS` | `2` | Limit on runner containers that exist or may exist (see below for the one documented exception). |
| `MAX_CONCURRENT_PROVISIONING` | `2` | Maximum runners provisioned per scaling pass, including unresolved (ambiguous) creations. |

Desired capacity: `min(MAX_RUNNERS, assigned_jobs + MIN_IDLE_RUNNERS)`,
computed from GitHub's authoritative statistics.

Job admission (what GitHub may assign) is bounded separately: the capacity
advertised to GitHub never exceeds free physical capacity plus the global
probe budget, `global.admission.max_probe_slots` in the configuration file
(default `1`, `0` = nothing beyond free capacity, at most
`global.max_runners`); legacy environment mode uses the default. See
[multi-scale-set.md](multi-scale-set.md#job-admission-and-advertised-capacity).

`MAX_RUNNERS` bounds the *physical* runner count: runners being provisioned
(including creations whose Docker response was lost), idle and running
runners, and runners being cleaned up or in an unknown state whose container
still exists. Capacity is released only after a container's removal is
confirmed. Containers recovered after a restart whose state cannot be
established therefore still count against the limit. A creation whose
Docker response was lost holds its slot for a bounded window (4 minutes and
two inventories); a container the daemon creates after that is adopted and
counted, but exceeds the limit until it is retired
([residual risk](multi-scale-set.md#physical-capacity-accounting)).

## Images

| Variable | Default | Description |
| - | - | - |
| `CONTROLLER_IMAGE` | — | This controller's image (deployment concern; set in Compose). |
| `RUNNER_IMAGE` | — (required) | Official runner image. Must include an immutable `@sha256:` digest when `REQUIRE_RUNNER_IMAGE_DIGEST=true`. |
| `DIND_IMAGE` | — | Rootless DinD image (deployment concern; set in Compose). |

## Docker API

| Variable | Default | Description |
| - | - | - |
| `DOCKER_HOST` | `unix:///run/ci-docker/docker.sock` | Dedicated daemon endpoint. Unix socket only, or a remote endpoint with mutual TLS. Plaintext `tcp://` is rejected. No automatic fallback to other endpoints. |
| `REQUIRE_ROOTLESS_DOCKER` | `true` | Refuse to start unless the daemon identifies as rootless. |
| `DOCKER_TLS_VERIFY` | — | Required (`1`) for remote (`tcp://`/`tls://`) endpoints. Enables certificate verification. |
| `DOCKER_CERT_PATH` | — | Directory containing `ca.pem`, `cert.pem` and `key.pem` for remote endpoints. `DOCKER_TLS_CERTDIR` is also honoured. |

Remote Docker endpoints require mutual TLS with certificate authority and
hostname verification; the conventional `DOCKER_TLS_VERIFY` and
`DOCKER_CERT_PATH` environment variables are used. Certificate verification
is never disabled and plaintext TCP is never accepted.

## Security policy

| Variable | Default | Description |
| - | - | - |
| `REQUIRE_RUNNER_IMAGE_DIGEST` | `true` | Enforce immutable digest references for the runner image. |
| `ALLOW_PAT_AUTH` | `false` | See above. |

## Runner lifecycle

| Variable | Default | Description |
| - | - | - |
| `RUNNER_REGISTRATION_TIMEOUT` | `5m` | How long GitHub may continuously report a provisioning or unknown runner as not connected (identity offline or absent) and not busy before it is removed and its identity deregistered. A failed status lookup restarts the window; removal needs a fresh offline/absent report. |
| `RUNNER_IDLE_TIMEOUT` | `10m` | Idle runners beyond this are retired (scale-to-zero) after GitHub confirms they are not busy and they were withdrawn from scheduling; busy or uncertain runners are kept. |
| `RUNNER_MAX_LIFETIME` | `6h` | Maximum runner lifetime. Running jobs are deferred, not killed; idle runners are retired as for `RUNNER_IDLE_TIMEOUT`. |
| `SHUTDOWN_TIMEOUT` | `45s` | Graceful shutdown deadline for draining. |

## Resource limits

Aggregate limits (enforced by Compose on the DinD container; `DIND_MEMORY`
sets both `mem_limit` and `memswap_limit`, so the budget includes no swap):

| Variable | Default |
| - | - |
| `DIND_CPUS` | `4` |
| `DIND_MEMORY` | `8g` |
| `DIND_PIDS` | `2048` |

Controller limits:

| Variable | Default |
| - | - |
| `CONTROLLER_CPUS` | `1` |
| `CONTROLLER_MEMORY` | `512m` |
| `CONTROLLER_PIDS` | `128` |

Per-runner limits:

| Variable | Default | Description |
| - | - | - |
| `RUNNER_RESOURCE_LIMIT_MODE` | `aggregate` | `aggregate` or `strict` (see below). |
| `RUNNER_MEMORY_MIB` | `0` | Required (>0) in strict mode. |
| `RUNNER_NANO_CPUS` | `0` | Required (>0) in strict mode. |
| `RUNNER_PIDS_LIMIT` | `0` | Required (>0) in strict mode. |

### Enforcement modes

**aggregate** — relies on the verified outer DinD resource budget. Individual
runners do **not** have independently enforced limits; one runner may consume
resources intended for others. This is the default and is documented as such.
The budget is enforced by the kernel on the DinD container's cgroup; the
`Resource limits` workflow (`.github/workflows/resource-limits.yaml`) shows
an over-budget allocation in a nested container being OOM-killed, nested
busy loops held to the CPU budget, and the nested daemon staying healthy.

**strict** — requires per-runner cgroup enforcement through the Docker API
and refuses to provision runners when enforcement is unavailable. It never
silently omits requested limits. The memory limit includes no swap
(`MemorySwap` equals `Memory`).

Strict mode is **not available with the default rootless DinD deployment**:
the nested rootless daemon gets no delegated cgroup controllers and reports
no memory/swap limit support, so the controller refuses to start (verified
by `TestStrictModeResourceLimits` in the integration gate). It works with an
external rootless daemon whose systemd user instance has the `memory`, `cpu`
and `pids` controllers delegated
(`Delegate=cpu cpuset io memory pids` in a `user@.service` drop-in; see
<https://rootlesscontaine.rs/getting-started/common/cgroup2/>). The
`Resource limits` workflow runs that setup and proves, under load, that an
over-limit allocation is OOM-killed without swapping, forks are denied at
the PID limit and busy loops are throttled to the CPU quota. At
startup the controller checks daemon capability flags (`SwapLimit`,
`CPUCfsPeriod`/`CPUCfsQuota`, `PidsLimit`) and then runs a disposable probe
container from the runner image, with the exact runner security profile and
limits, that reads the memory, swap, CPU and PID limits the kernel actually
applies from its own cgroup (v2 or v1). The limits recorded in the daemon's container
configuration are not accepted as evidence: a nested daemon without cgroup
delegation records them without enforcing them. If any limit is missing or
differs, the controller refuses to start and names the unenforced resource.
The probe image is pulled first if absent, the probe is labelled
`managed=false` and it is always removed.

## Observability

| Variable | Default | Description |
| - | - | - |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. |
| `LOG_FORMAT` | `json` | `json` (default) or `text`. Structured JSON by default. |
| `METRICS_ADDR` | (empty) | When set, enables the metrics endpoint. Bind to loopback or a firewalled address; metrics are never published by default. |
| `HEALTH_ADDR` | `127.0.0.1:8080` | Liveness/readiness endpoint address inside the controller's network namespace. |
| `STATE_DIR` | (empty) | Directory for minimal reconciliation state. Empty means ephemeral mode. Holds `controller.lock`, which only stops two controllers on the same host sharing this directory; it is not distributed scale set ownership or leader election (run one controller per scale set). |

## Validation commands

```bash
# Sanitised configuration dump (no secrets) and validation.
github-runner-autoscaler validate-config

# Runtime preflight: Docker connectivity, rootless mode, API version,
# runner image availability and digest enforcement.
github-runner-autoscaler preflight
```

Both exit non-zero with actionable, redacted error messages.