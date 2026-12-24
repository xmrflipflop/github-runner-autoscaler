#!/usr/bin/env bash
# verify.sh — inspect a deployed rootless-DinD github-runner-autoscaler stack
# and verify its security invariants without dumping sensitive configuration
# (no environment dumps, no full `docker inspect` output: every query uses a
# targeted Go template).
#
# Usage: ./verify.sh [compose-project-dir]
#
# Result classes:
#   PASS          the check ran and the invariant holds
#   FAIL          the check ran and the invariant is violated, OR the check
#                 could not obtain the data it needs (docker error, missing
#                 container, unreachable daemon): failures are never PASS
#   NOT EXECUTED  the subject of the check does not exist, e.g. per-runner
#                 checks while no runner container exists (an idle stack);
#                 counted separately, neither PASS nor FAIL
#
# Exit status is non-zero when at least one check FAILED.
#
# Environment:
#   COMPOSE_PROJECT_NAME  Compose project name override (default: read from
#                         the com.docker.compose.project container label).
#   VERIFY_NESTED_SOCK    Nested daemon socket path inside the dind container
#                         (default: /run/ci-docker/docker.sock).
#
# The script can be sourced (e.g. by verify_test.sh) without running main.

PASS=0
FAIL=0
NOTRUN=0

# Runner containers live on the NESTED rootless daemon, reached through the
# dind container. The outer daemon never sees them.
NESTED_SOCK="${VERIFY_NESTED_SOCK:-/run/ci-docker/docker.sock}"
MANAGED_LABEL="io.github-runner-autoscaler.managed"
RUNNER_UID=1001

# Container mount destinations the controller may have. Anything else fails.
CONTROLLER_SOCKET_DEST="/run/ci-docker"
CONTROLLER_STATE_DEST="/var/lib/github-runner-autoscaler"
CONTROLLER_KEY_DEST="/run/secrets/github-app.pem"

# Populated by main.
CID=""     # controller container (outer daemon)
DID=""     # dind container (outer daemon)
PROJECT="" # compose project name (volume name prefix)

# Targeted inspect templates. Never replace these with a full inspect.
T_RUNNING='{{.State.Running}}'
T_USER='{{.Config.User}}'
T_PRIVILEGED='{{.HostConfig.Privileged}}'
T_READONLY='{{.HostConfig.ReadonlyRootfs}}'
T_CAPADD='{{range .HostConfig.CapAdd}}{{println .}}{{end}}'
T_CAPDROP='{{range .HostConfig.CapDrop}}{{println .}}{{end}}'
T_SECOPT='{{range .HostConfig.SecurityOpt}}{{println .}}{{end}}'
# shellcheck disable=SC2016 # $p/$b are Go template variables, not shell
T_PORTS='{{if .HostConfig.PublishAllPorts}}publish-all{{println}}{{end}}{{if eq .HostConfig.NetworkMode "host"}}network=host{{println}}{{end}}{{range $p, $b := .HostConfig.PortBindings}}{{range $b}}{{$p}}->{{.HostIP}}:{{.HostPort}}{{println}}{{end}}{{end}}{{range $p, $b := .NetworkSettings.Ports}}{{range $b}}{{$p}}->{{.HostIP}}:{{.HostPort}}{{println}}{{end}}{{end}}'
T_MOUNTS='{{range .Mounts}}{{.Type}}|{{.Name}}|{{.Source}}|{{.Destination}}|{{.RW}}{{println}}{{end}}'
T_PROJECT='{{index .Config.Labels "com.docker.compose.project"}}'
T_MANAGED='{{index .Config.Labels "io.github-runner-autoscaler.managed"}}'
T_CMDLINE='{{.Path}}{{println}}{{range .Args}}{{println .}}{{end}}'
T_SECURITY_OPTIONS='{{range .SecurityOptions}}{{println .}}{{end}}'
T_NESTED_PS='{{.ID}}|{{.Names}}|{{.Label "io.github-runner-autoscaler.managed"}}'

# --------------------------------------------------------------------------
# Reporting
# --------------------------------------------------------------------------

