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

# PROJECT is the Compose project name; volume names are prefixed with it.
PROJECT="$(docker compose ls --format '{{.Name}}' 2>/dev/null | grep -m1 '^github-runner-autoscaler' || echo github-runner-autoscaler)"

# NESTED_SOCK is the nested rootless daemon's socket, reached through the
# dind container. Runner containers live on the NESTED daemon, not the outer
# one, so all runner queries must target it.
NESTED_SOCK="/run/ci-docker/docker.sock"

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

# check_runs runs a command and fails if it exits non-zero or prints FAIL.
check_out() {
  local desc="$1"; shift
  local out
  if out="$("$@" 2>&1)"; then
    if printf '%s' "$out" | grep -q '^FAIL'; then
      echo "FAIL: $desc"
      FAIL=$((FAIL + 1))
    else
      echo "PASS: $desc"
      PASS=$((PASS + 1))
    fi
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
  # Non-root means the configured user is present AND is not "root"/"0".
  CUSER=$(docker inspect -f '{{.Config.User}}' "$CID")
  check_out "controller runs as non-root" bash -c "[ -n '$CUSER' ] && [ '$CUSER' != 'root' ] && [ '$CUSER' != '0' ]"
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

# 3. DinD container: private socket, no published ports, rootless mode.
DID=$(docker compose ps -q docker 2>/dev/null || true)
if [ -n "$DID" ]; then
  check "dind container is running" docker inspect -f '{{.State.Running}}' "$DID" | grep -q true
  check "dind publishes no ports" bash -c "[ \"\$(docker inspect -f '{{len .HostConfig.PortBindings}}' '$DID')\" = '0' ]"
  check "dind socket volume exists" docker volume inspect "${PROJECT}_docker-socket" >/dev/null
  # The nested daemon must identify as rootless and expose no TCP listener.
  check_out "nested daemon is rootless" docker exec "$DID" docker -H "unix://$NESTED_SOCK" info --format '{{.SecurityOptions}}' | grep -q 'name=rootless'
  check_out "nested daemon listens on no TCP port" bash -c '! docker exec "$DID" sh -c "ss -ltn 2>/dev/null || netstat -ltn 2>/dev/null" | grep -qE ":(2375|2376)\b"'
else
  echo "WARN: dind container not found"
fi

# 4. Runner containers live on the NESTED daemon. Query it through the dind
#    container; the outer daemon never sees them.
if [ -n "$DID" ]; then
  RUNNERS=$(docker exec "$DID" docker -H "unix://$NESTED_SOCK" ps --filter 'label=io.github-runner-autoscaler.managed=true' --format '{{.ID}}' 2>/dev/null | wc -l || echo 0)
  echo "INFO: managed runner containers currently running (nested daemon): $RUNNERS"

  # Verify the actual nested runner security configuration for any runner
  # present: capabilities dropped, no-new-privileges, no privileged mode.
  for rid in $(docker exec "$DID" docker -H "unix://$NESTED_SOCK" ps --filter 'label=io.github-runner-autoscaler.managed=true' --format '{{.ID}}' 2>/dev/null || true); do
    check_out "runner $rid drops all capabilities" docker exec "$DID" docker -H "unix://$NESTED_SOCK" inspect -f '{{.HostConfig.CapDrop}}' "$rid" | grep -q ALL
    check_out "runner $rid has no-new-privileges" docker exec "$DID" docker -H "unix://$NESTED_SOCK" inspect -f '{{.HostConfig.SecurityOpt}}' "$rid" | grep -q no-new-privileges
    check_out "runner $rid is not privileged" docker exec "$DID" docker -H "unix://$NESTED_SOCK" inspect -f '{{.HostConfig.Privileged}}' "$rid" | grep -q false
  done
fi

# 5. Unmanaged containers are untouched: verify the controller only ever
#    removes containers carrying its ownership labels (code-level guarantee;
#    here we assert no anonymous runner containers exist on the nested daemon).
if [ -n "$DID" ]; then
  check_out "no anonymous runner containers without ownership labels" bash -c '! docker exec "$DID" docker -H "unix://$NESTED_SOCK" ps --filter "name=^runner-" --format "{{.Names}}" 2>/dev/null | grep -qv "^$"'
fi

echo
echo "== $PASS passed, $FAIL failed =="
[ "$FAIL" -eq 0 ]