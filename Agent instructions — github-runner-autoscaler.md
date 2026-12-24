# Build github-runner-autoscaler

## 1. Objective

Create a standalone Go repository named `github-runner-autoscaler` that implements a secure, lightweight, production-oriented autoscaling controller for ephemeral GitHub Actions runners using GitHub's official Runner Scale Set Client library.

The primary deliverable is a versioned, precompiled Docker image that consumers can deploy using Docker Compose.

**Repository description:**

A security-focused autoscaling controller for ephemeral GitHub Actions runners, powered by GitHub's official Runner Scale Set Client. Docker-based execution without Kubernetes.

### Naming conventions

| Component | Name |
| - | - |
| Repository | `github-runner-autoscaler` |
| Docker image | `ghcr.io/<owner>/github-runner-autoscaler` |
| Go executable | `github-runner-autoscaler` |
| Go module | `github.com/<owner>/github-runner-autoscaler` |
| Docker Compose service | `controller` |
| Docker ownership label prefix | `io.github-runner-autoscaler` |
| Default scale set name | `docker-ci` |

The deployment must not require:

- Go or other compilers on the deployment host.

- Building custom Docker images during deployment.

- Kubernetes or Actions Runner Controller.

- myoung34/docker-github-actions-runner.

- Additional host-level services or Docker daemons.

- Inbound GitHub webhooks.

- Mounting the host's rootful Docker socket.

- Patching or forking GitHub's example controller.

The repository should prioritise security, simplicity, maintainability, operational reliability and minimal dependencies.

Although Docker is the initial execution backend, avoid unnecessarily coupling the core autoscaling logic to Docker, allowing additional infrastructure backends to be supported in the future.

## 2. Upstream references

Review the current upstream documentation and implementation before writing code.

