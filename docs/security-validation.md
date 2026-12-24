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

`examples/rootless-dind/verify.sh` inspects the deployed infrastructure:

- Compose configuration valid, no `build:` directives.
- Controller: non-root, unprivileged, read-only filesystem, no added
  capabilities, drops ALL, `no-new-privileges`, no published ports, no host
  Docker socket mount, no home-directory mounts.
- DinD: running, no published ports, private socket volume present.
- Reports the number of managed runner containers (scale-to-zero check).

It validates intended configuration and effective runtime behaviour without
dumping sensitive configuration.

### 3. External Docker inspection (trusted operator)

Checks that require trusted Docker inspection (not possible from inside an
unprivileged runner):

```bash
# Runner containers carry ownership labels and nothing else is touched.
docker ps -a --filter label=io.github-runner-autoscaler.managed=true

# No host socket inside any runner.
docker exec <runner> test ! -S /var/run/docker.sock

# Runners run as the mapped unprivileged user.
docker inspect <runner> --format '{{.Config.User}}'

# No ports published for runners.
docker inspect <runner> --format '{{.HostConfig.PortBindings}}'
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

## Ephemeral state validation

`examples/workflows/ephemeral-state-test.yaml` proves runners are ephemeral:
job 1 writes uniquely-named markers; job 2 (a different runner, because each
runner handles exactly one job) confirms the markers are absent. Complement
with external verification that container IDs differ and previous runner
containers were removed:

```bash
docker ps -a --filter label=io.github-runner-autoscaler.managed=true
# expect no containers after both jobs complete
```

## Concurrency validation

`examples/workflows/concurrency-test.yaml` dispatches more jobs than
`MAX_RUNNERS`. Externally verify during the run:

```bash
# Never exceeds MAX_RUNNERS:
docker ps --filter label=io.github-runner-autoscaler.managed=true | wc -l

# Returns to zero afterwards (MIN_IDLE_RUNNERS=0):
docker ps -a --filter label=io.github-runner-autoscaler.managed=true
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