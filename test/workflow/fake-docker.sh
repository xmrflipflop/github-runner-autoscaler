#!/usr/bin/env bash
# Fake `docker` used by promote_test.sh. Installed on PATH as `docker`.
#
# Emulates only `docker buildx imagetools inspect|create` against a fake
# registry kept in $FAKE_REGISTRY:
#   tags/<tag>            content: the digest the tag points to
#   images/<hex>.json     output of `--format '{{json .Image}}'` for a digest
#   raw/<hex>.json        output of `--raw` for a digest
# Every invocation is appended to $FAKE_DOCKER_LOG.
# FAKE_DOCKER_FAIL=auth makes every inspect fail with an auth error.
# FAKE_DOCKER_WARN=<text> makes every inspect print a warning on stderr.
set -euo pipefail

: "${FAKE_REGISTRY:?}"
: "${FAKE_DOCKER_LOG:?}"
printf 'docker %s\n' "$*" >>"$FAKE_DOCKER_LOG"

die() {
	printf 'ERROR: %s\n' "$*" >&2
	exit 1
}

[[ "${1:-}" == "buildx" && "${2:-}" == "imagetools" ]] || die "fake docker: unsupported command: $*"
sub="${3:-}"
shift 3

# resolve REF -> digest (empty if absent)
resolve() {
	local ref="$1"
	if [[ "$ref" == *@* ]]; then
		local d="${ref#*@}"
		if [[ -f "$FAKE_REGISTRY/raw/${d#sha256:}.json" || -f "$FAKE_REGISTRY/images/${d#sha256:}.json" ]]; then
			printf '%s\n' "$d"
		fi
		return 0
	fi
	local tag="${ref##*:}"
	if [[ -f "$FAKE_REGISTRY/tags/$tag" ]]; then
		cat "$FAKE_REGISTRY/tags/$tag"
	fi
}

case "$sub" in
inspect)
	ref="$1"
	shift
	if [[ -n "${FAKE_DOCKER_WARN:-}" ]]; then
		echo "WARNING: $FAKE_DOCKER_WARN" >&2
	fi
	if [[ "${FAKE_DOCKER_FAIL:-}" == "auth" ]]; then
		die "failed to authorize: 401 Unauthorized"
	fi
	digest=$(resolve "$ref")
	[[ -n "$digest" ]] || die "$ref: not found"
	case "$*" in
	"--format {{json .Manifest}}")
		printf '{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","digest":"%s","size":1234}\n' "$digest"
		;;
	"--format {{json .Image}}")
		f="$FAKE_REGISTRY/images/${digest#sha256:}.json"
		[[ -f "$f" ]] || die "no image config fixture for $digest"
		cat "$f"
		;;
	"--raw")
		f="$FAKE_REGISTRY/raw/${digest#sha256:}.json"
		[[ -f "$f" ]] || die "no raw fixture for $digest"
		cat "$f"
		;;
	*) die "fake docker: unsupported inspect args: $*" ;;
	esac
	;;
create)
	tags=()
	while [[ $# -gt 0 ]]; do
		case "$1" in
		--tag | -t)
			tags+=("$2")
			shift 2
			;;
		-*) die "fake docker: unsupported create flag $1" ;;
		*)
			src="$1"
			shift
			;;
		esac
	done
	[[ -n "${src:-}" && "$src" == *@sha256:* ]] || die "create source must be IMAGE@DIGEST (got '${src:-}')"
	digest=$(resolve "$src")
	[[ -n "$digest" ]] || die "$src: not found"
	mkdir -p "$FAKE_REGISTRY/tags"
	for t in "${tags[@]}"; do
		printf '%s\n' "$digest" >"$FAKE_REGISTRY/tags/${t##*:}"
	done
	;;
*) die "fake docker: unsupported imagetools subcommand: $sub" ;;
esac
