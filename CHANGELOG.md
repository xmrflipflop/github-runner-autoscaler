# Changelog

All notable changes to this project are documented here.

This changelog is **automatically maintained by
[Release Please](https://github.com/googleapis/release-please-action)** from
[Conventional Commits](https://www.conventionalcommits.org/). Do not edit the
released sections by hand; instead, write Conventional Commit messages
(`feat:`, `fix:`, `feat!:` …) and Release Please will assemble the next
release. The project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [1.1.0](https://github.com/xmrflipflop/github-runner-autoscaler/compare/v1.0.0...v1.1.0) (2026-12-29)


### Features

* **examples:** add a multi-scale-set Compose deployment and validate both modes ([6edcf61](https://github.com/xmrflipflop/github-runner-autoscaler/commit/6edcf616a4270a6c618da10d057d8a3d1273f298))
* manage multiple runner scale sets with a global runner budget ([c38a853](https://github.com/xmrflipflop/github-runner-autoscaler/commit/c38a8538246d068a6836f323ea011465e34b1015))


### Bug Fixes

* **admission:** make job admission atomic across concurrent long polls ([8db7897](https://github.com/xmrflipflop/github-runner-autoscaler/commit/8db78979cb8088687c5267fd28399653b76604cc))
* **config:** migrate the configuration parser to go.yaml.in/yaml/v4 ([f6a2620](https://github.com/xmrflipflop/github-runner-autoscaler/commit/f6a2620ae7853db6ba33c449a15be39fe6bb5761))
* **controller:** address review findings in accounting, admission and replacement ([3936be1](https://github.com/xmrflipflop/github-runner-autoscaler/commit/3936be199a15482f881e6b20365c6e5248d33172))
* **controller:** conservative capacity accounting, bounded job admission and strict ownership ([9e54b65](https://github.com/xmrflipflop/github-runner-autoscaler/commit/9e54b652b8ed24198221ad636d5c942b2e0fea16))
* **controller:** report late containers of expired ambiguous creations ([c159a89](https://github.com/xmrflipflop/github-runner-autoscaler/commit/c159a89e81c1e05f60555d80042f32ee3d87f4d0))
* final multi-scale-set remediation before v1.1.0 (admission atomicity, late creations, release qualification) ([12506bd](https://github.com/xmrflipflop/github-runner-autoscaler/commit/12506bd597c672fd7a923bdb87b0b26afa2ee6ce))
* **scheduler:** a scale set's own poll commitment never blocks its warm pool ([bd12cd2](https://github.com/xmrflipflop/github-runner-autoscaler/commit/bd12cd268dc990954d89f092fc375dab59ab5410))
* **telemetry:** name assigned-but-unserved job metrics accurately ([e45d3f6](https://github.com/xmrflipflop/github-runner-autoscaler/commit/e45d3f6e7897d1f3478604c29f366c374d7fd8a4))


### Dependencies

* **deps:** remove unused go.yaml.in/yaml/v4 requirement ([546c6b3](https://github.com/xmrflipflop/github-runner-autoscaler/commit/546c6b3de93555047cf55dc09589973f6473379c))
* **deps:** update ghcr.io/xmrflipflop/github-runner-autoscaler docker tag to v0.1.1 ([5aa7b57](https://github.com/xmrflipflop/github-runner-autoscaler/commit/5aa7b5762815bcf485a8b45d4d30977bb51386d2))
* **deps:** update ghcr.io/xmrflipflop/github-runner-autoscaler docker tag to v0.1.1 ([9491f8a](https://github.com/xmrflipflop/github-runner-autoscaler/commit/9491f8ab3ad3ee4d387c52c99212317bdb57a5cb))
* **deps:** update go modules to v4 ([fe05067](https://github.com/xmrflipflop/github-runner-autoscaler/commit/fe05067acf5c93a0305d5d09f326111675cb6203))
* **deps:** update go modules to v4 ([f81d951](https://github.com/xmrflipflop/github-runner-autoscaler/commit/f81d95169767252b005c01bf0398b67b8bb3af87))

## [1.0.0](https://github.com/xmrflipflop/github-runner-autoscaler/compare/v0.1.1...v1.0.0) (2026-12-26)


### Bug Fixes

* address second-round review (capacity, event loop, publishing, validation) ([5d73940](https://github.com/xmrflipflop/github-runner-autoscaler/commit/5d7394045c45f0695b42703a916794c672dc51ec))
* address third remediation round (P1 correctness + P2 safeguards) ([d4a81ec](https://github.com/xmrflipflop/github-runner-autoscaler/commit/d4a81ec6fce346d2e45699d5e6b3a1c22c5d7bf4))
* **compose:** bound logs, disable controller core dumps, require the key file ([2f35a8c](https://github.com/xmrflipflop/github-runner-autoscaler/commit/2f35a8c61249abe50d8ca3add108da347598d32e))
* **controller:** confirm runner readiness from GitHub status, resolve unknown runners ([25ae3ae](https://github.com/xmrflipflop/github-runner-autoscaler/commit/25ae3aec37844c72c703fa4b2e79db2f86fea850))
* **controller:** enforce physical capacity and serialise lifecycle decisions ([57e2ea4](https://github.com/xmrflipflop/github-runner-autoscaler/commit/57e2ea477696637e1710edd74f9e0ecb5e2f96b7))
* **controller:** release identities after failed JIT configuration requests ([e3f999e](https://github.com/xmrflipflop/github-runner-autoscaler/commit/e3f999e63f540f44d081108387afff89251d46c2))
* **controller:** revalidate GitHub status before retiring runners ([7013bd1](https://github.com/xmrflipflop/github-runner-autoscaler/commit/7013bd13121368d55553360ec889bc62a6a8f987))
* **deploy:** run compose init as root with minimal capabilities ([94828b8](https://github.com/xmrflipflop/github-runner-autoscaler/commit/94828b8cd7e72be061bd640343d069b8f5ceba1b))
* **docker:** use an empty PID mode for runner containers ([a8f227f](https://github.com/xmrflipflop/github-runner-autoscaler/commit/a8f227fada92c98495d3d4ba0051b68a97e7c141))
* **docker:** validate the negotiated API version, not the daemon maximum ([55b4fa8](https://github.com/xmrflipflop/github-runner-autoscaler/commit/55b4fa88eb10a91bb5ddc3af339bc630e38247f7))
* **docker:** verify effective strict resource limits inside a probe ([245a0dd](https://github.com/xmrflipflop/github-runner-autoscaler/commit/245a0dd563f7b07da2e7749adbcf8d42ea91d90b))
* **examples:** make rootless-dind verify.sh actually verify ([214408e](https://github.com/xmrflipflop/github-runner-autoscaler/commit/214408e9ee71bd62e4cd2fb2a0e6ec302076ff9a))
* **github:** treat a nil scale set lookup result as absent ([2e1d93a](https://github.com/xmrflipflop/github-runner-autoscaler/commit/2e1d93a316312ea904eccb60ee4f0de586b25abb))
* **limits:** disable swap under memory limits and prove enforcement ([91eb270](https://github.com/xmrflipflop/github-runner-autoscaler/commit/91eb27070bc04ccf34b39a22688043d964986d8a))
* **release:** bind recovery candidates to the release in promote.sh ([7717c70](https://github.com/xmrflipflop/github-runner-autoscaler/commit/7717c70c70507c4f3944f5e2246fdb621fb68fc9))
* **release:** verify candidates natively before promotion; operational recovery ([8eecffc](https://github.com/xmrflipflop/github-runner-autoscaler/commit/8eecffc667caf729d37f3b671acb9bc194304049))
* **state:** flush provisioning and cleanup intents before side effects ([8c3e392](https://github.com/xmrflipflop/github-runner-autoscaler/commit/8c3e3927f23faea7c287f273df0ae0de23376c99))


### Miscellaneous Chores

* release 1.0.0 ([d81aff0](https://github.com/xmrflipflop/github-runner-autoscaler/commit/d81aff0ef97ea4794f1e0b2aff973d0685b916a6))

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
