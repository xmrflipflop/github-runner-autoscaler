#!/usr/bin/env bash
# Fake `gh` used by promote_test.sh. Installed on PATH as `gh`.
#
# Emulates only `gh api repos/<owner>/<repo>/compare/<base>...<head> --jq
# .status`, answered from $FAKE_REGISTRY/compare/<base>...<head> (content:
# the comparison status). A missing fixture fails like an API error, so an
# unexpected comparison can never pass silently. Every invocation is appended
# to $FAKE_DOCKER_LOG.
set -euo pipefail

: "${FAKE_REGISTRY:?}"
: "${FAKE_DOCKER_LOG:?}"
printf 'gh %s\n' "$*" >>"$FAKE_DOCKER_LOG"

if [[ "${1:-}" != "api" || "${3:-}" != "--jq" || "${4:-}" != ".status" ]]; then
	echo "fake gh: unsupported command: $*" >&2
	exit 1
fi
if [[ ! "$2" =~ ^repos/[^/]+/[^/]+/compare/([0-9a-f]{40})\.\.\.([0-9a-f]{40})$ ]]; then
	echo "fake gh: unsupported path: $2" >&2
	exit 1
fi
f="$FAKE_REGISTRY/compare/${BASH_REMATCH[1]}...${BASH_REMATCH[2]}"
if [[ ! -f "$f" ]]; then
	echo "gh: Not Found (HTTP 404)" >&2
	exit 1
fi
cat "$f"
