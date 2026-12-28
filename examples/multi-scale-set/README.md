# Multi-scale-set deployment example

One `github-runner-autoscaler` controller manages several runner scale sets
(for example three personal repositories) from `config.yaml`, sharing one
dedicated rootless Docker-in-Docker daemon and one global runner budget.
Uses only published images; nothing is built on the host.

The `init` and `docker` services are identical to the canonical
[single-scale-set example](../rootless-dind/README.md), and the controller
service has the same hardening; CI enforces this with
`test/compose/hardening_test.py`. Everything in the canonical README about
the rootless daemon, volume initialisation, private key ownership, health
checks and upgrades applies here unchanged.

## Architecture

```text
repo-a ── scale set "docker-ci" ── session ──┐
repo-b ── scale set "docker-ci" ── session ──┤
repo-c ── scale set "docker-ci" ── session ──┘
                                            │
                 controller (one process, one event loop)
                 ├── authentication profiles
                 ├── per-scale-set lifecycle state
                 ├── global capacity scheduler (round-robin)
                 ├── reconciliation
                 └── persistent state
                                            │
                                 private Unix socket
                                            │
                      docker (rootless DinD, shared budget)
                       ├── runner (repo-a)
                       ├── runner (repo-b)
                       ├── runner (repo-c)
                       └── runner (repo-a)
```

GitHub has no account-level runner registration for personal accounts:
each personal repository gets its own repository-level scale set. One GitHub
App installation that covers all of them is enough.

## Prerequisites

- Docker Engine with Compose v2.
- A controller image that supports `CONFIG_FILE` (see `CHANGELOG.md`).
- A GitHub App installed on every repository/organisation in `config.yaml`,
  with repository permission *Administration: Read & write* (repository
  scale sets) or organisation permission *Self-hosted runners: Read & write*
  (organisation scale sets). See [docs/authentication.md](../../docs/authentication.md).
- Each App private key saved under `secrets/`, readable by uid 1000 only.

## Deploy

```bash
cd examples/multi-scale-set
cp .env.example .env               # images, budgets, instance ID
cp config.example.yaml config.yaml # scale sets, authentication, capacity
# Edit config.yaml: client_id, installation_id and github_url values.

install -m 600 /path/to/github-app.pem secrets/github-app.pem   # as uid 1000
# or: sudo install -m 400 -o 1000 -g 1000 /path/to/github-app.pem secrets/github-app.pem

docker compose config --quiet
docker compose run --rm --no-deps controller validate-config   # prints the effective configuration
docker compose pull
docker compose up -d
docker compose logs -f controller
```

`validate-config` prints every scale set with its effective values and where
each value came from (`scale_set`, `defaults` or `built-in`). It never prints
key contents, tokens or JIT configurations.

Workflows keep targeting their scale set name; no special syntax is needed:

```yaml
jobs:
  build:
    runs-on: docker-ci
    steps:
      - run: echo "Running on an ephemeral runner"
```

## Several authentication profiles

Every profile needs its own key mount. Uncomment the second bind mount in
`compose.yaml` (or add one per profile) and reference the mounted path in
`config.yaml`:

```yaml
authentication:
  organisation-github-app:
    type: github-app
    client_id: "..."
    installation_id: 87654321
    private_key_file: /run/secrets/organisation-app.pem
```

A profile is bound to one GitHub host; using one profile for scale sets on
different hosts is rejected.

## Capacity

- `global.max_runners` limits runner containers that exist or may exist,
  across all scale sets. It counts provisioning, idle, running, unknown and
  cleanup-pending runners and ambiguous creations.
- It is not an unconditional hard limit. A creation whose Docker response was
  lost holds its slot for a bounded window (4 minutes and two complete
  inventories without the container). If the daemon creates that container
  after the window, it is adopted and counted but the limit is exceeded until
  the runner is retired after the registration timeout. See
  [physical capacity accounting](../../docs/multi-scale-set.md#physical-capacity-accounting).
- `max_runners` per scale set is its own limit. The sum may exceed the global
  limit; the scheduler shares the global budget round-robin, job demand
  first, warm pools last.
- `min_idle_runners` is a warm-pool target, not a reservation.

With the shipped example (global 4; repo-a 3, repo-b 2, repo-c 1), when all
three repositories queue jobs the allocation is 2/1/1; when only repo-a has
jobs it may use 3.

## Shared resources: not a security boundary between repositories

All scale sets share one daemon, its aggregate CPU/memory/PID budget
(`DIND_*`) and the host kernel. In aggregate mode one repository's jobs can
consume resources another repository's jobs need, and runners of different
repositories share the daemon's default bridge network. Separate scale sets
are an operational separation, not hostile-tenant isolation: use separate
deployments (separate daemons, ideally separate hosts) for workloads of
different trust levels. See [docs/threat-model.md](../../docs/threat-model.md).

## Adding, draining and removing scale sets

- **Add:** append an entry, run `validate-config`, `docker compose up -d`.
- **Remove:** first set `max_runners: 0` and `min_idle_runners: 0`, recreate
  the controller, wait until the scale set owns no runners
  (`github_runner_autoscaler_scale_set_physical_runners{scale_set="..."} 0`
  or no containers with its `scale-set-local-id` label), then delete the
  entry. The controller refuses to start while a removed scale set still
  owns runners, and never deletes remote scale sets.
- **Never** change a scale set's `id`, `github_url` or `name` while it owns
  runners; drain it and add a new entry instead.

See [docs/operations.md](../../docs/operations.md) for details and
[docs/upgrades.md](../../docs/upgrades.md) for migrating from a
single-scale-set deployment.
