# Threat model

This document describes the security posture of
`github-runner-autoscaler` and, critically, its **residual risks**. This
architecture reduces blast radius compared with persistent runners; it is
**not** a hostile multi-tenant sandbox and must not be represented as one.

## Assets

- The GitHub App private key (controller-only).
- Host infrastructure and unrelated workloads (e.g. Coder workspaces).
- CI job credentials issued to workflows by GitHub.
- The dedicated CI Docker daemon and its stored images.

## Threats and treatments

| Threat | Treatment |
| - | - |
| Malicious workflow code | Ephemeral, unprivileged runner containers: fresh container per job, no capabilities, `no-new-privileges`, private namespaces, no mounts, no published ports, default seccomp profile |
| Compromised third-party action | Restricted runner privileges and credentials; the runner receives only the short-lived JIT config; no controller credentials are forwarded |
| Credential exfiltration | The GitHub App key remains in the controller (read-only mount, redacted from logs); runners never see it; PAT auth is disabled by default |
| Host Docker compromise | The host's rootful Docker socket is never mounted into the controller, the DinD container or any runner |
| Nested Docker compromise | Rootless daemon and dedicated infrastructure; the nested daemon has no host socket access |
| Controller compromise | Minimal distroless image, non-root, read-only filesystem, no capabilities, restricted mounts; the controller's Docker API access is a privileged control-plane capability regardless of container user |
| Cross-job persistence | Fresh containers per job; no shared writable workspaces or tool caches; workspace is per-job and destroyed with the container |
| Supply chain compromise | Pinned dependencies (go.mod + go.sum), digest-pinned base images, signed images (Sigstore Cosign + GitHub OIDC), SBOM and provenance attestations, Renovate review flow |
| Network lateral movement | Documented and verified external network controls (see below); the Compose file publishes no ports |
| Resource exhaustion | `MAX_RUNNERS` capacity limit, per-container pids/memory budgets, aggregate DinD limits |
| Privileged DinD compromise | **Explicit residual risk** (below) |
| Shared kernel escape | **Explicit residual risk** (below) |

## Explicit residual risks

1. **The outer rootless DinD container is privileged.** Rootlesskit must
   create user and network namespaces, which standard Docker configurations
   require `privileged: true` for. A container escape from the DinD
   container compromises the host. Mitigations: the daemon runs as an
   unprivileged user inside, and the alternative
   [external rootless daemon deployment](../examples/external-rootless-docker)
   removes the privileged container entirely at the cost of separate
   infrastructure.

2. **All containers share the host kernel.** Rootless Docker reduces
   privilege exposure (container root maps to an unprivileged host user,
   device access is restricted) but is **not** VM isolation. A kernel
   vulnerability affects everything on the host.

3. **CI workloads can access their legitimately assigned job credentials.**
   Tokens granted to a workflow (e.g. `GITHUB_TOKEN`) are available to the
   job. Ephemeral execution limits persistence but does not prevent a
   malicious job from using its own credentials while it runs.

4. **Running sensitive workloads alongside hostile CI increases blast
   radius.** If Coder workspaces, developer machines or production-adjacent
   services share the host (or its network) with CI runners, a compromised
   runner can attempt to reach them. Docker bridge networks alone do not
   enforce outbound restrictions.

5. **Ephemeral execution does not protect against compromise of the
   underlying daemon or host.** If the nested daemon or host is compromised,
   runner ephemerality is irrelevant.

### Multiple scale sets in one deployment

Scale sets of different repositories or organisations managed by one
controller share the dedicated daemon, its aggregate CPU/memory/PID budget,
its default bridge network and the host kernel. Ownership labels, scoped
clients and per-scale-set state keep the controller from ever acting on one
scale set's runners through another, but they do not isolate the
workloads: a job of one repository can consume resources another
repository's jobs need (aggregate mode), and can reach network services that
a job of another repository exposes on its runner. `global.max_runners`
bounds the number of runners, not their resource use. Treat all repositories
of one deployment as one trust domain and use separate deployments (separate
daemons, ideally separate hosts or VMs) for workloads of materially
different trust levels.

## Required external network controls

The supplied Compose files do **not** enforce outbound network restrictions.
Operators must block, at the host firewall, proxy or infrastructure layer:

- Cloud instance metadata endpoints (e.g. `169.254.169.254`, fd00:ec2::254).
- Coder administration endpoints and other internal infrastructure.
- Production services and databases.
- Unapproved outbound destinations (egress filtering).

Verify these controls exist before connecting the scale set to sensitive
networks. The `verify.sh` script checks container-level invariants only.

## Unsupported workloads (by design)

The default secure runner profile intentionally does not support:

- Docker builds (no Docker socket in runners).
- Docker container actions and service containers.
- Jobs requiring sudo or host-level privileges.

The security profile is **never** weakened automatically when an
incompatible workflow runs. Operators needing those capabilities must deploy
a separate, appropriately isolated infrastructure — not relax this profile.

## Privilege escalation notes

The official runner image contains passwordless sudo for the `runner` user.
The controller's runner profile drops all capabilities and sets
`no-new-privileges`, which prevents setuid/sudo escalation; the
`security-validation.yaml` example workflow asserts this at runtime. Do not
add capabilities back to runner containers.

## Reporting

See [SECURITY.md](../SECURITY.md).