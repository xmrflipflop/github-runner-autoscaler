#!/usr/bin/env bash
# verify_test.sh — dependency-free test harness for verify.sh.
#
# A stub `docker` executable is placed first on PATH. It answers the exact
# queries verify.sh makes from fixture files in $STUB_DIR, so every scenario
# models one deployed-stack state. No Docker daemon is needed.
#
# Usage: ./verify_test.sh
#   VERIFY_SCRIPT=/path/to/other/verify.sh ./verify_test.sh
#     runs the scenario tests against another script revision (used to show
#     that the previous implementation mis-passes misconfigured stacks).
#
# Exit status is non-zero when any test fails.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SCRIPT="${VERIFY_SCRIPT:-$HERE/verify.sh}"

T_OK=0
T_NOK=0
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

STUB_BIN="$TMP/bin"
mkdir -p "$STUB_BIN"

# --------------------------------------------------------------------------
# Stub docker
# --------------------------------------------------------------------------
cat >"$STUB_BIN/docker" <<'STUB'
#!/usr/bin/env bash
# Fixture-driven docker stub. See verify_test.sh.
set -uo pipefail
S="${STUB_DIR:?STUB_DIR not set}"
printf '%s\n' "$*" >>"$S/calls"

if [[ -n "${STUB_FAIL_RE:-}" && "$*" =~ $STUB_FAIL_RE ]]; then
  echo "stub: injected failure for: $1" >&2
  exit 1
fi

lines() { if [[ -f "$1" ]]; then cat "$1"; fi; }
count() { if [[ -s "$1" ]]; then grep -c . "$1"; else echo 0; fi; }
brackets() { local s=""; if [[ -s "$1" ]]; then s="$(paste -sd' ' "$1")"; fi; printf '[%s]\n' "$s"; }

# render DIR TEMPLATE — emulate the Go templates used by verify.sh (and by
# the previous script revision) from per-container fixture files.
render() {
  local d="$1" t="$2"
  case "$t" in
    *'.State.Running'*) lines "$d/running" ;;
    *'.Config.User'*) lines "$d/user" ;;
    *'.HostConfig.Privileged'*) lines "$d/privileged" ;;
    *ReadonlyRootfs*) lines "$d/readonly" ;;
    *'len .HostConfig.CapAdd'*) count "$d/capadd" ;;
    *'range .HostConfig.CapAdd'*) lines "$d/capadd" ;;
    *'range .HostConfig.CapDrop'*) lines "$d/capdrop" ;;
    *'.HostConfig.CapDrop'*) brackets "$d/capdrop" ;;
    *'range .HostConfig.SecurityOpt'*) lines "$d/secopt" ;;
    *'.HostConfig.SecurityOpt'*) brackets "$d/secopt" ;;
    *'len .HostConfig.PortBindings'*) count "$d/ports" ;;
    *PublishAllPorts*)
      [[ "$(lines "$d/publishall")" == "true" ]] && echo "publish-all"
      [[ "$(lines "$d/netmode")" == "host" ]] && echo "network=host"
      # Real docker reports bindings in HostConfig AND NetworkSettings.
      lines "$d/ports"; lines "$d/ports"
      ;;
    *'range .Mounts'*'.Type'*) lines "$d/mounts" ;;
    *'range .Mounts'*'.Source'*)
      while IFS='|' read -r _ _ src _ _; do printf '%s ' "$src"; done < <(lines "$d/mounts")
      echo
      ;;
    *com.docker.compose.project*) lines "$d/project" ;;
    *io.github-runner-autoscaler.managed*) lines "$d/managed" ;;
    *'.Path'*) lines "$d/cmdline" ;;
    *) echo "stub: unsupported template: $t" >&2; exit 64 ;;
  esac
  return 0
}

# inspect ROOT ARGS... — docker inspect [--type T] -f TEMPLATE ID
inspect() {
  local root="$1" tmpl="" id=""
  shift
  while (($#)); do
    case "$1" in
      --type) shift 2 ;;
      -f | --format) tmpl="$2"; shift 2 ;;
      *) id="$1"; shift ;;
    esac
  done
  if [[ -z "$id" || ! -d "$root/$id" ]]; then
    echo "Error: No such object: $id" >&2
    exit 1
  fi
  render "$root/$id" "$tmpl"
}