# record STATUS DESCRIPTION [DETAIL]
# STATUS is PASS, FAIL or NOTRUN. DETAIL (multi-line) is indented and capped.
record() {
  local status="$1" desc="$2" detail="${3:-}" label line n=0
  case "$status" in
    PASS) PASS=$((PASS + 1)); label="PASS" ;;
    FAIL) FAIL=$((FAIL + 1)); label="FAIL" ;;
    NOTRUN) NOTRUN=$((NOTRUN + 1)); label="NOT EXECUTED" ;;
    *) echo "internal error: unknown status '$status'" >&2; return 2 ;;
  esac
  printf '%s: %s\n' "$label" "$desc"
  if [[ -n "$detail" ]]; then
    while IFS= read -r line; do
      n=$((n + 1))
      if ((n > 10)); then
        printf '      ...\n'
        break
      fi
      printf '      %s\n' "$line"
    done <<<"$detail"
  fi
}

# check DESCRIPTION COMMAND [ARGS...]
# Runs COMMAND (normally a check_* function; any pipeline lives INSIDE it)
# and records PASS on exit 0, FAIL otherwise. The command's combined output
# becomes the failure detail, so check functions must only print short,
# non-sensitive reasons.
check() {
  local desc="$1" out rc=0
  shift
  out="$("$@" 2>&1)" || rc=$?
  if ((rc == 0)); then
    record PASS "$desc"
  else
    record FAIL "$desc" "$out"
  fi
}

# --------------------------------------------------------------------------
# Docker access helpers
# --------------------------------------------------------------------------

# outer_inspect ID TEMPLATE — inspect a container on the outer daemon.
outer_inspect() {
  docker inspect --type container -f "$2" "$1"
}

# nested ARGS... — run a docker CLI command against the nested daemon.
nested() {
  if [[ -z "$DID" ]]; then
    echo "dind container not found; nested daemon unreachable"
    return 1
  fi
  docker exec "$DID" docker -H "unix://$NESTED_SOCK" "$@"
}

# nested_inspect ID TEMPLATE — inspect a container on the nested daemon.
nested_inspect() {
  nested inspect --type container -f "$2" "$1"
}

