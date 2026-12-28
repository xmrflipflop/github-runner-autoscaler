# Authentication

## GitHub App authentication (default and recommended)

The controller authenticates to GitHub exclusively through a GitHub App.
The private key is loaded directly from a mounted file:

```dotenv
GITHUB_URL=https://github.com/example/example-repo
GITHUB_APP_CLIENT_ID=Iv1....
GITHUB_APP_INSTALLATION_ID=12345
GITHUB_APP_PRIVATE_KEY_FILE=/run/secrets/github-app.pem
```

### Minimum GitHub App permissions

Per GitHub's [Actions Runner Controller authentication
documentation](https://docs.github.com/en/actions/tutorials/use-actions-runner-controller/authenticate-to-the-api),
which covers the same scale set API used by `github.com/actions/scaleset`
(create/discover scale sets, runner groups, JIT runner configuration):

- **Repository-level scale sets** (repository permissions):
  - *Administration*: Read & write — required to create and manage the
    scale set, its runners and JIT runner configuration.
  - *Metadata*: Read-only — granted to every GitHub App automatically.
- **Organisation-level scale sets** (organisation permissions):
  - *Self-hosted runners*: Read & write. *Administration* is not required at
    organisation scope.
- **Subscription**: none required.

There is no separate "scale set" permission. *Self-hosted runners* exists
only as an organisation permission, so it does not appear for Apps owned by
or installed on a personal account.

Install the App only on the repositories (or organisation) it manages:
*Administration: Read & write* on an "All repositories" installation grants
administrative control over every repository of the account.

Enterprise-level registration is **not** supported: it is not validated
against the Scale Set Client and is therefore excluded (fail closed).

### Key handling rules

The private key must never be:

- passed as a command-line argument,
- embedded in an environment variable,
- written to a temporary file,
- included in the image,
- stored in Terraform state,
- logged, or
- passed to runner containers.

The controller reads the key from `GITHUB_APP_PRIVATE_KEY_FILE`, validates
the PEM format and required configuration **before** contacting GitHub, and
registers the key material in the redaction registry so it cannot appear in
logs, errors or diagnostics.

### Key rotation

Rotate keys through a controlled controller restart:

1. Generate a new App key pair in GitHub.
2. Update the mounted `github-app.pem`.
3. Recreate the controller container (`docker compose up -d --force-recreate
   --no-deps controller`).
4. Verify with `validate-config` and the smoke test workflow.

More advanced signing providers (KMS/HSM-backed JWT signing) can be added
via the SDK's `NewClientWithJWTProvider` if justified; they are not
implemented here.

## Authentication profiles (multiple scale sets)

With `CONFIG_FILE`, GitHub App credentials are named profiles under
`authentication:` and each scale set references one (directly or through
`defaults.authentication`). One App installation with access to several
repositories serves all of their scale sets; separate organisations or trust
boundaries use separate profiles (and, ideally, separate Apps). Each profile
is bound to one GitHub host: using a profile for scale sets on different
hosts is rejected. Every scale set gets its own scoped Scale Set SDK client
instance, so the SDK's internal token handling is never shared between scale
sets. Only the controller's own REST installation-token cache (used for
runner status lookups) is shared, and only between scale sets with the same
API endpoint, App and installation (keyed by all three; covered by
`TestFactorySharesTokenCachesOnlyForTheSameInstallation`). Every key file needs its own read-only
mount and must be readable by uid 1000 only. Permissions are the same as
above. PAT authentication is not available in file mode. See
[multi-scale-set.md](multi-scale-set.md#authentication-profiles).

## PAT authentication (opt-in, discouraged)

Personal access token authentication is **disabled by default**. To enable:

```dotenv
ALLOW_PAT_AUTH=true
GITHUB_APP_TOKEN_FILE=/run/secrets/github-token
```

Requirements when enabled:

- The token is read from a mounted file, never a CLI argument.
- A security warning is logged at startup.
- The token is registered for redaction and never exposed to runner
  containers.
- Broad credentials are unnecessary; scope any PAT to the minimum required
  or use a GitHub App instead.

## Secret redaction

The controller redacts sensitive values from:

- structured logs (redacting `slog.Handler`),
- SDK errors and HTTP response bodies (errors are detached from chains
  that could carry secrets),
- Docker API errors,
- configuration dumps (`validate-config` prints sanitised fields only),
- metrics (no secret-bearing labels),
- diagnostic endpoints.

Automated tests inject recognisable secret values and assert they never
appear in application output.

Core dumps: the distroless runtime does not enable core dumps; deployment
should additionally set `ulimit -c 0` or equivalent via the container
runtime. Secret protection in process memory is inherently limited: a
compromised process can inspect memory. This is documented rather than
claimed as solved.