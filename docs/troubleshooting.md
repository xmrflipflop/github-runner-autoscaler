# Troubleshooting

## Controller refuses to start: "daemon does not identify as rootless"

The configured Docker daemon is not rootless (or `REQUIRE_ROOTLESS_DOCKER`
is true and the daemon lacks the `name=rootless` security option). Fix the
daemon (use the rootless DinD image or an external rootless daemon), or set
`REQUIRE_ROOTLESS_DOCKER=false` only after reading
`docs/threat-model.md` and accepting the documented risks.

## Rootless DinD container exits: user namespace creation denied

Ubuntu 23.10+ (and other hosts with AppArmor's unprivileged user namespace
restriction) block rootlesskit inside the `docker` service. Symptoms: the
`docker` service restarts repeatedly and its logs mention user namespaces or
`newuidmap`. On such hosts allow unprivileged user namespaces (the CI
integration gate does the same):

```bash
sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0
```

Persist it in `/etc/sysctl.d/` after reviewing the security trade-off for
your host.

## Controller refuses to start: "strict resource limit probe failed"

`RUNNER_RESOURCE_LIMIT_MODE=strict` verifies inside a probe container that
the kernel actually enforces the configured memory, CPU and PID limits. The
error names each unenforced resource. Nested rootless daemons often lack
cgroup delegation; use `aggregate` mode (outer DinD budget) or a daemon with
delegated cgroup v2 controllers.

## Controller refuses to start: "remote Docker endpoint ... requires DOCKER_TLS_VERIFY=1"

A remote (`tcp://`/`tls://`) `DOCKER_HOST` was configured without mutual TLS.
Set `DOCKER_TLS_VERIFY=1` and `DOCKER_CERT_PATH` to a directory containing
`ca.pem`, `cert.pem` and `key.pem`. Plaintext TCP is never accepted and TLS
verification is never disabled; use a Unix socket for local deployments.

## Controller refuses to start: "GITHUB_APP_PRIVATE_KEY_FILE: ... permission denied"

The key is bind-mounted with its host owner and mode, and the controller
runs as uid 1000. Make the host file readable by uid 1000 and nobody else:

```bash
sudo chown 1000:1000 secrets/github-app.pem
sudo chmod 0400 secrets/github-app.pem
```

Do not make it group- or world-readable instead. If `docker compose up`
reports that the bind source path does not exist, the key is missing:
the mount sets `create_host_path: false`, so Docker does not create it.

## Runner image digest enforcement fails

`REQUIRE_RUNNER_IMAGE_DIGEST=true` requires `RUNNER_IMAGE` to be a
`repo@sha256:<64 hex>` reference. Obtain the digest:

```bash
docker buildx imagetools inspect ghcr.io/actions/actions-runner:<version>
```

and set `RUNNER_IMAGE=ghcr.io/actions/actions-runner@sha256:<digest>`.

## Scale set not created / permission errors

Verify the GitHub App has the repository permission *Administration: Read &
write* (repository-level scale sets) or the organisation permission
*Self-hosted runners: Read & write* (organisation-level scale sets), and is
installed on the target repository or organisation. Check `GITHUB_APP_INSTALLATION_ID` matches the installation.

## Runners never start

1. `docker compose logs -f controller` — look for provisioning errors.
2. `docker compose run --rm controller preflight` — verifies Docker and the
   runner image.
3. Check the nested daemon: `docker compose exec docker docker -H
   unix:///run/ci-docker/docker.sock info`.
4. Confirm the runner image is pullable from the nested daemon.

## Jobs stay queued

- Capacity may be exhausted (`MAX_RUNNERS`); check the nested daemon (a
  host-level `docker ps` does not show runners):
  `docker compose exec -T docker docker -H unix:///run/ci-docker/docker.sock ps --filter label=io.github-runner-autoscaler.managed=true`.
- The scale set label may not match `runs-on` in the workflow
  (`SCALESET_LABELS`).
- The runner group may not match (`RUNNER_GROUP`).

## Stale containers accumulate

The controller removes only containers carrying its ownership labels
(`io.github-runner-autoscaler.managed=true` and the matching instance).
Unmanaged containers are never deleted by design. If you renamed
`CONTROLLER_INSTANCE_ID`, old containers from the previous instance are
outside its ownership scope; remove them manually after inspection.

## Controller restart lost tracking

Reconciliation relies on Docker ownership labels and (optionally)
`STATE_DIR`. Without persisted state, running containers are re-adopted by
label; exited ones are removed. If `STATE_DIR` is configured and corrupted,
the controller starts fresh rather than trusting bad state — verify the
state volume if recovery looks wrong.

## High memory / CPU on the host

Aggregate mode shares the DinD budget. Reduce `DIND_MEMORY`/`DIND_CPUS`, or
switch to `RUNNER_RESOURCE_LIMIT_MODE=strict` with per-runner limits (see
the `compose.runner-limits.yaml` overlay) if the nested daemon supports
cgroup enforcement.

## Provisioning paused: "Docker inventory failed" / "persistent state write failed"

- `Docker inventory failed; provisioning is blocked`: the daemon did not
  answer a listing. Running jobs are preserved; provisioning resumes after
  the next successful listing (30 s). Check the daemon (`docker compose ps
  docker`, its logs) and `global_inventory_valid`.
- `persistent state write failed; new provisioning is blocked`: `STATE_DIR`
  is unwritable (full disk, lost volume, wrong owner). Fix it; the next
  scheduling pass writes the state and provisioning resumes
  (`state_healthy 1`).

## Container quarantined / "cannot be attributed"

The container's ownership labels are incomplete or conflict with the
configuration. It holds capacity and is never touched automatically; follow
[operations: quarantined containers](operations.md#quarantined-containers).

## Jobs wait while capacity is free / "declining job offers"

- One job per `global.admission.max_probe_slots` may be admitted beyond free
  capacity so a waiting scale set's demand becomes visible; it runs as soon
  as a slot frees. With `0` a scale set whose demand is invisible waits
  until free capacity is shared with it.
- `job admission commitments exceed free capacity plus the probe budget`:
  capacity was consumed after a long poll was issued; nothing new is
  admitted until outstanding polls return (about a minute).
- `declining job offers beyond the admitted capacity`: GitHub assigned more
  jobs than advertised; the declined jobs are requeued by GitHub.
- `ambiguous creation not visible yet; holding its capacity`: a container
  creation timed out; the slot is held up to 4 minutes (or until the
  container appears).
- `container of an ambiguous creation appeared after its capacity reservation
  was released`: the daemon completed a timed-out creation after the hold
  (`scale_set_late_creations_total` increments). The container is counted,
  provisioning pauses while over capacity, and the container is retired
  after the registration timeout. Repeated occurrences mean the daemon takes
  minutes to create containers: check its storage driver, disk and load.

## Scale set unhealthy: "remote scale set ... no longer exists"

The remote scale set was deleted or recreated in GitHub. The controller
re-resolves it (creating it again when absent) and adopts the new ID only
after the runners of the old one drained; until then the scale set provisions
nothing. Let running jobs finish; exited containers are removed automatically.

## Multi-scale-set deployments

See the troubleshooting table in
[multi-scale-set.md](multi-scale-set.md#troubleshooting): legacy variables
combined with `CONFIG_FILE`, startup refused because a removed or
re-identified scale set still owns runners, degraded readiness of one scale
set, and over-capacity after a reduced limit.

## Getting more information

```bash
LOG_LEVEL=debug docker compose up -d --force-recreate controller
docker compose logs -f controller
```

Debug logs are redacted; they never contain secrets.