# service_container SERVICE — print the single container ID of a Compose
# service (empty when none). Fails on docker errors or ambiguous results.
service_container() {
  local out line
  local -a ids=()
  out="$(docker compose ps --all -q "$1")" || return 1
  while IFS= read -r line; do
    if [[ -n "$line" ]]; then ids+=("$line"); fi
  done <<<"$out"
  if ((${#ids[@]} > 1)); then
    echo "expected one container for service '$1', found ${#ids[@]}"
    return 1
  fi
  printf '%s' "${ids[0]:-}"
}

# --------------------------------------------------------------------------
# Pure helpers (unit-tested directly by verify_test.sh)
# --------------------------------------------------------------------------

# validate_user_spec SPEC [EXPECTED_UID]
# SPEC is a container .Config.User value: "uid", "uid:gid", or names.
# Succeeds only for a numeric, non-zero uid (and, if given, a numeric
# non-zero gid). Names cannot be resolved without executing inside the
# container, so they fail closed; an empty user means the image default,
# which is root unless proven otherwise, so it fails too.
validate_user_spec() {
  local spec="$1" expected="${2:-}" uid gid=""
  if [[ -z "$spec" ]]; then
    echo "no user configured (image default; effectively root unless proven otherwise)"
    return 1
  fi
  uid="${spec%%:*}"
  if [[ "$spec" == *:* ]]; then
    gid="${spec#*:}"
  fi
  if [[ "$uid" == "root" ]]; then
    echo "runs as root (user '$spec')"
    return 1
  fi
  if ! [[ "$uid" =~ ^[0-9]{1,10}$ ]]; then
    echo "user '$uid' is not a numeric uid; cannot verify it is non-root"
    return 1
  fi
  if ((10#$uid == 0)); then
    echo "runs as uid 0 (user '$spec')"
    return 1
  fi
  if [[ -n "$gid" ]]; then
    if [[ "$gid" == "root" ]]; then
      echo "runs with the root group (user '$spec')"
      return 1
    fi
    if ! [[ "$gid" =~ ^[0-9]{1,10}$ ]]; then
      echo "group '$gid' is not a numeric gid; cannot verify it"
      return 1
    fi
    if ((10#$gid == 0)); then
      echo "runs with gid 0 (user '$spec')"
      return 1
    fi
  fi
  if [[ -n "$expected" ]] && ((10#$uid != expected)); then
    echo "runs as uid $((10#$uid)), expected uid $expected"
    return 1
  fi
  return 0
}

# tcp_listeners — read /proc/net/tcp[6] content on stdin and print every
# LISTEN socket as ADDRESS:PORT. Docker's embedded DNS resolver
# (127.0.0.11, present on user-defined networks) is excluded.
tcp_listeners() {
  local sl local_addr st rest addr port a b c d
  # shellcheck disable=SC2034 # sl/rest are positional placeholders
  while read -r sl local_addr _ st rest; do
    [[ "$st" == "0A" ]] || continue
    addr="${local_addr%%:*}"
    port="${local_addr##*:}"
    [[ "$port" =~ ^[0-9A-Fa-f]{4}$ ]] || continue
    if [[ "$addr" =~ ^([0-9A-Fa-f]{2})([0-9A-Fa-f]{2})([0-9A-Fa-f]{2})([0-9A-Fa-f]{2})$ ]]; then
      # IPv4, little-endian hex.
      a=$((16#${BASH_REMATCH[4]})); b=$((16#${BASH_REMATCH[3]}))
      c=$((16#${BASH_REMATCH[2]})); d=$((16#${BASH_REMATCH[1]}))
      addr="$a.$b.$c.$d"
      [[ "$addr" == "127.0.0.11" ]] && continue
    fi
    printf '%s:%d\n' "$addr" "$((16#$port))"
  done
}

# validate_controller_mounts PROJECT — read T_MOUNTS lines on stdin and fail
# on any mount outside the allowlist:
#   /run/ci-docker                     volume <project>_docker-socket, read-only
#   /var/lib/github-runner-autoscaler  volume <project>_controller-state
#   /run/secrets/github-app.pem        bind, read-only
validate_controller_mounts() {
  local project="$1" type name source dest rw bad=0
  if [[ -z "$project" ]]; then
    echo "compose project name unknown; cannot verify volume names"
    return 1
  fi
  while IFS='|' read -r type name source dest rw; do
    [[ -z "$type$dest" ]] && continue
    case "$dest" in
      "$CONTROLLER_SOCKET_DEST")
        if [[ "$type" != "volume" || "$name" != "${project}_docker-socket" ]]; then
          echo "unexpected mount at $dest (type=$type name=$name)"; bad=1
        elif [[ "$rw" != "false" ]]; then
          echo "socket volume at $dest is writable (expected read-only)"; bad=1
        fi
        ;;
      "$CONTROLLER_STATE_DEST")
        if [[ "$type" != "volume" || "$name" != "${project}_controller-state" ]]; then
          echo "unexpected mount at $dest (type=$type name=$name)"; bad=1
        fi
        ;;
      "$CONTROLLER_KEY_DEST")
        if [[ "$type" != "bind" ]]; then
          echo "unexpected mount at $dest (type=$type)"; bad=1
        elif [[ "$rw" != "false" ]]; then
          echo "private key mount at $dest is writable (expected read-only)"; bad=1
        fi
        ;;
      *)
        echo "unexpected mount: $dest (type=$type source=$source)"; bad=1
        ;;
    esac
  done
  return "$bad"
}

# host_socket_mounts — read T_MOUNTS lines on stdin and print any bind mount
# that exposes a Docker daemon socket (or its parent run directory).
host_socket_mounts() {
  local type name source dest rw
  # shellcheck disable=SC2034 # name/rw are positional placeholders
  while IFS='|' read -r type name source dest rw; do
    [[ "$type" == "bind" ]] || continue
    case "$source" in
      */docker.sock | /var/run | /run | /var/run/ | /run/ | /run/user/*)
        printf '%s -> %s\n' "$source" "$dest" ;;
      *)
        case "$dest" in
          */docker.sock) printf '%s -> %s\n' "$source" "$dest" ;;
        esac
        ;;
    esac
  done
}

# --------------------------------------------------------------------------
# Check functions (exit 0 = invariant holds). Each runs its own pipeline and
# treats any docker failure as a failed check.
# --------------------------------------------------------------------------

check_compose_config() {
  docker compose config --quiet
}

check_no_build_directives() {
  local cfg f hits=""
  local -a files=()
  cfg="$(docker compose config)" || { echo "docker compose config failed"; return 1; }
  if grep -qE '^[[:space:]]*build:' <<<"$cfg"; then
    hits="effective compose config contains a build: directive"
  fi
  for f in compose*.yaml compose*.yml; do
    if [[ -e "$f" ]]; then files+=("$f"); fi
  done
  if ((${#files[@]} > 0)) && grep -nE '^[[:space:]]*build:' "${files[@]}" >/dev/null; then
    hits="${hits:+$hits; }compose file(s) contain a build: directive"
  fi
  if [[ -n "$hits" ]]; then
    echo "$hits"
    return 1
  fi
}

# expect_value INSPECTOR ID TEMPLATE EXPECTED
expect_value() {
  local got
  got="$("$1" "$2" "$3")" || { echo "docker inspect failed"; return 1; }
  if [[ "$got" != "$4" ]]; then
    echo "expected '$4', got '$got'"
    return 1
  fi
}

check_running() { expect_value "$1" "$2" "$T_RUNNING" true; }
check_not_privileged() { expect_value "$1" "$2" "$T_PRIVILEGED" false; }
check_readonly_rootfs() { expect_value "$1" "$2" "$T_READONLY" true; }
check_managed_label() { expect_value "$1" "$2" "$T_MANAGED" true; }

# check_user INSPECTOR ID [EXPECTED_UID]
check_user() {
  local user
  user="$("$1" "$2" "$T_USER")" || { echo "docker inspect failed"; return 1; }
  validate_user_spec "$user" "${3:-}"
}

check_capdrop_all() {
  local out line
  out="$("$1" "$2" "$T_CAPDROP")" || { echo "docker inspect failed"; return 1; }
  while IFS= read -r line; do
    [[ "${line^^}" == "ALL" ]] && return 0
  done <<<"$out"
  echo "CapDrop does not contain ALL (got: ${out//$'\n'/ })"
  return 1
}

check_capadd_empty() {
  local out
  out="$("$1" "$2" "$T_CAPADD")" || { echo "docker inspect failed"; return 1; }
  if [[ -n "${out//[[:space:]]/}" ]]; then
    echo "added capabilities: ${out//$'\n'/ }"
    return 1
  fi
}

check_no_new_privileges() {
  local out line
  out="$("$1" "$2" "$T_SECOPT")" || { echo "docker inspect failed"; return 1; }
  while IFS= read -r line; do
    case "$line" in
      no-new-privileges | no-new-privileges:true | no-new-privileges=true) return 0 ;;
    esac
  done <<<"$out"
  echo "SecurityOpt lacks no-new-privileges (got: ${out//$'\n'/ })"
  return 1
}

check_no_published_ports() {
  local out
  out="$("$1" "$2" "$T_PORTS")" || { echo "docker inspect failed"; return 1; }
  if [[ -n "${out//[[:space:]]/}" ]]; then
    echo "published ports / host network:"
    sort -u <<<"$out" | sed '/^$/d'
    return 1
  fi
}

check_controller_mounts() {
  local out
  out="$(outer_inspect "$CID" "$T_MOUNTS")" || { echo "docker inspect failed"; return 1; }
  validate_controller_mounts "$PROJECT" <<<"$out"
}

check_controller_no_host_socket() {
  local out hits
  out="$(outer_inspect "$CID" "$T_MOUNTS")" || { echo "docker inspect failed"; return 1; }
  hits="$(host_socket_mounts <<<"$out")"
  if [[ -n "$hits" ]]; then
    echo "host docker socket mounted: $hits"
    return 1
  fi
}

check_socket_volume() {
  local vol="${PROJECT}_docker-socket" mounts line found=0
  if [[ -z "$PROJECT" ]]; then
    echo "compose project name unknown"
    return 1
  fi
  docker volume inspect -f '{{.Name}}' "$vol" >/dev/null || { echo "volume $vol not found"; return 1; }
  if [[ -z "$DID" ]]; then
    echo "dind container not found"
    return 1
  fi
  mounts="$(outer_inspect "$DID" "$T_MOUNTS")" || { echo "docker inspect failed"; return 1; }
  while IFS= read -r line; do
    if [[ "$line" == "volume|$vol|"*"|/run/ci-docker|"* ]]; then found=1; fi
  done <<<"$mounts"
  if ((found == 0)); then
    echo "dind does not mount volume $vol at /run/ci-docker"
    return 1
  fi
}

check_nested_reachable() {
  nested version --format '{{.Server.Version}}' >/dev/null
}

check_nested_rootless() {
  local out line
  out="$(nested info --format "$T_SECURITY_OPTIONS")" || { echo "docker info on nested daemon failed"; return 1; }
  while IFS= read -r line; do
    [[ "$line" == "name=rootless" ]] && return 0
  done <<<"$out"
  echo "SecurityOptions lack name=rootless (got: ${out//$'\n'/ })"
  return 1
}

# check_nested_no_tcp: the dind command line configures no tcp:// host and no
# TCP socket is listening in the dind container's network namespace.
check_nested_no_tcp() {
  local cmdline tcp listeners
  if [[ -z "$DID" ]]; then
    echo "dind container not found"
    return 1
  fi
  cmdline="$(outer_inspect "$DID" "$T_CMDLINE")" || { echo "docker inspect failed"; return 1; }
  if grep -qi 'tcp://' <<<"$cmdline"; then
    echo "dind command line configures a tcp:// listener"
    return 1
  fi
  # Fixed script literal; no variables are interpolated into it.
  tcp="$(docker exec "$DID" sh -c 'cat /proc/net/tcp && if [ -r /proc/net/tcp6 ]; then cat /proc/net/tcp6; fi')" ||
    { echo "cannot read /proc/net/tcp in dind container"; return 1; }
  if ! grep -q 'local_address' <<<"$tcp"; then
    echo "unexpected /proc/net/tcp content; cannot verify listeners"
    return 1
  fi
  listeners="$(tcp_listeners <<<"$tcp")"
  if [[ -n "$listeners" ]]; then
    echo "TCP listeners in dind network namespace:"
    echo "$listeners"
    return 1
  fi
}

# check_nested_all_labelled: every container on the nested daemon (running or
# not) carries the io.github-runner-autoscaler.managed label. Nothing is
# excluded: the strict-limit probe is labelled managed=false and therefore
# passes; anything without the label was not created by the controller.
check_nested_all_labelled() {
  local out id name managed bad=""
  out="$(nested ps -a --no-trunc --format "$T_NESTED_PS")" || { echo "docker ps on nested daemon failed"; return 1; }
  while IFS='|' read -r id name managed; do
    [[ -z "$id" ]] && continue
    if [[ -z "$managed" ]]; then
      bad+="${name:-$id} (${id:0:12})"$'\n'
    fi
  done <<<"$out"
  if [[ -n "$bad" ]]; then
    echo "containers without $MANAGED_LABEL label:"
    printf '%s' "$bad"
    return 1
  fi
}

# list_runners — print IDs of managed runner containers on the nested daemon.
list_runners() {
  nested ps -a --no-trunc --filter "label=$MANAGED_LABEL=true" --format '{{.ID}}'
}

RUNNER_CHECKS=(
  "drops all capabilities|check_capdrop_all"
  "has no added capabilities|check_capadd_empty"
  "has no-new-privileges|check_no_new_privileges"
  "is not privileged|check_not_privileged"
  "runs as uid $RUNNER_UID|check_user_runner"
  "publishes no ports|check_no_published_ports"
  "carries $MANAGED_LABEL=true|check_managed_label"
)

check_user_runner() { check_user "$1" "$2" "$RUNNER_UID"; }

# --------------------------------------------------------------------------
# Main
# --------------------------------------------------------------------------

resolve_project() {
  local id p
  if [[ -n "${COMPOSE_PROJECT_NAME:-}" ]]; then
    PROJECT="$COMPOSE_PROJECT_NAME"
    return 0
  fi
  for id in "$CID" "$DID"; do
    [[ -z "$id" ]] && continue
    if p="$(outer_inspect "$id" "$T_PROJECT" 2>/dev/null)" && [[ -n "$p" ]]; then
      PROJECT="$p"
      return 0
    fi
  done
  PROJECT=""
}

# find_service VAR SERVICE — store the service's container ID in VAR and
# record whether it was found.
find_service() {
  local __var="$1" svc="$2" out
  if ! out="$(service_container "$svc" 2>&1)"; then
    record FAIL "$svc container found" "$out"
    out=""
  elif [[ -z "$out" ]]; then
    record FAIL "$svc container found" "no container for service '$svc' (is the stack running?)"
  else
    record PASS "$svc container found"
  fi
  printf -v "$__var" '%s' "$out"
}

main() {
  set -euo pipefail
  local dir="${1:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}"
  local runners rid entry desc fn reason="no managed runner container exists"
  local -a runner_ids=()
  cd "$dir"

  echo "== github-runner-autoscaler deployment verification =="
  echo

  echo "-- compose configuration"
  check "compose config validates" check_compose_config
  check "no build: directives in compose configuration" check_no_build_directives

  echo "-- controller"
  find_service CID controller
  find_service DID docker
  resolve_project
  if [[ -n "$PROJECT" ]]; then
    echo "INFO: compose project: $PROJECT"
  else
    echo "INFO: compose project name could not be determined"
  fi

  if [[ -n "$CID" ]]; then
    check "controller container is running" check_running outer_inspect "$CID"
    check "controller runs as non-root (numeric uid)" check_user outer_inspect "$CID"
    check "controller is not privileged" check_not_privileged outer_inspect "$CID"
    check "controller filesystem is read-only" check_readonly_rootfs outer_inspect "$CID"
    check "controller drops all capabilities" check_capdrop_all outer_inspect "$CID"
    check "controller has no added capabilities" check_capadd_empty outer_inspect "$CID"
    check "controller has no-new-privileges" check_no_new_privileges outer_inspect "$CID"
    check "controller publishes no ports" check_no_published_ports outer_inspect "$CID"
    check "controller does not mount the host docker socket" check_controller_no_host_socket
    check "controller mounts only expected volumes" check_controller_mounts
  else
    record NOTRUN "controller hardening checks" "controller container not found (already counted as FAIL)"
  fi

  echo "-- dind"
  if [[ -n "$DID" ]]; then
    check "dind container is running" check_running outer_inspect "$DID"
    check "dind publishes no ports" check_no_published_ports outer_inspect "$DID"
  fi
  check "dind socket volume exists and is mounted" check_socket_volume

  echo "-- nested daemon"
  check "nested daemon is reachable" check_nested_reachable
  check "nested daemon is rootless" check_nested_rootless
  check "nested daemon listens on no TCP port" check_nested_no_tcp
  check "no unlabelled containers on nested daemon" check_nested_all_labelled

  echo "-- runners (nested daemon)"
  if ! runners="$(list_runners 2>&1)"; then
    record FAIL "list managed runner containers on nested daemon" "$runners"
    runners=""
    reason="runner containers could not be listed (already counted as FAIL)"
  fi
  while IFS= read -r rid; do
    if [[ -n "$rid" ]]; then runner_ids+=("$rid"); fi
  done <<<"$runners"
  echo "INFO: managed runner containers (nested daemon): ${#runner_ids[@]}"

  if ((${#runner_ids[@]} == 0)); then
    for entry in "${RUNNER_CHECKS[@]}"; do
      record NOTRUN "runner ${entry%%|*}" "$reason"
    done
  else
    for rid in "${runner_ids[@]}"; do
      for entry in "${RUNNER_CHECKS[@]}"; do
        desc="${entry%%|*}"
        fn="${entry#*|}"
        check "runner ${rid:0:12} $desc" "$fn" nested_inspect "$rid"
      done
    done
  fi

  echo
  echo "== $PASS passed, $FAIL failed, $NOTRUN not executed =="
  ((FAIL == 0))
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  main "$@"
fi
