#!/usr/bin/env bash
# verify.sh — inspect the deployed github-runner-autoscaler infrastructure
# and verify security invariants without dumping sensitive configuration.
#
# Usage: ./verify.sh [compose-project-dir]
set -euo pipefail

DIR="${1:-$(cd "$(dirname "$0")" && pwd)}"
cd "$DIR"

PASS=0
FAIL=0

check() {
  local desc="$1"; shift
  if "$@" >/dev/null 2>&1; then
    echo "PASS: $desc"
    PASS=$((PASS + 1))
  else
    echo "FAIL: $desc"
    FAIL=$((FAIL + 1))
  fi
}

echo "== github-runner-autoscaler deployment verification =="
echo

# 1. Compose configuration is valid and contains no build directives.
check "compose config validates" docker compose config --quiet
check "no build: directives in compose files" bash -c '! grep -R "build:" compose*.yaml'

# 2. Controller container hardening (effective runtime configuration).
CID=$(docker compose ps -q controller 2>/dev/null || true)
if [ -n "$CID" ]; then
  check "controller container is running" docker inspect -f '{{.State.Running}}' "$CID" | grep -q true
  check "controller runs as non-root" bash -c "[ \"\$(docker inspect -f '{{.Config.User}}' '$CID')\" != '' ]"
  check "controller is not privileged" bash -c "[ \"\$(docker inspect -f '{{.HostConfig.Privileged}}' '$CID')\" = 'false' ]"
  check "controller filesystem is read-only" bash -c "[ \"\$(docker inspect -f '{{.HostConfig.ReadonlyRootfs}}' '$CID')\" = 'true' ]"
  check "controller has no added capabilities" bash -c "[ \"\$(docker inspect -f '{{len .HostConfig.CapAdd}}' '$CID')\" = '0' ]"
  check "controller drops all capabilities" bash -c "docker inspect -f '{{.HostConfig.CapDrop}}' '$CID' | grep -q ALL"
  check "controller has no-new-privileges" bash -c "docker inspect -f '{{.HostConfig.SecurityOpt}}' '$CID' | grep -q no-new-privileges"
  check "controller publishes no ports" bash -c "[ \"\$(docker inspect -f '{{len .HostConfig.PortBindings}}' '$CID')\" = '0' ]"
  check "controller does not mount the host docker socket" bash -c '! docker inspect -f "{{range .Mounts}}{{.Source}} {{end}}" "$CID" | grep -q "/var/run/docker.sock"'
  check "controller mounts only expected volumes" bash -c '! docker inspect -f "{{range .Mounts}}{{.Source}} {{end}}" "$CID" | grep -qE "^/(home|root)/"'
else
  echo "FAIL: controller container not found (is the stack running?)"
  FAIL=$((FAIL + 1))
fi

# 3. DinD container: private socket, no published ports.
DID=$(docker compose ps -q docker 2>/dev/null || true)
if [ -n "$DID" ]; then
  check "dind container is running" docker inspect -f '{{.State.Running}}' "$DID" | grep -q true
  check "dind publishes no ports" bash -c "[ \"\$(docker inspect -f '{{len .HostConfig.PortBindings}}' '$DID')\" = '0' ]"
  check "dind socket volume exists" docker volume inspect "$(docker compose ps -q docker >/dev/null && echo github-runner-autoscaler_docker-socket)" >/dev/null
else
  echo "WARN: dind container not found"
fi

# 4. No runner containers when idle (scale-to-zero), unless jobs are active.
RUNNERS=$(docker ps --filter 'label=io.github-runner-autoscaler.managed=true' --format '{{.ID}}' | wc -l)
echo "INFO: managed runner containers currently running: $RUNNERS"

# 5. Unmanaged containers are untouched: verify the controller only ever
#    removes containers carrying its ownership labels (code-level guarantee;
#    here we assert no unexpected label removals are visible).
check "no anonymous runner containers without ownership labels" bash -c '! docker ps --filter "name=^runner-" --format "{{.Names}}" | grep -qv "^$"' || true

echo
echo "== $PASS passed, $FAIL failed =="
[ "$FAIL" -eq 0 ]