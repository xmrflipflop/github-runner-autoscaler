# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project
adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.1.0] - 2026-12-24

### Added

- Initial release: standalone Go autoscaling controller for ephemeral GitHub
  Actions runners powered by the official GitHub Runner Scale Set Client
  (`github.com/actions/scaleset` v0.5.0).
- Hardened runner provisioning through the Docker API: unprivileged, no
  capabilities, `no-new-privileges`, private namespaces, no mounts, no
  published ports, digest-pinned official runner image.
- GitHub App authentication (default) with mounted private key and secret
  redaction; opt-in PAT authentication.
- Rootless daemon enforcement, Docker API connection validation (Unix socket
  or mTLS only), runner image digest enforcement.
- Capacity policy from authoritative GitHub statistics; scale-to-zero;
  hard `MAX_RUNNERS` limit; concurrency-limited provisioning.
- Lifecycle state machine, restart reconciliation, graceful shutdown and
  draining, minimal atomic state persistence.
- Liveness/readiness health endpoints; optional Prometheus-format metrics.
- Multi-stage distroless non-root Docker image (linux/amd64, linux/arm64).
- Docker Compose deployment examples: rootless DinD (default) and external
  rootless daemon, with overlays for strict limits and metrics.
- Example GitHub Actions workflows: smoke test, security validation,
  ephemeral state, concurrency, cancellation.
- CI, security (govulncheck, gitleaks, Trivy), integration and release
  (Sigstore Cosign signing, SBOM, provenance) GitHub Actions workflows;
  Dependabot configuration.
- Documentation: architecture, threat model, configuration, authentication,
  deployment, operations, troubleshooting, upgrades, security validation.

[Unreleased]: https://github.com/xmrflipflop/github-runner-autoscaler/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/xmrflipflop/github-runner-autoscaler/releases/tag/v0.1.0