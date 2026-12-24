# External rootless Docker deployment

Runs the `github-runner-autoscaler` controller against an **existing,
dedicated rootless Docker daemon** instead of spawning a privileged
DinD container.

## Why use this instead of the DinD example?

- No privileged container is required on the host running the controller.
- The CI daemon can live on a separate host or VM, giving a cleaner
  isolation boundary than nested containers on a shared kernel.
- The controller talks to one daemon over a private socket or mutual TLS;
  nothing is published to the host network.

## Connection modes

### Unix socket (default)

The external daemon's socket directory is mounted read-only into the
controller at `/run/external-docker`. Set `EXTERNAL_DOCKER_SOCKET_DIR` on
the controller host to the directory containing `docker.sock`.

Example on the daemon host (rootless daemon started with
`dockerd-rootless-setuptool.sh install`):

```bash
# The rootless daemon listens on $XDG_RUNTIME_DIR/docker.sock
# Share only that directory into the controller's container.
```

### Mutual TLS

Set in `.env` / compose environment:

```dotenv
DOCKER_HOST=tcp://ci-docker.internal:2376
DOCKER_TLS_VERIFY=1
DOCKER_CERT_PATH=/run/docker-tls
```

and mount the certificate directory (`ca.pem`, `cert.pem`, `key.pem`)
read-only at `/run/docker-tls`. The controller enforces certificate
authority and hostname verification and rejects plaintext TCP endpoints. Do
not publish the daemon port to the host unless firewalled; prefer an internal
network.

## Deploy

```bash
cd examples/external-rootless-docker
cp .env.example .env   # edit values
mkdir -p secrets && install -m 600 /path/to/github-app.pem secrets/github-app.pem

docker compose config --quiet
docker compose pull
docker compose up -d
docker compose ps
docker compose logs -f controller
```

## Limitations

- The external daemon must be rootless when `REQUIRE_ROOTLESS_DOCKER=true`
  (the default). The controller refuses to start otherwise.
- Runner containers are created on the external daemon; that daemon needs
  the runner image available or pullable.
- Resource limits follow the same aggregate/strict semantics as the DinD
  deployment (`docs/configuration.md`).