- Scale Set Client: [https://github.com/actions/scaleset](https://github.com/actions/scaleset)

- Docker scaler example: [https://github.com/actions/scaleset/tree/main/examples/dockerscaleset](https://github.com/actions/scaleset/tree/main/examples/dockerscaleset)

- Scale Set Client releases: [https://github.com/actions/scaleset/releases](https://github.com/actions/scaleset/releases)

- Official runner: [https://github.com/actions/runner](https://github.com/actions/runner)

- Official runner Dockerfile: [https://github.com/actions/runner/blob/main/images/Dockerfile](https://github.com/actions/runner/blob/main/images/Dockerfile)

- Official runner image: `ghcr.io/actions/actions-runner`

- GitHub self-hosted runner documentation: [https://docs.github.com/en/actions/reference/runners/self-hosted-runners](https://docs.github.com/en/actions/reference/runners/self-hosted-runners)

- Docker rootless documentation: [https://docs.docker.com/engine/security/rootless/](https://docs.docker.com/engine/security/rootless/)

- Docker rootless DinD documentation: [https://docs.docker.com/engine/security/rootless/tips/](https://docs.docker.com/engine/security/rootless/tips/)

- Docker security documentation: [https://docs.docker.com/engine/security/](https://docs.docker.com/engine/security/)

Use the latest reviewed stable dependencies available at implementation time. Pin exact versions in `go.mod` and commit `go.sum`.

Do not invent SDK methods, Docker API capabilities, image tags or GitHub authentication requirements. Verify them against the selected upstream versions.

Use the official Docker example as a behavioural reference, not as the foundation for a permanently maintained source patch.

## 3. Architecture

The intended deployment architecture is:

```text
GitHub Actions Scale Set API
             |
             | Outbound HTTPS / long polling
             |
Existing rootful Docker daemon
    |
    +-- github-runner-autoscaler container
    |     - Custom image built by this repository
    |     - Non-root
    |     - Unprivileged
    |     - Read-only filesystem
    |     - GitHub App credentials
    |     |
    |     | Private Docker API connection
    |     |
    +-- Official Rootless DinD container
    |     - docker:<version>-dind-rootless
    |     - Dedicated nested Docker daemon
    |     - No host Docker socket
    |     - No published ports
    |     |
    |     +-- Ephemeral official GitHub runner A
    |     +-- Ephemeral official GitHub runner B
    |     +-- Ephemeral official GitHub runner C
    |
    +-- Existing unrelated infrastructure
          - Coder
          - Developer workspaces
          - Other services
```

Only the controller and rootless DinD containers remain running when idle.

The controller must create runners when work is available and destroy them after execution.

The default deployment must scale to zero runner containers.

The controller should also support connecting to an externally provisioned rootless Docker daemon, allowing users to adopt stronger infrastructure isolation in the future without modifying the application.

Do not couple the controller implementation to DinD, Docker Compose, Coder or any particular hosting platform.

## 4. Technology requirements

Use:

- Go.

- Official `github.com/actions/scaleset` Go library.

- Official Docker Go SDK, using the module and import paths appropriate for the selected Docker version.

- Go standard library wherever practical.

- Structured logging using `log/slog`.

- Go native testing.

- Docker Compose v2.

- GitHub Actions for repository CI and releases.

- GHCR for publishing container images.

Avoid unnecessary frameworks, databases and third-party dependencies.

Prefer explicit interfaces and small, independently testable packages.

## 5. Repository structure

Use a structure similar to:

```text
github-runner-autoscaler/
├── cmd/
│   └── github-runner-autoscaler/
│       └── main.go
├── internal/
│   ├── config/
│   ├── github/
│   ├── docker/
│   ├── controller/
│   ├── reconcile/
│   ├── state/
│   ├── security/
│   ├── health/
│   └── telemetry/
├── test/
│   ├── integration/
│   ├── e2e/
│   └── fixtures/
├── examples/
│   ├── rootless-dind/
│   │   ├── compose.yaml
│   │   ├── compose.runner-limits.yaml
│   │   ├── compose.observability.yaml
│   │   ├── .env.example
│   │   ├── secrets/
│   │   │   └── .gitignore
│   │   ├── verify.sh
│   │   └── README.md
│   ├── external-rootless-docker/
│   │   ├── compose.yaml
│   │   ├── .env.example
│   │   └── README.md
│   └── workflows/
│       ├── smoke-test.yaml
│       ├── security-validation.yaml
│       ├── concurrency-test.yaml
│       ├── cancellation-test.yaml
│       └── ephemeral-state-test.yaml
├── docs/
│   ├── architecture.md
│   ├── threat-model.md
│   ├── configuration.md
│   ├── authentication.md
│   ├── deployment.md
│   ├── operations.md
│   ├── troubleshooting.md
│   ├── upgrades.md
│   └── security-validation.md
├── .github/
│   ├── workflows/
│   │   ├── ci.yaml
│   │   ├── security.yaml
│   │   ├── integration.yaml
│   │   └── release.yaml
│   └── dependabot.yml
├── Dockerfile
├── .dockerignore
├── .gitignore
├── .golangci.yml
├── Makefile
├── go.mod
├── go.sum
├── README.md
├── SECURITY.md
├── CONTRIBUTING.md
├── CHANGELOG.md
└── LICENSE
```

Adjust package boundaries where appropriate. Do not introduce abstractions solely to satisfy this suggested directory structure.

## 6. Core controller functionality

### 6.1 Scale Set integration

Implement:

- Authentication using the official GitHub SDK.

- Repository-level and organisation-level scale set registration.

- Enterprise-level registration only if supported and validated.

- Creating or discovering an existing scale set.

- Validating scale set ownership, runner group and labels.

- Establishing and maintaining the message session.

- Long polling using the official listener functionality where practical.

- Acquiring jobs according to the documented SDK protocol.

- Generating just-in-time runner configurations.

- Creating, monitoring and destroying runner containers.

- Reconciliation after controller or daemon restarts.

- Graceful shutdown and controlled draining.

Reuse an existing scale set during normal controller restarts.

Do not automatically delete and recreate the scale set on every process startup or shutdown.

Scale set deletion should be a separate, explicit administrative operation.

### 6.2 Autoscaling

Use the current authoritative statistics returned by GitHub to calculate runner demand.

Do not calculate desired capacity by counting individual job events because events can be truncated, delayed, duplicated or redelivered.

Use an explicitly documented policy such as:

```text
desired =
  min(max_runners, assigned_jobs + min_idle_runners)
```

Where:

- `assigned_jobs` includes queued and running jobs according to GitHub's current API semantics.

- `min_idle_runners` is the optional warm pool.

- `max_runners` is the hard controller capacity limit.

The default minimum idle capacity is zero.

Respect the SDK's maximum capacity reporting mechanism.

Track pending provisioning operations when enforcing maximum capacity.

Ensure duplicate messages, concurrent reconciliation and retry operations cannot result in uncontrolled runner creation.

### 6.3 Runner lifecycle

Implement a lifecycle resembling:

```text
Requested
    -> Provisioning
    -> Registered / Idle
    -> Running
    -> Completed
    -> Cleaning
    -> Removed
```

Include explicit failure states and reconciliation paths.

A runner must never execute more than one job.

Use GitHub JIT runner configuration rather than manually registering persistent runners.

Never restart an existing runner container to process another job.

A new job requires a newly provisioned container with fresh writable state.

### 6.4 Official runner image

Default to:

```text
ghcr.io/actions/actions-runner
```

Require an explicit immutable image digest in secure deployment mode.

Use the upstream supported startup command and JIT configuration mechanism. For example, subject to verification against the selected runner version:

```text
Command: /home/runner/run.sh
Environment:
  ACTIONS_RUNNER_INPUT_JITCONFIG=<generated JIT configuration>
```

Do not use myoung34 or introduce another wrapper image.

Do not pass a PAT or GitHub App private key into runner containers.

Treat JIT configuration as sensitive, even if it is short-lived.

## 7. Authentication and secret management

### 7.1 GitHub App authentication

GitHub App authentication must be the default and recommended authentication mechanism.

Support configuration through:

```dotenv
GITHUB_URL=https://github.com/example/example-repo
GITHUB_APP_CLIENT_ID=
GITHUB_APP_INSTALLATION_ID=
GITHUB_APP_PRIVATE_KEY_FILE=/run/secrets/github-app.pem
```

Load the private key directly from the mounted file.

Do not require the private key to be:

- Passed as a command-line argument.

- Embedded in an environment variable.

- Written to a temporary file.

- Included in the image.

- Stored in Terraform state.

- Logged.

- Passed to runner containers.

Validate the key format and required configuration before contacting GitHub.

Document the minimum GitHub App permissions for each supported registration scope, verified against current GitHub documentation.

Support key rotation through a controlled controller restart. More advanced signing providers, including KMS or HSM-backed JWT signing, may be added if justified.

### 7.2 PAT authentication

If implemented, PAT authentication must:

- Be disabled by default.

- Require an explicit opt-in.

- Prefer reading the token from a mounted file.

- Display a security warning when enabled.

- Never expose the token to runner containers.

Do not support unnecessarily broad credentials.

### 7.3 Secret redaction

Redact sensitive information from:

- Structured logs.

- SDK errors.

- HTTP response bodies.

- Docker API errors.

- Configuration dumps.

- Metrics.

- Panic output generated by application code.

- Diagnostic endpoints.

Do not assume that upstream SDK errors are always safe to print.

Never log complete Docker container inspection responses because these can contain JIT configuration.

Add automated tests that inject recognisable secret values and verify they never appear in application output.

Disable core dumps where practical and document the limits of secret protection in process memory.

## 8. Controller container hardening

The published `github-runner-autoscaler` image must:

- Use a multi-stage Docker build.

- Compile a minimal Go executable.

- Prefer a static binary where compatible.

- Use a minimal runtime base, preferably distroless non-root.

- Include trusted CA certificates.

- Run as a non-root numeric UID/GID.

- Contain no compiler, package manager or shell unless demonstrably necessary.

- Contain no embedded credentials.

- Support `linux/amd64` and `linux/arm64`.

- Include OCI source, revision, version and licence labels.

- Support `--version` and a configuration-validation command.

The documented Compose deployment must configure:

```yaml
user: "1000:1000"
privileged: false
read_only: true

cap_drop:
  - ALL

security_opt:
  - no-new-privileges:true

init: true

restart: unless-stopped

mem_limit: 512m
cpus: 1.0
pids_limit: 128

stop_grace_period: 60s
```

These are initial defaults, not universal resource requirements. Validate compatibility and document why any changes are required.

Only mount explicitly required resources:

- Private Docker API socket or client TLS credentials.

- GitHub App private key.

- Minimal controller state, if persistent state is necessary.

Do not mount:

- Host root filesystem.

- Host `/proc` or `/sys`.

- Host Docker socket.

- Host SSH credentials.

- Host user home directories.

- Unrelated application volumes.

Do not use host network, PID, IPC or user namespaces.

Avoid published ports by default.

Provide an application-native health-check command because the distroless runtime may not have a shell or curl.

## 9. Docker API security

### 9.1 Supported connection modes

Support:

1. Private Unix socket.

2. Mutually authenticated TLS connection to a dedicated Docker daemon.

Unix socket mode should be the default deployment example.

Allow configuration through `DOCKER_HOST` and the standard Docker TLS environment variables where appropriate.

Do not automatically fall back to another Docker endpoint.

Reject insecure plaintext TCP connections.

Never disable TLS certificate verification to work around deployment issues.

### 9.2 Rootless daemon enforcement

The controller must inspect the daemon before provisioning any runners.

By default, refuse to start unless:

- The Docker API is reachable.

- The daemon identifies itself as rootless.

- The negotiated API version is supported.

- Required runner security settings can be applied.

- Required resource limits are supported, if strict limits are enabled.

An unavailable or incompatible daemon must cause a clear error, not silent degradation.

Do not silently connect to `/var/run/docker.sock` when the configured daemon is unavailable.

If an override for rootful Docker is implemented, make it explicitly unsafe, disabled by default and prominently documented.

### 9.3 Socket security

The controller has administrative access to the dedicated CI Docker daemon.

Treat this as a privileged control-plane capability regardless of the controller's container user.

Runner containers must never receive:

- The host Docker socket.

- The nested Docker socket.

- Docker API client certificates.

- Controller state or credentials.

Mounting a socket read-only does not restrict Docker API operations. Do not describe it as an authorisation mechanism.

## 10. Runner container hardening

Compose hardening applies only to the controller and daemon containers. The controller must explicitly apply hardening to every dynamically provisioned runner using the Docker API.

The runner configuration must enforce:

```yaml
user: "runner"
privileged: false

cap_drop:
  - ALL

security_opt:
  - no-new-privileges:true

restart: "no"

network_mode: bridge
```

This YAML is illustrative. Implement the equivalent settings through Docker's Go SDK.

Additionally:

- Use Docker's default seccomp profile or a validated stricter profile.

- Retain available mandatory access control protections.

- Do not use an unconfined security profile.

- Do not add Linux capabilities.

- Do not expose host devices.

- Do not publish ports.

- Do not enable host namespace sharing.

- Do not mount Docker sockets.

- Do not mount controller credentials.

- Do not mount host paths.

- Do not allow persistent writable job workspaces.

- Do not share writable tool caches across runners.

- Do not forward arbitrary controller environment variables.

- Do not allow user-supplied Docker HostConfig JSON.

- Do not allow arbitrary runner commands or entrypoint overrides.

- Disable runner automatic updates through the supported upstream mechanism.

Use an explicit allowlist of environment variables required by the official runner.

Passwordless sudo exists in the official runner image. Prevent privilege escalation through `no-new-privileges` and dropped capabilities, and validate this behaviour in integration tests.

The runner's root filesystem may remain writable because the official runner requires writable registration and execution paths.

Do not claim read-only runner filesystem support unless the complete writable-path configuration has been implemented and tested.

### Unsupported workloads

The default secure runner profile intentionally does not support:

- Docker builds.

- Docker container actions.

- GitHub Actions job containers.

- GitHub Actions service containers.

- Jobs requiring sudo or host-level privileges.

Document these limitations explicitly.

Do not weaken the security profile automatically when an incompatible workflow executes.

## 11. Rootless DinD deployment

Provide a complete deployment example using the official image:

```text
docker:<reviewed-version>-dind-rootless
```

Deploy the daemon and controller as separate containers under the existing rootful Docker daemon.

The deployment must require no additional host service installation under supported host configurations.

Use a private named volume for the Unix socket connection.

Validate the upstream rootless DinD entrypoint behaviour, socket location, socket permissions and UID/GID mappings against the selected image.

Ensure the socket directory:

- Has restrictive ownership and permissions.

- Is not accessible to runner containers.

- Is not exposed through a host bind mount.

- Is distinct from the daemon's persistent image storage.

Explicitly configure the nested daemon to use only the intended Unix socket when Unix socket mode is selected.

Verify that the Docker image's entrypoint does not implicitly enable an unwanted TCP listener.

Do not expose TCP ports 2375 or 2376 in the default deployment.

If mTLS is offered as an alternative, provide a separate, validated example using mutual certificate verification and no published host ports.

The official rootless DinD container requires privileged mode under standard Docker configurations.

Document this as an unavoidable exception for this deployment method.

Do not apply controller hardening options indiscriminately to the DinD container if doing so prevents required namespace creation.

Do not claim that rootless DinD provides the same isolation as a dedicated VM.

## 12. Resource management

Support aggregate resource limits through Compose:

```dotenv
DIND_CPUS=4
DIND_MEMORY=8g
DIND_PIDS=2048

CONTROLLER_CPUS=1
CONTROLLER_MEMORY=512m
CONTROLLER_PIDS=128
```

Support optional per-runner limits:

```dotenv
RUNNER_MEMORY_MIB=2048
RUNNER_NANO_CPUS=1000000000
RUNNER_PIDS_LIMIT=256
```

Use validated numeric types and reject invalid, negative or overflowing values.

Implement two explicit enforcement modes:

```dotenv
RUNNER_RESOURCE_LIMIT_MODE=aggregate
```

or:

```dotenv
RUNNER_RESOURCE_LIMIT_MODE=strict
```

Aggregate mode:

- Relies on verified outer DinD resource limits.

- Does not claim individual runners have independently enforced limits.

- Must document that one runner may consume resources intended for others.

Strict mode:

- Requires per-runner cgroup enforcement.

- Refuses to provision runners if enforcement is unavailable.

- Must never silently omit requested limits.

Nested rootless Docker may lack cgroup delegation. Detect this and document the actual supported behaviour.

Also implement or document:

- Maximum simultaneous provisioning operations.

- Maximum idle lifetime.

- Registration timeout.

- Maximum runner lifetime.

- Docker image cache management.

- Disk usage monitoring.

- Bounded log rotation.

- Safe cleanup of owned resources.

Do not claim hard disk quotas unless implemented and validated.

## 13. Network security

Keep management and runner communication separated where the runtime supports it.

The default deployment must:

- Publish no Docker API ports.

- Publish no runner ports.

- Avoid host networking.

- Avoid connecting runners to unrelated outer Docker networks.

- Use TLS verification for GitHub communication.

- Expose no unauthenticated administrative API.

Document that Docker bridge networks alone do not enforce outbound restrictions.

Rootless networking must not be assumed to provide complete isolation from host services.

Provide a threat model and guidance for blocking access to:

- Cloud instance metadata endpoints.

- Coder administration endpoints.

- Other internal infrastructure.

- Production services.

- Unapproved outbound destinations.

Do not claim those restrictions are enforced by the supplied Compose file unless they are actually implemented and validated.

If external firewall, proxy or infrastructure policies are necessary, identify them explicitly.

## 14. Reliability and reconciliation

The controller must be resilient to ordinary infrastructure failures.

### 14.1 Ownership

Label every managed runner with stable controller-defined ownership metadata:

```text
io.github-runner-autoscaler.managed=true
io.github-runner-autoscaler.instance=<instance-id>
io.github-runner-autoscaler.scale-set-id=<scale-set-id>
io.github-runner-autoscaler.runner-name=<runner-name>
```

Use a stable instance identifier across controller restarts.

Require one active controller per managed scale set unless safe multi-controller coordination is explicitly implemented.

Never delete containers solely because their names start with `runner-`.

Do not delete unmanaged containers, images, networks or volumes.

### 14.2 Restart reconciliation

On startup:

1. Validate configuration and dependencies.

2. Discover or recover the intended scale set.

3. Establish controller ownership.

4. Discover containers belonging to this controller.

5. Reconcile Docker state with available GitHub runner and job state.

6. Recover tracking for healthy active runners.

7. Remove confirmed stale or abandoned runners.

8. Resume autoscaling.

Do not terminate healthy active jobs simply because the controller has restarted.

Where runner state cannot be determined safely, prefer retaining the container temporarily and retrying reconciliation over prematurely deleting it.

Document any upstream API limitations affecting recovery.

Persist only the minimal non-secret state necessary for safe reconciliation.

Use atomic state writes and appropriate locking if persistent state is required.

### 14.3 Failure handling

Handle:

- Container creation failures.

- Container startup failures.

- Registration timeouts.

- Unexpected runner exits.

- Docker daemon restarts.

- Controller restarts.

- GitHub network failures.

- Token expiry.

- API rate limiting.

- Duplicate or out-of-order messages.

- Job cancellation.

- Image pull failures.

- Partial cleanup failures.

- Invalid or stale runner images.

Use bounded exponential backoff and jitter where appropriate, respecting GitHub rate-limit instructions.

Avoid duplicating the SDK's built-in retry behaviour in ways that create excessive retry loops.

Prevent hot loops and uncontrolled provisioning when dependencies are unhealthy.

Detect incompatible or outdated runner exit conditions where documented by upstream.

Do not replace a repeatedly failing runner indefinitely without backoff and clear operational diagnostics.

### 14.4 Graceful shutdown

Support SIGTERM and SIGINT.

On shutdown:

- Stop initiating new provisioning operations.

- Follow the documented scale set protocol for draining or suspending work acquisition.

- Preserve running jobs where safe.

- Wait for in-flight operations within a configurable deadline.

- Persist necessary state.

- Close message sessions appropriately.

- Avoid deleting the scale set automatically.

- Avoid forcibly removing active runners during ordinary shutdown.

Document any limitation that prevents true zero-downtime upgrades.

An administrative drain command must not claim completion until the controller has actually confirmed the drain condition.

## 15. Configuration

Use typed environment-based configuration with sensible defaults.

Provide a comprehensive `.env.example` resembling:

```dotenv
# GitHub configuration
GITHUB_URL=https://github.com/example/example-repo
GITHUB_APP_CLIENT_ID=
GITHUB_APP_INSTALLATION_ID=
GITHUB_APP_PRIVATE_KEY_FILE=/run/secrets/github-app.pem

# Scale set configuration
SCALESET_NAME=docker-ci
SCALESET_LABELS=docker-ci
RUNNER_GROUP=Default
CONTROLLER_INSTANCE_ID=docker-ci-01

MIN_IDLE_RUNNERS=0
MAX_RUNNERS=2
MAX_CONCURRENT_PROVISIONING=2

# Images
CONTROLLER_IMAGE=ghcr.io/OWNER/github-runner-autoscaler:VERSION
RUNNER_IMAGE=ghcr.io/actions/actions-runner@sha256:REPLACE
DIND_IMAGE=docker:VERSION-dind-rootless

# Docker API
DOCKER_HOST=unix:///run/ci-docker/docker.sock
REQUIRE_ROOTLESS_DOCKER=true

# Security policy
REQUIRE_RUNNER_IMAGE_DIGEST=true
ALLOW_PAT_AUTH=false

# Runner lifecycle
RUNNER_REGISTRATION_TIMEOUT=5m
RUNNER_IDLE_TIMEOUT=10m
RUNNER_MAX_LIFETIME=6h
SHUTDOWN_TIMEOUT=45s

# Aggregate resource limits
DIND_CPUS=4
DIND_MEMORY=8g
DIND_PIDS=2048

CONTROLLER_CPUS=1
CONTROLLER_MEMORY=512m
CONTROLLER_PIDS=128

# Optional individual resource limits
RUNNER_RESOURCE_LIMIT_MODE=aggregate
RUNNER_MEMORY_MIB=0
RUNNER_NANO_CPUS=0
RUNNER_PIDS_LIMIT=0

# Observability
LOG_LEVEL=info
LOG_FORMAT=json
METRICS_ENABLED=false
```

Treat this as a configuration contract to implement and document, not a requirement to retain every proposed variable.

Remove settings that cannot be reliably implemented.

Do not expose configurable switches for disabling basic runner hardening.

Validate configuration before creating external resources.

Provide a command such as:

```bash
github-runner-autoscaler validate-config
```

It must output only sanitised configuration information and actionable errors.

Provide a second runtime preflight command:

```bash
github-runner-autoscaler preflight
```

This command should verify Docker connectivity, rootless mode, image availability and required capabilities.

## 16. Observability

Provide structured JSON logging by default.

Include useful non-sensitive fields such as:

- Scale set identifier.

- Controller instance identifier.

- Runner name.

- Runner lifecycle transition.

- Desired capacity.

- Actual capacity.

- Provisioning duration.

- Error classification.

- Retry count.

Provide liveness and readiness separately.

Readiness should account for:

- Valid configuration.

- Docker availability.

- Successful GitHub authentication.

- Scale set registration.

- Message session health.

- Recent successful reconciliation.

Do not make an idle scale set appear unhealthy merely because no jobs are available.

Avoid restart loops caused by temporary GitHub outages.

Optionally expose Prometheus-compatible metrics covering:

- Desired runner count.

- Idle runners.

- Running runners.

- Provisioning runners.

- Failed runner starts.

- Completed jobs.

- Provisioning latency.

- Reconciliation failures.

- GitHub API failures.

- Docker API failures.

- Last successful reconciliation.

Use a consistent metric namespace such as `github_runner_autoscaler_`.

Do not use unbounded runner names or job IDs as metric labels.

Metrics and diagnostic endpoints must not expose secrets or be published by default.

Document how runner diagnostics are collected and retained before container removal.

## 17. Docker image build and distribution

Provide a multi-stage Dockerfile that:

1. Uses a reviewed, digest-pinned official Go builder image.

2. Downloads and verifies dependencies.

3. Builds the controller from committed source.

4. Produces a minimal runtime image.

5. Runs as non-root.

6. Includes version and commit metadata.

Use `go mod verify` and prevent unexpected module changes during the release build.

Disable automatic unreviewed Go toolchain downloads where practical.

The compiled executable should be named:

```text
github-runner-autoscaler
```

Publish release images to:

```text
ghcr.io/<repository-owner>/github-runner-autoscaler
```

Support version tags such as:

```text
ghcr.io/<owner>/github-runner-autoscaler:1.0.0
ghcr.io/<owner>/github-runner-autoscaler:1.0
ghcr.io/<owner>/github-runner-autoscaler:1
```

Use the immutable image digest in production deployment examples.

If a `latest` tag is published, document it as unsuitable for reproducible production deployment.

Build multi-platform images for:

- linux/amd64

- linux/arm64

Generate:

- Software bill of materials.

- Build provenance attestations.

- Vulnerability scan results.

- Release notes.

- Image digests.

Sign release images using an appropriate verified signing mechanism such as Sigstore Cosign with GitHub OIDC.

Provide commands for consumers to verify image signatures and provenance.

Do not require deployment consumers to compile the application.

## 18. Docker Compose deployment examples

### 18.1 Default rootless DinD example

Provide a fully functioning `compose.yaml` using only published images.

The file must not contain `build:` directives.

The default deployment should resemble:

```yaml
name: github-runner-autoscaler

services:
  docker:
    image: ${DIND_IMAGE:?Set DIND_IMAGE}
    privileged: true
    restart: unless-stopped

    # Configure the validated upstream rootless
    # entrypoint and private Unix socket.

    volumes:
      - docker-data:/home/rootless/.local/share/docker
      - docker-socket:/run/ci-docker

    mem_limit: ${DIND_MEMORY:-8g}
    cpus: ${DIND_CPUS:-4}
    pids_limit: ${DIND_PIDS:-2048}

  controller:
    image: ${CONTROLLER_IMAGE:?Set CONTROLLER_IMAGE}

    user: "1000:1000"
    privileged: false
    read_only: true
    init: true

    restart: unless-stopped

    cap_drop:
      - ALL

    security_opt:
      - no-new-privileges:true

    volumes:
      - docker-socket:/run/ci-docker
      - ./secrets/github-app.pem:/run/secrets/github-app.pem:ro

    environment:
      DOCKER_HOST: unix:///run/ci-docker/docker.sock
      GITHUB_APP_PRIVATE_KEY_FILE: /run/secrets/github-app.pem

    mem_limit: ${CONTROLLER_MEMORY:-512m}
    cpus: ${CONTROLLER_CPUS:-1}
    pids_limit: ${CONTROLLER_PIDS:-128}

volumes:
  docker-data:
  docker-socket:
```

This is an architectural sketch, not a complete verified Compose file.

Implement the actual daemon startup arguments, volume ownership, socket permissions, health checks, configuration forwarding and startup ordering.

Do not assume that Compose automatically forwards variables from `.env` into containers.

Only explicitly forward the settings required by each service.

Use Compose secrets or restrictive read-only file mounts for private keys. Document ownership requirements and limitations of file-backed Compose secrets.

Provide deployment instructions requiring only:

```bash
cp .env.example .env

# Configure GitHub App and save its private key.

docker compose config --quiet
docker compose pull
docker compose up -d
docker compose ps
docker compose logs -f controller
```

No local build step should be required.

### 18.2 External rootless Docker example

Provide a second deployment example where the controller connects to an existing dedicated rootless Docker daemon.

Support Unix socket or verified mTLS.

No DinD container is required in this example.

Clearly explain that the external daemon option can avoid privileged DinD and provides better separation when deployed appropriately.

### 18.3 Compose overlays

Provide optional Compose overlays for:

- Strict per-runner resource limits.

- Metrics collection.

- Additional logging integration.

For example:

```bash
docker compose \
  -f compose.yaml \
  -f compose.runner-limits.yaml \
  up -d
```

Do not require overlays to achieve basic runner security.

All essential security controls must be present in the default configuration.

## 19. Example GitHub Actions workflows

Provide working workflows for users to copy into their repositories.

### 19.1 Basic smoke test

```yaml
name: Self-hosted runner smoke test

on:
  workflow_dispatch:

permissions:
  contents: read

jobs:
  test:
    runs-on: docker-ci
    timeout-minutes: 10

    steps:
      - name: Verify runner
        shell: bash
        run: |
          set -euo pipefail
          id
          uname -m
          echo "Runner is operational"
```

### 19.2 Security validation workflow

Provide a workflow that validates at minimum:

```bash
set -euo pipefail

# Must not run as root.
test "$(id -u)" -ne 0

# Docker sockets must not be exposed.
test ! -S /var/run/docker.sock
test ! -S /run/docker.sock
test ! -S /run/ci-docker/docker.sock

# GitHub App credentials must not be mounted.
test ! -e /run/secrets/github-app.pem

# Privilege escalation must be prevented.
grep -Eq '^NoNewPrivs:[[:space:]]+1$' /proc/self/status

# Effective Linux capabilities must be absent.
grep -Eq '^CapEff:[[:space:]]+0+$' /proc/self/status

# Bounding capabilities must be absent.
grep -Eq '^CapBnd:[[:space:]]+0+$' /proc/self/status

# Seccomp filtering must be enabled.
grep -Eq '^Seccomp:[[:space:]]+2$' /proc/self/status

# Job workspace must be writable.
test -w "$GITHUB_WORKSPACE"

echo "Basic runner security checks passed"
```

Add checks for:

- Inability to elevate using sudo.

- Absence of controller authentication variables.

- Absence of Docker API TLS client credentials.

- Absence of unexpected host mounts.

- Expected namespace configuration where observable.

Ensure validation failures do not print sensitive values.

Clearly distinguish between checks performed inside a runner and checks requiring trusted external Docker inspection.

Passing this workflow alone is not evidence that the host cannot be compromised.

### 19.3 Ephemeral filesystem test

Create two sequential jobs.

The first writes a harmless marker into the runner's home directory and workspace.

The second confirms those markers are absent and that the runner identity differs.

Use unique marker names to avoid false positives from unrelated concurrent tests.

Complement this workflow with an external verification that container IDs differ and previous runner containers have been removed.

### 19.4 Concurrency test

Create a matrix of jobs exceeding `MAX_RUNNERS`.

Verify externally that:

- Running and provisioning containers never exceed the configured maximum.

- Additional jobs remain queued.

- Every job receives a separate runner.

- All runner containers are removed after completion.

- The scale set returns to zero when the minimum idle count is zero.

### 19.5 Cancellation test

Provide a cancellable long-running workflow and document how to cancel it.

Verify that:

- Cancellation is recognised.

- The runner is eventually removed.

- Capacity is released.

- Subsequent jobs execute normally.

- No abandoned registration remains beyond the documented cleanup window.

## 20. Automated testing requirements

### Unit tests

Test:

- Configuration parsing and validation.

- Authentication configuration.

- Secret redaction.

- Digest validation.

- Docker endpoint validation.

- Rootless daemon enforcement.

- Runner HostConfig generation.

- Runner environment allowlisting.

- Desired capacity calculation.

- Maximum concurrency enforcement.

- State transitions.

- Duplicate lifecycle messages.

- Out-of-order lifecycle messages.

- Retry and backoff behaviour.

- Ownership validation.

- Resource limit modes.

- Shutdown behaviour.

- Reconciliation decisions.

Use fake GitHub and Docker interfaces where practical.

Test the actual Docker API request payloads, not only intermediate configuration objects.

### Integration tests

Test against a real disposable Docker daemon.

Verify:

- Container creation and removal.

- Actual effective user.

- Actual capabilities.

- No-new-privileges enforcement.

- Absence of mounts and published ports.

- No host namespace sharing.

- Container restart policy.

- Rootless daemon detection.

- Resource-limit behaviour.

- Duplicate creation protection.

- Cleanup after partial startup failure.

- Recovery after controller restart.

- Recovery after daemon restart.

- Preservation of healthy active containers.

- Protection of unrelated containers.

- Rejection of an incompatible daemon.

Where possible, run integration tests against the exact rootless DinD configuration supplied to users.

### End-to-end tests

Provide an explicitly enabled E2E suite using a dedicated test GitHub repository and isolated test scale set.

Cover:

- GitHub App authentication.

- Scale set creation and reuse.

- Real job execution.

- JIT runner provisioning.

- Scale-to-zero.

- Maximum concurrency.

- Runner cancellation.

- Runner failure.

- Controller restart during an active job.

- GitHub API interruption.

- Stale runner cleanup.

- Upgrade compatibility.

Do not require real GitHub credentials for ordinary pull request CI.

Never run privileged integration tests using untrusted pull request code on shared or sensitive infrastructure.

Use a dedicated disposable environment for privileged and E2E testing.

### Required verification commands

Provide appropriate Makefile targets for:

```bash
make fmt
make lint
make test
make test-race
make test-integration
make test-e2e
make security
make build
```

At minimum, ordinary CI should run:

```bash
go test ./...
go test -race ./...
go vet ./...
go mod verify
govulncheck ./...
```

Run linting, dependency scanning, container scanning and secret scanning with reviewed tools.

Maintain a documented coverage target, prioritising lifecycle, reconciliation and security-sensitive code rather than superficial coverage.

## 21. Security validation and threat model

Produce a detailed threat model covering:

| Threat | Required treatment |
| - | - |
| Malicious workflow code | Ephemeral, unprivileged runner containers |
| Compromised third-party action | Restricted runner privileges and credentials |
| Credential exfiltration | GitHub App key remains in controller |
| Host Docker compromise | Host socket never mounted |
| Nested Docker compromise | Rootless daemon and dedicated infrastructure |
| Controller compromise | Minimal image, restricted access, protected credentials |
| Cross-job persistence | Fresh containers and no shared writable workspaces |
| Supply chain compromise | Pinned dependencies, signed images and provenance |
| Network lateral movement | Documented and verified external network controls |
| Resource exhaustion | Capacity limits and resource budgets |
| Privileged DinD compromise | Explicit residual risk |
| Shared kernel escape | Explicit residual risk |

Do not represent this architecture as a hostile multi-tenant sandbox.

Document that:

- The outer rootless DinD container is privileged.

- All containers ultimately share the host kernel.

- Rootless Docker reduces privilege exposure but is not VM isolation.

- CI workloads can access their legitimately assigned job credentials.

- Ephemeral execution does not protect against compromise of the underlying daemon or host.

- Running sensitive Coder workspaces alongside potentially hostile CI jobs increases the blast radius.

- Stronger isolation requires a separate host, VM or equivalent isolation boundary.

Provide a `verify.sh` script that inspects the deployed infrastructure and verifies security invariants without dumping sensitive configuration.

Validate both intended configuration and effective runtime behaviour.

## 22. Dependency and release maintenance

Configure Dependabot or Renovate to propose updates for:

- Go modules.

- GitHub Scale Set Client.

- Docker SDK.

- Go builder image.

- Distroless runtime image.

- Official runner image references.

- Rootless DinD image references.

- GitHub Actions dependencies.

Pin GitHub Actions to full commit SHAs.

Use minimal workflow token permissions.

Grant package write, attestation and OIDC permissions only to trusted release jobs that require them.

Dependency updates must go through automated testing and review.

Do not automatically deploy dependency updates.

Document GitHub's current runner version support and update policy based on verified upstream documentation.

Because runner automatic updates are disabled, provide a clear process for regularly updating runner image digests before GitHub stops accepting outdated runner versions.

The controller and runner image versions must remain independently upgradeable.

## 23. Upgrade and rollback instructions

Document the standard controller upgrade process:

1. Review the new `github-runner-autoscaler` release and image provenance.

2. Drain or otherwise safely suspend provisioning.

3. Wait for active jobs to finish where necessary.

4. Update `CONTROLLER_IMAGE` to the approved digest.

5. Pull the new image.

6. Recreate only the controller container.

7. Reconcile existing runner state.

8. Resume provisioning.

9. Run the smoke test and security validation.

Example:

```dotenv
CONTROLLER_IMAGE=ghcr.io/OWNER/github-runner-autoscaler@sha256:APPROVED_DIGEST
```

```bash
docker compose pull controller

docker compose up -d \
  --no-deps \
  --force-recreate controller
```

Document prerequisites for executing these commands safely.

Rollback must consist of restoring the previous approved controller image digest, subject to any state compatibility requirements.

Updating the runner image must not require rebuilding the controller image.

Updating the rootless DinD image may interrupt all nested runners and must be treated as a separate maintenance operation.

Document backup and recovery for controller state if persistent state is used.

## 24. Documentation quality

The README must contain:

- Project purpose.

- Architecture diagram.

- Security model.

- Prerequisites.

- Supported platforms.

- Quick start using published images.

- GitHub App setup.

- Complete configuration reference.

- Docker Compose deployment instructions.

- Example GitHub workflows.

- Operational commands.

- Validation instructions.

- Upgrade and rollback procedure.

- Known limitations.

- Threat model link.

- Security reporting instructions.

Use Mermaid diagrams where appropriate.

The default quick start must take users from an empty deployment directory to an operational scale set without requiring local compilation or image building.

All example commands must be consistent with the actual implementation.

Do not leave placeholder commands that refer to nonexistent CLI functionality.

Clearly identify `github-runner-autoscaler` as an independent project powered by the official GitHub Scale Set Client, rather than an official GitHub product.

## 25. Implementation principles

Follow these principles throughout:

- Secure defaults.

- Fail closed rather than silently weakening protections.

- Explicitly distinguish supported, unsupported and untested behaviour.

- Prefer official libraries and images.

- Minimise dependencies.

- Do not introduce shell command execution where typed SDK APIs suffice.

- Do not enable arbitrary Docker configuration injection.

- Keep privileged control-plane capabilities away from workflow code.

- Make lifecycle handling idempotent.

- Validate ownership before modifying external resources.

- Preserve active jobs during ordinary recovery where possible.

- Make errors actionable without exposing secrets.

- Keep configuration stable and documented.

- Avoid overengineering.

- Do not mark incomplete features as implemented.

## 26. Acceptance criteria

The repository is complete when all of the following are satisfied:

- [ ] Repository, executable, image and ownership labels consistently use `github-runner-autoscaler`.

- [ ] Standalone Go controller imports the official GitHub Scale Set Client library.

- [ ] No upstream source patching or myoung34 dependency.

- [ ] Builds a versioned controller Docker image.

- [ ] Published image is multi-platform and non-root.

- [ ] Deployment examples require no local compilation or image builds.

- [ ] Rootless DinD deployment uses official upstream images.

- [ ] Controller authenticates using a mounted GitHub App private key.

- [ ] No host Docker socket is mounted into either service.

- [ ] No Docker socket is mounted into runners.

- [ ] Docker API is not exposed through an insecure TCP endpoint.

- [ ] Rootless daemon enforcement is enabled by default.

- [ ] Runner image digest enforcement is enabled.

- [ ] Runner security configuration is applied through the Docker API.

- [ ] Runners execute as non-root.

- [ ] Runners cannot elevate privileges.

- [ ] Runners have no effective or bounding Linux capabilities.

- [ ] No long-lived credentials are provided to runners.

- [ ] Fresh runner container for every job.

- [ ] Maximum runner capacity is enforced.

- [ ] Scale-to-zero works.

- [ ] Failed and abandoned runners are reconciled.

- [ ] Unmanaged Docker resources are never deleted.

- [ ] Healthy active jobs survive normal controller restart where supported.

- [ ] Graceful shutdown behaviour is documented and tested.

- [ ] Resource enforcement modes are validated.

- [ ] Security smoke test passes.

- [ ] Ephemeral state test passes.

- [ ] Concurrency test passes.

- [ ] Cancellation test passes.

- [ ] Secret redaction tests pass.

- [ ] Unit and race tests pass.

- [ ] Integration tests pass in a supported environment.

- [ ] E2E tests are implemented and documented.

- [ ] Image scanning, signing, SBOM and provenance workflows are provided.

- [ ] Threat model accurately documents residual security risks.

- [ ] Upgrade and rollback instructions are provided.

- [ ] Dependency maintenance is automated through reviewable pull requests.

## 27. Execution instructions for the coding agent

Implement the `github-runner-autoscaler` repository, not merely an architectural proposal.

Work in the following sequence:

1. Inspect upstream SDK and runner documentation.

2. Identify compatibility requirements and security limitations.

3. Establish the Go module and repository structure.

4. Implement typed configuration and validation.

5. Implement GitHub App authentication and Scale Set integration.

6. Implement the hardened Docker runner provisioner.

7. Implement lifecycle tracking and reconciliation.

8. Implement graceful shutdown and health checks.

9. Implement unit and integration tests.

10. Build the multi-stage controller Docker image.

11. Create complete Docker Compose deployment examples.

12. Implement security validation workflows.

13. Implement release and dependency update automation.

14. Complete operational and security documentation.

15. Execute all available verification commands.

16. Fix discovered implementation and validation failures.

17. Review the final implementation against the acceptance criteria.

If an implementation detail is uncertain, inspect the actual upstream source before making an assumption.

If the environment does not provide Docker, GitHub credentials or a compatible privileged testing environment, implement the relevant tests anyway and report them as not executed.

Do not claim runtime validation that was not performed.

Do not use real production credentials or publish images to an external registry without appropriate authorisation.

At completion, provide:

- A concise architecture summary.

- The repository structure.

- Implemented capabilities.

- Build and deployment commands.

- Test results, distinguishing passed, failed and not executed.

- Security controls and residual risks.

- Any deviations from these instructions and their rationale.

- Remaining limitations or work required before production adoption.

The final product should be a maintainable infrastructure component whose consumers only need approved Docker images, a Compose configuration and appropriately scoped GitHub App credentials.

The end-user deployment experience should be:

```bash
# Configure .env and GitHub App credentials.
docker compose pull
docker compose up -d
```

No compiler, source patches, image builds, Kubernetes or additional host-level service installation should be necessary for the supported default deployment.
