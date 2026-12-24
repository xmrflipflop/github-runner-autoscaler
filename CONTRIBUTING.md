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
- Dependency updates go through Dependabot PRs and must pass CI; they are
  never deployed automatically.

## Testing

- Unit tests: `go test ./...`
- Race tests: `make test-race`
- Integration tests (require a rootless Docker daemon): `make test-integration`
- E2E tests (require a dedicated GitHub test installation): `make test-e2e`

Privileged and E2E tests must never run against shared or sensitive
infrastructure; use a dedicated disposable environment.

## License

By contributing, you agree that your contributions are licensed under the
project's Apache-2.0 license.