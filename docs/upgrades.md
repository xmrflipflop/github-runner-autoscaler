# Upgrades and rollback

## Controller upgrade

The controller and runner image versions are **independently upgradeable**:
updating the runner image never requires rebuilding the controller image,
and vice versa.

### Prerequisites

- Approval of the new release and its image provenance (signature, SBOM,
  provenance attestation — see docs/security-validation.md).
- A maintenance window: draining or suspending provisioning is safest.
- Backup of controller state if `STATE_DIR` is used (docs/operations.md).

### Procedure

1. **Review** the new `github-runner-autoscaler` release and image
   provenance. Verify the Cosign signature and provenance attestation.

2. **Drain or suspend** provisioning. The simplest safe drain is to stop
   the controller gracefully; it preserves running jobs and removes idle
   runners within `SHUTDOWN_TIMEOUT`:

   ```bash
   docker compose stop controller
   ```

   Alternatively, wait for active jobs to finish where necessary:

   ```bash
   docker compose logs -f controller   # watch for "drain complete"
   ```

3. **Wait for active jobs to finish** where necessary. Do not kill running
   jobs during an ordinary upgrade.

4. **Update `CONTROLLER_IMAGE`** in `.env` to the approved digest. Keeping
   the tag next to the digest (`<tag>@sha256:<digest>`) is recommended: the
   digest is what Docker pulls, the tag keeps the version readable and is
   what Renovate tracks in the examples:

   ```dotenv
   CONTROLLER_IMAGE=ghcr.io/OWNER/github-runner-autoscaler:VERSION@sha256:APPROVED_DIGEST
   ```

   Published tags: `<version>` and `sha-<commit>` are immutable (never
   overwritten); `<major.minor>`, `<major>` and `latest` only move forward to
   newer stable releases (prereleases never move them); `edge` follows
   validated `main` builds and carries its own `sha-edge-<commit>` tag
   (separate from the release `sha-<commit>` namespace). All tags are created
   from a digest that was scanned (per platform), signed and attested before
   promotion.

5. **Pull the new image:**

   ```bash
   docker compose pull controller
   ```

6. **Recreate only the controller container:**

   ```bash
   docker compose up -d --no-deps --force-recreate controller
   ```

7. **Reconcile existing runner state.** The controller re-discovers managed
   containers by ownership label on startup and re-adopts healthy ones.
   Verify:

   ```bash
   docker compose logs -f controller
   # Runners live on the nested daemon, not the host daemon:
   docker compose exec -T docker docker -H unix:///run/ci-docker/docker.sock \
     ps --filter label=io.github-runner-autoscaler.managed=true
   ```

8. **Resume provisioning.** (Automatic once the controller is running.)

9. **Run the smoke test and security validation** workflows.

### Rollback

Rollback consists of restoring the previous approved controller image
digest, subject to any state compatibility requirements:

```dotenv
CONTROLLER_IMAGE=ghcr.io/OWNER/github-runner-autoscaler@sha256:PREVIOUS_DIGEST
```

```bash
docker compose pull controller
docker compose up -d --no-deps --force-recreate controller
```

State written by a newer controller version is ignored safely if the older
version cannot read it (the state format is versioned and corrupt/foreign
state is discarded in favour of label-based reconciliation).

## Runner image upgrade

1. Choose a new approved `ghcr.io/actions/actions-runner` version (or review
   the Renovate PR that proposes it for `examples/*/.env.example`).
2. Obtain its index digest:

   ```bash
   docker buildx imagetools inspect ghcr.io/actions/actions-runner:<version>
   ```

3. Update `RUNNER_IMAGE` to the tag + digest reference, e.g.
   `ghcr.io/actions/actions-runner:<version>@sha256:<index-digest>`. The
   digest is mandatory (`REQUIRE_RUNNER_IMAGE_DIGEST=true`); Docker resolves
   the image by digest, the tag is informational.
4. Recreate the controller (runners are created fresh per job, so no runner
   migration is needed):

   ```bash
   docker compose up -d --no-deps --force-recreate controller
   ```

Because runner automatic updates are disabled (`DisableUpdate: true`), you
must regularly update the runner image digest **before GitHub stops
accepting outdated runner versions**. GitHub's current policy: runners must
be updated within 30 days of a new release or they are disabled. Renovate
proposes runner releases for the example `.env.example` files weekly (see
"Dependency update automation" below), but it never touches your deployed
`.env`: copy the reviewed value into your deployment and keep this on your
maintenance checklist.

## Rootless DinD image upgrade

Renovate proposes new `docker:<version>-dind-rootless` releases (tag and
digest together; only tags with the `-dind-rootless` suffix are considered)
for the example `.env.example`. Updating the DinD image of a running
deployment **interrupts all nested runners** and must be treated as a
separate maintenance operation:

1. Announce a maintenance window.
2. `docker compose pull docker`
3. `docker compose up -d --force-recreate docker` (this removes all nested
   runner containers; the controller re-provisions as needed).
4. Verify the daemon is healthy and re-run the smoke test.

## Dependency update automation

Renovate (`renovate.json`) proposes dependency updates as pull requests:
Go modules, GitHub Actions (SHA-pinned), Dockerfile base images (`ARG
GO_BUILDER` / `ARG RUNTIME_BASE`), and `RUNNER_IMAGE`, `DIND_IMAGE` and
`CONTROLLER_IMAGE` in `examples/*/.env.example` (readable tag and digest in
the same PR).

**Renovate only runs if the hosted Mend Renovate GitHub App
(<https://github.com/apps/renovate>) is installed and has access to this
repository.** The configuration file alone does nothing. To verify it is
active, check for the "Dependency Dashboard" issue Renovate maintains; if it
is missing, no dependency updates are being proposed and runner images will
age out silently. Forks and self-hosted copies must install the App (or run
self-hosted Renovate) themselves.

Dependency PRs for shipped content (Go modules, base images, example images)
use `chore(deps)` and produce a patch release through Release Please;
CI-only updates use `ci(deps)` and do not release. See CONTRIBUTING.md.

## State backup and recovery

See docs/operations.md. Back up `STATE_DIR` contents before upgrades if
persistent state is used; recovery is a restore-then-start operation.