nested() {
  local sub="$1" fmt="" filter="" d id name managed
  shift
  case "$sub" in
    version) echo "28.5.2" ;;
    info)
      while (($#)); do case "$1" in --format) fmt="$2"; shift 2 ;; *) shift ;; esac; done
      case "$fmt" in
        *'range .SecurityOptions'*) lines "$S/nested_secopts" ;;
        *SecurityOptions*) brackets "$S/nested_secopts" ;;
        *) echo "stub: unsupported info format" >&2; exit 64 ;;
      esac
      ;;
    ps)
      while (($#)); do
        case "$1" in
          --filter) filter="$2"; shift 2 ;;
          --format) fmt="$2"; shift 2 ;;
          *) shift ;;
        esac
      done
      for d in "$S"/n/*/; do
        [[ -d "$d" ]] || continue
        id="$(basename "$d")"
        name="$(lines "$d/name")"
        managed="$(lines "$d/managed")"
        case "$filter" in
          "label=io.github-runner-autoscaler.managed=true") [[ "$managed" == "true" ]] || continue ;;
          "name=^runner-") [[ "$name" == runner-* ]] || continue ;;
        esac
        case "$fmt" in
          *'.Label'*) printf '%s|%s|%s\n' "$id" "$name" "$managed" ;;
          *'.Names'*) printf '%s\n' "$name" ;;
          *) printf '%s\n' "$id" ;;
        esac
      done
      ;;
    inspect) inspect "$S/n" "$@" ;;
    *) echo "stub: unsupported nested command: $sub" >&2; exit 64 ;;
  esac
}

case "$1" in
  compose)
    shift
    case "$1" in
      config)
        if [[ -f "$S/compose_config_fail" ]]; then echo "stub: invalid compose file" >&2; exit 15; fi
        [[ " $* " == *" --quiet "* ]] || lines "$S/compose_config"
        ;;
      ps) svc="${*: -1}"; lines "$S/svc/$svc" ;;
      ls) lines "$S/project" ;;
      *) echo "stub: unsupported compose command" >&2; exit 64 ;;
    esac
    ;;
  inspect) shift; inspect "$S/c" "$@" ;;
  volume)
    name="${*: -1}"
    if [[ -f "$S/volumes/$name" ]]; then echo "$name"; else echo "Error: no such volume: $name" >&2; exit 1; fi
    ;;
  exec)
    cid="${2:-}"
    shift 2
    if [[ -z "$cid" || ! -d "$S/c/$cid" || "$(lines "$S/svc/docker")" != "$cid" ]]; then
      echo "Error: No such container: $cid" >&2
      exit 1
    fi
    if [[ "$1" == "docker" ]]; then
      shift
      if [[ "$1" == "-H" ]]; then shift 2; fi
      if [[ ! -f "$S/nested_up" ]]; then
        echo "Cannot connect to the Docker daemon" >&2
        exit 1
      fi
      nested "$@"
    elif [[ "$1" == "sh" ]]; then
      case "$3" in
        *'/proc/net/tcp'*) lines "$S/proc_net_tcp" ;;
        *ss*) lines "$S/ss_out" ;;
        *) echo "stub: unsupported exec script" >&2; exit 64 ;;
      esac
    else
      echo "stub: unsupported exec command" >&2
      exit 64
    fi
    ;;
  *) echo "stub: unsupported docker command: $1" >&2; exit 64 ;;
esac
STUB
chmod +x "$STUB_BIN/docker"

# --------------------------------------------------------------------------
# Fixture builders
# --------------------------------------------------------------------------
PROJ="github-runner-autoscaler"
CTRL="ctrl0000000000000001"
DIND="dind0000000000000001"
RUN1="run00000000000000001"

# put PATH-UNDER-STUB_DIR CONTENT... — write a fixture file (one line per arg).
put() {
  local f="$STUB_DIR/$1"
  shift
  mkdir -p "$(dirname "$f")"
  if (($#)); then printf '%s\n' "$@" >"$f"; else : >"$f"; fi
}

# good_stack [--no-runner] — a correctly configured, deployed stack.
good_stack() {
  STUB_DIR="$TMP/case-$((T_OK + T_NOK))"
  rm -rf "$STUB_DIR"
  mkdir -p "$STUB_DIR/work"
  export STUB_DIR
  cp "$HERE/compose.yaml" "$STUB_DIR/work/compose.yaml"
  put compose_config "name: $PROJ" "services:" "  controller:" "    image: ghcr.io/example/controller@sha256:abc"
  put project "$PROJ"
  put svc/controller "$CTRL"
  put svc/docker "$DIND"
  put "volumes/${PROJ}_docker-socket"

  # Controller (outer daemon).
  put "c/$CTRL/running" true
  put "c/$CTRL/user" "1000:1000"
  put "c/$CTRL/privileged" false
  put "c/$CTRL/readonly" true
  put "c/$CTRL/capadd"
  put "c/$CTRL/capdrop" ALL
  put "c/$CTRL/secopt" "no-new-privileges:true"
  put "c/$CTRL/ports"
  put "c/$CTRL/publishall" false
  put "c/$CTRL/netmode" "${PROJ}_default"
  put "c/$CTRL/project" "$PROJ"
  put "c/$CTRL/mounts" \
    "volume|${PROJ}_docker-socket|/var/lib/docker/volumes/${PROJ}_docker-socket/_data|/run/ci-docker|false" \
    "bind||/srv/stack/secrets/github-app.pem|/run/secrets/github-app.pem|false" \
    "volume|${PROJ}_controller-state|/var/lib/docker/volumes/${PROJ}_controller-state/_data|/var/lib/github-runner-autoscaler|true"

  # DinD (outer daemon). Privileged by design (documented exception).
  put "c/$DIND/running" true
  put "c/$DIND/user" "rootless"
  put "c/$DIND/privileged" true
  put "c/$DIND/ports"
  put "c/$DIND/publishall" false
  put "c/$DIND/netmode" "${PROJ}_default"
  put "c/$DIND/project" "$PROJ"
  put "c/$DIND/cmdline" "dockerd-entrypoint.sh" "dockerd" "--host=unix:///run/ci-docker/docker.sock"
  put "c/$DIND/mounts" \
    "volume|${PROJ}_docker-data|/var/lib/docker/volumes/${PROJ}_docker-data/_data|/home/rootless/.local/share/docker|true" \
    "volume|${PROJ}_docker-socket|/var/lib/docker/volumes/${PROJ}_docker-socket/_data|/run/ci-docker|true"

  # Nested rootless daemon.
  put nested_up
  put nested_secopts "name=seccomp,profile=builtin" "name=rootless" "name=cgroupns"
  # Only Docker's embedded DNS (127.0.0.11) listens, plus an established
  # outbound connection.
  put proc_net_tcp \
    "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode" \
    "   0: 0B00007F:A1B2 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1" \
    "   1: 0200A8C0:D431 0100A8C0:01BB 01 00000000:00000000 00:00000000 00000000  1000        0 2 1"
  put ss_out "State Recv-Q Send-Q Local Address:Port Peer Address:Port"

  if [[ "${1:-}" != "--no-runner" ]]; then
    put "n/$RUN1/name" "runner-3f1c2d4e-0000-4000-8000-000000000001"
    put "n/$RUN1/managed" true
    put "n/$RUN1/running" true
    put "n/$RUN1/user" "1001:123"
    put "n/$RUN1/privileged" false
    put "n/$RUN1/capadd"
    put "n/$RUN1/capdrop" ALL
    put "n/$RUN1/secopt" "no-new-privileges:true"
    put "n/$RUN1/ports"
    put "n/$RUN1/publishall" false
    put "n/$RUN1/netmode" bridge
  fi
  unset STUB_FAIL_RE
}

# --------------------------------------------------------------------------
# Assertions
# --------------------------------------------------------------------------
OUT=""
RC=0
CASE=""
CASE_ERRS=""

run_verify() {
  RC=0
  OUT="$(PATH="$STUB_BIN:$PATH" bash "$SCRIPT" "$STUB_DIR/work" 2>&1)" || RC=$?
}

begin() { CASE="$1"; CASE_ERRS=""; }
err() { CASE_ERRS+="    $1"$'\n'; }
has() { grep -Eq -- "$1" <<<"$OUT" || err "expected output matching /$1/"; }
hasnt() { if grep -Eq -- "$1" <<<"$OUT"; then err "unexpected output matching /$1/: $(grep -E -m1 -- "$1" <<<"$OUT")"; fi; }
rc_zero() { ((RC == 0)) || err "expected exit 0, got $RC"; }
rc_nonzero() { ((RC != 0)) || err "expected non-zero exit, got 0"; }
no_fail() { hasnt '^FAIL'; }
end() {
  if [[ -z "$CASE_ERRS" ]]; then
    T_OK=$((T_OK + 1))
    echo "ok   - $CASE"
  else
    T_NOK=$((T_NOK + 1))
    echo "FAIL - $CASE"
    printf '%s' "$CASE_ERRS"
    if [[ -n "${VERBOSE:-}" ]]; then
      while IFS= read -r l; do printf '    | %s\n' "$l"; done <<<"$OUT"
    fi
  fi
}

# --------------------------------------------------------------------------
# Scenario tests (run the script end-to-end against the stub)
# --------------------------------------------------------------------------
echo "# scenario tests against: $SCRIPT"

begin "correctly configured stack with a runner: all PASS, exit 0"
good_stack; run_verify
rc_zero; no_fail; hasnt '^NOT EXECUTED'; hasnt '^WARN'
has '^PASS: controller runs as non-root'
has '^PASS: nested daemon is rootless'
has '^PASS: runner .* drops all capabilities'
has '^PASS: runner .* runs as uid 1001'
has '^PASS: no unlabelled containers on nested daemon'
has '== [0-9]+ passed, 0 failed, 0 not executed =='
end

begin "idle stack (no runner): runner checks NOT EXECUTED, no FAIL, exit 0"
good_stack --no-runner; run_verify
rc_zero; no_fail
has '^NOT EXECUTED: runner drops all capabilities'
has '== [0-9]+ passed, 0 failed, 7 not executed =='
end

begin "strict-limit probe (managed=false) on nested daemon is not flagged"
good_stack
put "n/probe000000000001/name" "autoscaler-strict-probe"
put "n/probe000000000001/managed" false
run_verify
rc_zero; no_fail
end

begin "privileged controller: FAIL"
good_stack; put "c/$CTRL/privileged" true; run_verify
rc_nonzero; has '^FAIL: controller is not privileged'
end

for u in 0 root 0:0 00 root:root 1000:0 nobody ""; do
  begin "controller user '$u': FAIL"
  good_stack; put "c/$CTRL/user" "$u"; run_verify
  rc_nonzero; has '^FAIL: controller runs as non-root'
  end
done

begin "controller user '1000:1000': PASS"
good_stack; put "c/$CTRL/user" "1000:1000"; run_verify
rc_zero; has '^PASS: controller runs as non-root'
end

begin "controller CapAdd non-empty: FAIL"
good_stack; put "c/$CTRL/capadd" NET_ADMIN; run_verify
rc_nonzero; has '^FAIL: controller has no added capabilities'
end

begin "controller CapDrop without ALL: FAIL"
good_stack; put "c/$CTRL/capdrop" NET_RAW; run_verify
rc_nonzero; has '^FAIL: controller drops all capabilities'
end

begin "controller without no-new-privileges: FAIL"
good_stack; put "c/$CTRL/secopt" "no-new-privileges:false"; run_verify
rc_nonzero; has '^FAIL: controller has no-new-privileges'
end

begin "controller writable rootfs: FAIL"
good_stack; put "c/$CTRL/readonly" false; run_verify
rc_nonzero; has '^FAIL: controller filesystem is read-only'
end

begin "controller published port: FAIL"
good_stack; put "c/$CTRL/ports" "8080/tcp->0.0.0.0:8080"; run_verify
rc_nonzero; has '^FAIL: controller publishes no ports'
end

begin "controller host network: FAIL"
good_stack; put "c/$CTRL/netmode" host; run_verify
rc_nonzero; has '^FAIL: controller publishes no ports'
end

begin "dind published port: FAIL"
good_stack; put "c/$DIND/ports" "2375/tcp->0.0.0.0:2375"; run_verify
rc_nonzero; has '^FAIL: dind publishes no ports'
end

begin "controller mounts host docker socket: FAIL"
good_stack
printf '%s\n' "bind||/var/run/docker.sock|/var/run/docker.sock|true" >>"$STUB_DIR/c/$CTRL/mounts"
run_verify
rc_nonzero; has '^FAIL: controller does not mount the host docker socket'
end

begin "controller has an unexpected mount: FAIL"
good_stack
printf '%s\n' "bind||/srv/data|/data|true" >>"$STUB_DIR/c/$CTRL/mounts"
run_verify
rc_nonzero; has '^FAIL: controller mounts only expected volumes'
end

begin "nested daemon not rootless: FAIL"
good_stack; put nested_secopts "name=seccomp,profile=builtin"; run_verify
rc_nonzero; has '^FAIL: nested daemon is rootless'
end

begin "nested daemon unreachable: FAIL"
good_stack; rm -f "$STUB_DIR/nested_up"; run_verify
rc_nonzero; has '^FAIL: nested daemon is reachable'; has '^FAIL: nested daemon is rootless'
has '^FAIL: no unlabelled containers on nested daemon'; has '^FAIL: list managed runner containers'
hasnt '^PASS: nested daemon is (reachable|rootless)'
end

begin "TCP listener in dind (2375): FAIL"
good_stack
printf '%s\n' "   2: 00000000:0947 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 3 1" >>"$STUB_DIR/proc_net_tcp"
put ss_out "State Recv-Q Send-Q Local Address:Port Peer Address:Port" "LISTEN 0 4096 0.0.0.0:2375 0.0.0.0:*"
run_verify
rc_nonzero; has '^FAIL: nested daemon listens on no TCP port'
end

begin "dind command line with tcp:// host: FAIL"
good_stack
put "c/$DIND/cmdline" "dockerd-entrypoint.sh" "dockerd" "--host=tcp://0.0.0.0:2375"
run_verify
rc_nonzero; has '^FAIL: nested daemon listens on no TCP port'
end

begin "missing dind container: FAIL (not WARN), nested checks FAIL"
good_stack; rm -f "$STUB_DIR/svc/docker"; run_verify
rc_nonzero; hasnt '^WARN'; has '^FAIL: docker container found'
has '^FAIL: nested daemon is rootless'; hasnt '^PASS: nested'
end

begin "missing controller container: FAIL"
good_stack; rm -f "$STUB_DIR/svc/controller"; run_verify
rc_nonzero; has '^FAIL: controller container found'
end

begin "unlabelled container on nested daemon: FAIL"
good_stack
put "n/evil00000000000001/name" "runner-impostor"
put "n/evil00000000000001/managed"
run_verify
rc_nonzero; has '^FAIL: no unlabelled containers on nested daemon'; has 'runner-impostor'
end

begin "runner CapDrop empty: FAIL"
good_stack; put "n/$RUN1/capdrop"; run_verify
rc_nonzero; has '^FAIL: runner .* drops all capabilities'
end

begin "runner CapAdd non-empty: FAIL"
good_stack; put "n/$RUN1/capadd" SYS_ADMIN; run_verify
rc_nonzero; has '^FAIL: runner .* has no added capabilities'
end

begin "runner privileged: FAIL"
good_stack; put "n/$RUN1/privileged" true; run_verify
rc_nonzero; has '^FAIL: runner .* is not privileged'
end

begin "runner without no-new-privileges: FAIL"
good_stack; put "n/$RUN1/secopt"; run_verify
rc_nonzero; has '^FAIL: runner .* has no-new-privileges'
end

begin "runner as root: FAIL"
good_stack; put "n/$RUN1/user" "0:0"; run_verify
rc_nonzero; has '^FAIL: runner .* runs as uid 1001'
end

begin "runner published port: FAIL"
good_stack; put "n/$RUN1/ports" "22/tcp->0.0.0.0:2222"; run_verify
rc_nonzero; has '^FAIL: runner .* publishes no ports'
end

begin "build: directive in compose config: FAIL"
good_stack
printf '%s\n' "    build: ." >>"$STUB_DIR/compose_config"
printf '%s\n' "  extra:" "    build: ." >>"$STUB_DIR/work/compose.yaml"
run_verify
rc_nonzero; has '^FAIL: no build: directives'
end

begin "invalid compose config: FAIL"
good_stack; put compose_config_fail; run_verify
rc_nonzero; has '^FAIL: compose config validates'
end

begin "docker inspect failure inside a check: FAIL, not PASS"
good_stack; export STUB_FAIL_RE='Privileged'; run_verify
rc_nonzero; has '^FAIL: controller is not privileged'; hasnt '^PASS: controller is not privileged'
end

begin "docker exec failure (nested daemon): nested checks FAIL, not PASS"
good_stack; export STUB_FAIL_RE='^exec '; run_verify
rc_nonzero
has '^FAIL: nested daemon listens on no TCP port'
has '^FAIL: no unlabelled containers on nested daemon'
hasnt '^PASS: (nested|no unlabelled|no anonymous)'
end

begin "output never contains environment or full inspect dumps"
good_stack; run_verify
hasnt 'GITHUB_APP|PRIVATE_KEY|JITCONFIG|"Env"'
if grep -Eq -- '^(inspect|exec [^ ]+ docker -H [^ ]+ inspect)( --type container)? [^-]' "$STUB_DIR/calls"; then
  err "docker inspect called without a -f template"
fi
end
unset STUB_FAIL_RE

# --------------------------------------------------------------------------
# Unit tests of pure helpers (sourcing verify.sh must not run main)
# --------------------------------------------------------------------------
if grep -q '^validate_user_spec()' "$SCRIPT"; then
  echo "# unit tests (sourced helpers)"

  begin "sourcing verify.sh does not execute main"
  OUT="$(PATH="$STUB_BIN:$PATH" STUB_DIR="$TMP/none" bash -c 'source "$1"; echo "sourced PASS=$PASS FAIL=$FAIL"' _ "$SCRIPT" 2>&1)"
  has '^sourced PASS=0 FAIL=0$'; hasnt '=='
  end

  # shellcheck source=/dev/null # path is dynamic; verify.sh is linted on its own
  source "$SCRIPT"

  begin "validate_user_spec accepts numeric non-root users"
  for u in 1000 1000:1000 1001:123 65532:65532; do
    validate_user_spec "$u" >/dev/null || err "rejected '$u'"
  done
  validate_user_spec "1001:123" 1001 >/dev/null || err "rejected 1001:123 with expected 1001"
  end

  begin "validate_user_spec rejects root, names, empty and gid 0"
  for u in "" 0 00 0:0 root root:root 0:1000 1000:0 1000:root nobody runner 1000:docker -1 "1 000"; do
    if validate_user_spec "$u" >/dev/null; then err "accepted '$u'"; fi
  done
  if validate_user_spec "1000:1000" 1001 >/dev/null; then err "accepted uid 1000 when 1001 expected"; fi
  end

  begin "tcp_listeners ignores embedded DNS and non-LISTEN sockets"
  got="$(printf '%s\n' \
    "  sl  local_address rem_address   st" \
    "   0: 0B00007F:A1B2 00000000:0000 0A" \
    "   1: 0200A8C0:D431 0100A8C0:01BB 01" \
    "   2: 00000000:0947 00000000:0000 0A" \
    "   3: 0100007F:0948 00000000:0000 0A" \
    "   4: 00000000000000000000000000000000:0CEA 00000000000000000000000000000000:0000 0A" | tcp_listeners)"
  want=$'0.0.0.0:2375\n127.0.0.1:2376\n00000000000000000000000000000000:3306'
  [[ "$got" == "$want" ]] || err "got: ${got//$'\n'/, } want: ${want//$'\n'/, }"
  end

  begin "validate_controller_mounts enforces the allowlist"
  ok_mounts=$'volume|p_docker-socket|/x|/run/ci-docker|false\nbind||/k|/run/secrets/github-app.pem|false\nvolume|p_controller-state|/y|/var/lib/github-runner-autoscaler|true'
  validate_controller_mounts p <<<"$ok_mounts" >/dev/null || err "rejected expected mounts"
  if validate_controller_mounts p <<<$'volume|p_docker-socket|/x|/run/ci-docker|true' >/dev/null; then err "accepted writable socket volume"; fi
  if validate_controller_mounts p <<<$'bind||/k|/run/secrets/github-app.pem|true' >/dev/null; then err "accepted writable key"; fi
  if validate_controller_mounts p <<<$'volume|other_docker-socket|/x|/run/ci-docker|false' >/dev/null; then err "accepted foreign socket volume"; fi
  if validate_controller_mounts p <<<$'bind||/home/u|/home/u|true' >/dev/null; then err "accepted unexpected mount"; fi
  if validate_controller_mounts "" <<<"$ok_mounts" >/dev/null; then err "accepted unknown project"; fi
  end

  begin "host_socket_mounts detects docker socket binds only"
  got="$(printf '%s\n' "bind||/var/run/docker.sock|/var/run/docker.sock|true" "bind||/run/user/1000/docker.sock|/s|true" "volume|v|/var/lib/docker/volumes/v/_data|/run/ci-docker|false" "bind||/k|/run/secrets/github-app.pem|false" | host_socket_mounts)"
  [[ "$(grep -c . <<<"$got")" == 2 ]] || err "got: $got"
  end
else
  echo "# unit tests skipped: $SCRIPT does not define the sourceable helpers"
fi

echo
echo "# $T_OK passed, $T_NOK failed"
((T_NOK == 0))
