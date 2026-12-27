#!/usr/bin/env python3
"""Hardening drift test for the shipped Compose deployments.

The canonical single-scale-set stack (examples/rootless-dind) and the
multi-scale-set stack (examples/multi-scale-set) are self-contained files:
Compose `extends` cannot share their services because Compose interpolates the
whole base file, which would leak the canonical file's required
single-scale-set variables. This test renders both with
`docker compose config --format json` (no daemon needed) and fails when their
security-relevant settings diverge:

  - the init and docker services must be identical;
  - the controller services must share every hardening control (user,
    privileges, read-only root, init, capabilities, no-new-privileges, core
    dumps, logging, resource limits, restart and shutdown policy, socket
    mount, health dependency, no ports, no host namespaces) and the shared
    infrastructure environment;
  - every bind mount of the multi-scale-set controller is read-only with
    create_host_path disabled, and no Docker socket of the host is mounted;
  - the multi-scale-set controller sets CONFIG_FILE and none of the legacy
    single-scale-set variables (the controller rejects the combination).

Run: python3 test/compose/hardening_test.py
"""

import json
import os
import shutil
import subprocess
import sys
import tempfile

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

# Placeholder values for the variables each stack requires.
ENV = {
    "CONTROLLER_IMAGE": "example.invalid/controller:test",
    "RUNNER_IMAGE": "example.invalid/runner@sha256:" + "0" * 64,
    "DIND_IMAGE": "example.invalid/dind@sha256:" + "1" * 64,
    "GITHUB_URL": "https://github.com/example/repo",
    "GITHUB_APP_CLIENT_ID": "Iv1.example",
    "GITHUB_APP_INSTALLATION_ID": "1",
}

LEGACY_VARIABLES = {
    "GITHUB_URL", "GITHUB_APP_CLIENT_ID", "GITHUB_APP_INSTALLATION_ID",
    "GITHUB_APP_PRIVATE_KEY_FILE", "GITHUB_APP_TOKEN_FILE", "SCALESET_NAME",
    "SCALESET_LABELS", "RUNNER_GROUP", "MIN_IDLE_RUNNERS", "MAX_RUNNERS",
    "MAX_CONCURRENT_PROVISIONING", "RUNNER_REGISTRATION_TIMEOUT",
    "RUNNER_IDLE_TIMEOUT", "RUNNER_MAX_LIFETIME",
}

CONTROLLER_HARDENING = [
    "user", "privileged", "read_only", "init", "cap_drop", "cap_add",
    "security_opt", "ulimits", "logging", "mem_limit", "memswap_limit",
    "cpus", "pids_limit", "restart", "stop_grace_period", "depends_on",
    "ports", "network_mode", "pid", "ipc", "devices", "userns_mode",
]

SHARED_ENVIRONMENT = [
    "DOCKER_HOST", "REQUIRE_ROOTLESS_DOCKER", "REQUIRE_RUNNER_IMAGE_DIGEST",
    "ALLOW_PAT_AUTH", "RUNNER_RESOURCE_LIMIT_MODE", "STATE_DIR", "HEALTH_ADDR",
    "LOG_LEVEL", "LOG_FORMAT", "CONTROLLER_INSTANCE_ID", "RUNNER_IMAGE",
    "SHUTDOWN_TIMEOUT",
]


def render(example):
    """Render an example stack from a scratch copy with placeholder inputs."""
    tmp = tempfile.mkdtemp(prefix="compose-drift-")
    try:
        dst = os.path.join(tmp, example)
        shutil.copytree(os.path.join(ROOT, "examples", example), dst)
        os.makedirs(os.path.join(dst, "secrets"), exist_ok=True)
        for name in ("config.yaml", os.path.join("secrets", "github-app.pem")):
            with open(os.path.join(dst, name), "w", encoding="utf-8") as f:
                f.write("placeholder\n")
        env = dict(os.environ)
        env.update(ENV)
        env.pop("COMPOSE_FILE", None)
        env.pop("COMPOSE_PROJECT_NAME", None)
        out = subprocess.run(
            ["docker", "compose", "--project-directory", dst, "-f", os.path.join(dst, "compose.yaml"),
             "config", "--format", "json"],
            check=True, capture_output=True, text=True, env=env, cwd=dst,
        )
        cfg = json.loads(out.stdout)
        return normalise(cfg, dst)
    finally:
        shutil.rmtree(tmp)


def normalise(cfg, directory):
    """Drop values that legitimately differ (project name, paths)."""
    def strip(value):
        if isinstance(value, dict):
            return {k: strip(v) for k, v in value.items()}
        if isinstance(value, list):
            return [strip(v) for v in value]
        if isinstance(value, str):
            return value.replace(directory, "<dir>")
        return value
    services = strip(cfg["services"])
    for svc in services.values():
        svc.pop("networks", None)
    return services


def main():
    failures = []
    canonical = render("rootless-dind")
    multi = render("multi-scale-set")

    for name in ("init", "docker"):
        if canonical[name] != multi[name]:
            failures.append(f"service {name!r} differs between the stacks:\n"
                            f"  canonical: {json.dumps(canonical[name], sort_keys=True)}\n"
                            f"  multi:     {json.dumps(multi[name], sort_keys=True)}")

    c, m = canonical["controller"], multi["controller"]
    for key in CONTROLLER_HARDENING:
        if c.get(key) != m.get(key):
            failures.append(f"controller.{key} differs: canonical={c.get(key)!r} multi={m.get(key)!r}")
    for key in SHARED_ENVIRONMENT:
        if c["environment"].get(key) != m["environment"].get(key):
            failures.append(f"controller environment {key} differs: canonical={c['environment'].get(key)!r} "
                            f"multi={m['environment'].get(key)!r}")

    if m["environment"].get("CONFIG_FILE") != "/etc/autoscaler/config.yaml":
        failures.append("multi-scale-set controller must set CONFIG_FILE=/etc/autoscaler/config.yaml")
    leaked = sorted(LEGACY_VARIABLES & set(m["environment"]))
    if leaked:
        failures.append(f"multi-scale-set controller sets legacy variables {leaked}; the controller rejects them with CONFIG_FILE")

    for stack, svc in (("canonical", c), ("multi", m)):
        for vol in svc.get("volumes", []):
            src = str(vol.get("source", ""))
            if "docker.sock" in src or src.startswith("/var/run") or src.startswith("/run/docker"):
                failures.append(f"{stack} controller mounts a host Docker socket: {vol}")
            if vol.get("target") == "/run/ci-docker" and not vol.get("read_only"):
                failures.append(f"{stack} controller mounts the private socket volume writable")
            if vol.get("type") == "bind":
                if not vol.get("read_only"):
                    failures.append(f"{stack} controller bind mount {vol.get('target')} is not read-only")
                if vol.get("bind", {}).get("create_host_path", True):
                    failures.append(f"{stack} controller bind mount {vol.get('target')} would create a missing host path")
    targets = {v.get("target") for v in m.get("volumes", [])}
    for want in ("/etc/autoscaler/config.yaml", "/run/secrets/github-app.pem", "/run/ci-docker",
                 "/var/lib/github-runner-autoscaler"):
        if want not in targets:
            failures.append(f"multi-scale-set controller lacks the {want} mount")

    if failures:
        print("Compose hardening drift detected:", file=sys.stderr)
        for f in failures:
            print("  - " + f, file=sys.stderr)
        return 1
    print("OK: init/docker identical; controller hardening and shared environment match across both stacks")
    return 0


if __name__ == "__main__":
    sys.exit(main())
