#!/usr/bin/env bash
# Fake `gh` used by qualify_test.sh. Installed on PATH as `gh`.
#
# Emulates only what .github/scripts/qualify-release.sh calls:
#   gh api repos/<o>/<r>/actions/workflows/e2e.yaml/runs?<query> --jq <expr>
#     -> <expr> evaluated over $FAKE_GH/runs.json (the query must ask for
#        successful workflow_dispatch runs);
#   gh run download <id> -R <repo> -n <name> -D <dir>
#     -> copies $FAKE_GH/artifacts/<id>/<name>/ into <dir>; a missing
#        artifact fails like an expired one.
# Every invocation is appended to $FAKE_GH/calls.log.
set -euo pipefail

: "${FAKE_GH:?}"
printf 'gh %s\n' "$*" >>"$FAKE_GH/calls.log"

case "${1:-} ${2:-}" in
"api "*)
	if [[ ! "$2" =~ ^repos/[^/]+/[^/]+/actions/workflows/e2e\.yaml/runs\? || "$2" != *status=success* || "$2" != *event=workflow_dispatch* ]]; then
		echo "fake gh: unsupported path: $2" >&2
		exit 1
	fi
	if [[ "${3:-}" != "--jq" || -z "${4:-}" ]]; then
		echo "fake gh: --jq <expr> required" >&2
		exit 1
	fi
	jq -r "$4" "$FAKE_GH/runs.json"
	;;
"run download")
	id="$3"
	shift 3
	name="" dir=""
	while [[ $# -gt 0 ]]; do
		case "$1" in
		-R) shift 2 ;;
		-n) name="$2" && shift 2 ;;
		-D) dir="$2" && shift 2 ;;
		*) echo "fake gh: unsupported flag: $1" >&2 && exit 1 ;;
		esac
	done
	src="$FAKE_GH/artifacts/$id/$name"
	if [[ -z "$name" || -z "$dir" || ! -d "$src" ]]; then
		echo "no valid artifacts found to download" >&2
		exit 1
	fi
	mkdir -p "$dir"
	cp -R "$src/." "$dir/"
	;;
*)
	echo "fake gh: unsupported command: $*" >&2
	exit 1
	;;
esac
