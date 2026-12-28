# Contributing

## Principles

This project prioritises security, simplicity, maintainability, operational
reliability and minimal dependencies. Contributions should:

- prefer official libraries and images,
- keep configuration stable and documented,
- fail closed rather than silently weakening protections,
- avoid overengineering and unnecessary abstractions,
- not mark incomplete features as implemented.

## Development setup

```bash
go version   # 1.27+
make build
make test
make test-race
make lint    # requires golangci-lint
```

## Before opening a pull request

```bash
make fmt vet test-race govulncheck
```

- Add or update tests for lifecycle, reconciliation and security-sensitive
  logic. Coverage targets prioritise these areas over superficial coverage.
- Do not introduce shell command execution where typed SDK APIs suffice.
- Do not enable arbitrary Docker configuration injection.
- Keep privileged control-plane capabilities away from workflow code.
- Never log secrets; use the redaction registry for anything sensitive.

## Commit and PR guidelines

- Small, focused changes; one logical change per PR.
- Reference issues and explain the security impact of changes.
- Use Conventional Commits (`feat:`, `fix:`, `docs:`, `ci:`, `chore:` ...).
  Release Please derives versions and `CHANGELOG.md` from them; never
  hand-edit released changelog sections.
- Dependency updates arrive as Renovate PRs (see below) and must pass CI;
  non-major updates are automerged once every check passes, major updates
  need a manual review. Nothing is ever deployed automatically.

## Dependency updates (Renovate)

Dependencies are managed by [Renovate](https://docs.renovatebot.com/) using
`renovate.json`. **The configuration alone never runs anything**: the hosted
[Mend Renovate GitHub App](https://github.com/apps/renovate) must be installed
and granted access to this repository (repository settings -> GitHub Apps).
Once installed, Renovate opens a "Dependency Dashboard" issue; if that issue
does not exist, Renovate is not running. Dependabot is not used.

What Renovate tracks:

- Go modules (`go.mod`), grouped in one PR.
- GitHub Actions (pinned commit SHAs with the version in a comment), grouped.
- Dockerfile base images via `ARG GO_BUILDER` / `ARG RUNTIME_BASE` defaults
  (tag + digest).
- `RUNNER_IMAGE`, `DIND_IMAGE` and `CONTROLLER_IMAGE` in
  `examples/*/.env.example`. These values must stay in the form
  `<image>:<tag>@sha256:<digest>` so Renovate updates the readable tag and
  the immutable digest together in one PR.
- The Go version pinned in workflows.

Automerge: minor, patch, digest and pin updates are merged by Renovate itself
(`platformAutomerge: false`) once **every** status check on the PR has
passed; a failing or pending check blocks the merge. GitHub native
auto-merge is not used. `main` is protected by repository rulesets: pull
requests with one approval, and the CI (*Build and test*, *Lint*, *Build
controller image (no push)*) and Security (*Dependency vulnerability scan*,
*Secret scan*, *Shell scripts (ShellCheck + verify.sh tests)*, *Container
image scan*) checks are required without bypass. Renaming one of these jobs
requires updating the ruleset.
Major updates are never automerged. An automerged `chore(deps)` commit
publishes `edge` and updates the Release Please PR; stable releases still
need the release PR merged manually and a qualifying E2E run on that tree.

Commit types and releases:

| Update | Commit type | Release Please effect |
| --- | --- | --- |
| Go modules, Dockerfile base images, example images | `chore(deps)` | patch release ("Dependencies" section) |
| GitHub Actions, workflow Go version | `ci(deps)` | no release (CI only) |

`chore(deps)` produces a patch release because `release-please-config.json`
declares a visible changelog section for type `chore` with scope `deps`
(other `chore:` commits stay hidden and do not trigger releases). Release
Please releases whenever a visible changelog entry exists and bumps the patch
version unless a commit is `feat` or breaking.

Validate configuration changes locally:

```bash
npx --yes --package renovate -- renovate-config-validator --strict --no-global renovate.json
# Optional: show what Renovate extracts/looks up (no PRs, no pushes)
LOG_LEVEL=debug npx --yes --package renovate -- renovate --platform=local --dry-run=lookup
```

## Release and image publishing

Release Please (`.github/workflows/release-please.yaml`) maintains the
release PR; merging it creates the tag and GitHub release and calls the
reusable `.github/workflows/publish.yaml` directly. Pushes to `main` publish
the `edge` channel (`.github/workflows/edge.yaml`). `publish.yaml` pushes
one candidate digest, scans each platform, signs and attests it, verifies
the signature and attestations, and only then promotes tags with the guards
in `.github/scripts/promote.sh`. When changing the publish flow run:

```bash
actionlint
shellcheck -x .github/scripts/promote.sh test/workflow/*.sh
bash test/workflow/promote_test.sh
```

## Testing

- Unit tests: `go test ./...`
- Publish promotion guards: `bash test/workflow/promote_test.sh`
- Race tests: `make test-race`
- Integration tests (require a rootless Docker daemon): `make test-integration`.
  Set `INTEGRATION_REQUIRED=true` to turn every skip into a failure (CI and
  the release gate always do).
- E2E tests (require a dedicated GitHub test installation): `make test-e2e`.
  The live tests skip when no `E2E_*` variable is set; once any is set (or
  `E2E_REQUIRED=true`), missing prerequisites fail. The contract is
  documented in `test/e2e/e2e_test.go` and `.github/workflows/e2e.yaml`.
  Offline helper tests: `go test -tags e2e -run TestUnit ./test/e2e/...`.

Privileged and E2E tests must never run against shared or sensitive
infrastructure; use a dedicated disposable environment.

## License

By contributing, you agree that your contributions are licensed under the
project's Apache-2.0 license.