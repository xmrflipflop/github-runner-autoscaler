# Changelog

All notable changes to this project are documented here.

This changelog is **automatically maintained by
[Release Please](https://github.com/googleapis/release-please-action)** from
[Conventional Commits](https://www.conventionalcommits.org/). Do not edit the
released sections by hand; instead, write Conventional Commit messages
(`feat:`, `fix:`, `feat!:` …) and Release Please will assemble the next
release. The project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [0.1.1](https://github.com/xmrflipflop/github-runner-autoscaler/compare/v0.1.0...v0.1.1) (2026-12-24)


### Features

* address review feedback and add automated release pipeline ([61b1816](https://github.com/xmrflipflop/github-runner-autoscaler/commit/61b1816cf051169a81215215ab1bd45af71e0e3c))


### Bug Fixes

* **ci:** install rootless docker dependencies on runner ([87ac1e3](https://github.com/xmrflipflop/github-runner-autoscaler/commit/87ac1e3d5ffeb6d2a67f9dd8cce18fd1628e8bc8))
* **ci:** remove circular extra-files manifest entry ([776ef64](https://github.com/xmrflipflop/github-runner-autoscaler/commit/776ef646077bfd101a66e2a8667aeb84049c0327))
* **ci:** remove invalid --certificate-oidc-issuer flag from cosign sign ([6bf204e](https://github.com/xmrflipflop/github-runner-autoscaler/commit/6bf204eec233d22bd7c4d9781f0b18a0acbdf92c))
* **ci:** start rootless daemon without bridge network ([711c2f8](https://github.com/xmrflipflop/github-runner-autoscaler/commit/711c2f86c43e890fafaf7b54b18820fe959e7bf4))
* **ci:** start rootless dockerd via rootlesskit when setuptool absent ([01462aa](https://github.com/xmrflipflop/github-runner-autoscaler/commit/01462aa1d3c5377a6f7d31443b8041eb74383bda))
* **ci:** use packages format in release-please config ([4a03de6](https://github.com/xmrflipflop/github-runner-autoscaler/commit/4a03de6a085e9dc9b2803fe2de5d1a5b727f2e68))
* correct Dockerfile shell syntax and rootless setuptool PATH ([8c7e9bb](https://github.com/xmrflipflop/github-runner-autoscaler/commit/8c7e9bbb661743a3baeae0b997458435e5b2b027))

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

[0.1.0]: https://github.com/xmrflipflop/github-runner-autoscaler/releases/tag/v0.1.0
