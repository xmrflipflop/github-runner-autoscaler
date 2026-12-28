#!/usr/bin/env bash
# Stable release qualification gate (publish.yaml `qualify` job).
#
# Usage: qualify-release.sh COMMIT_SHA CHANNEL PRERELEASE
#
# A stable release (channel "release", not a prerelease) is promoted only
# when live end-to-end evidence exists for its exact source tree: a
# successful run of .github/workflows/e2e.yaml in this repository whose
# commit has the SAME tree as COMMIT_SHA apart from Markdown documentation
# and .release-please-manifest.json, and whose go test JSON artifact proves
# required cross-repository execution:
#   - no failed and no skipped test, at least one passed;
#   - TestMultiScaleSetLive and TestAdmissionSaturationLive passed;
#   - the "CROSS-REPOSITORY VALIDATION: EXECUTED" and "SATURATION RESULT"
#     markers are present (a development run with
#     require_cross_repository=false never qualifies).
#
# Markdown cannot change the image (.dockerignore excludes *.md) or any
# test, and excluding it lets the release commit (CHANGELOG.md) and the
# commit recording the E2E results (docs/security-validation.md) keep the
# evidence. Everything else must be identical, including
# .github/workflows/e2e.yaml and test/e2e: the evidence was produced by
# exactly the reviewed workflow and tests, whichever branch the run was
# dispatched from. The comparison is a local git diff (two-dot), not the
# compare API (merge-base semantics).
#
# Needs only GH_TOKEN with actions:read (run metadata and artifacts) and a
# full-history checkout; it never uses E2E credentials. Edge builds and
# prereleases (including release drills) do not require qualification.
#
# Environment: GITHUB_REPOSITORY, GH_TOKEN; optional GITHUB_STEP_SUMMARY,
# QUALIFY_MAX_RUNS (default 100), GITHUB_SERVER_URL.
set -euo pipefail

COMMIT_SHA="${1:?usage: qualify-release.sh COMMIT_SHA CHANNEL PRERELEASE}"
CHANNEL="${2:?usage: qualify-release.sh COMMIT_SHA CHANNEL PRERELEASE}"
PRERELEASE="${3:?usage: qualify-release.sh COMMIT_SHA CHANNEL PRERELEASE}"
: "${GITHUB_REPOSITORY:?}"
MAX_RUNS="${QUALIFY_MAX_RUNS:-100}"
SERVER="${GITHUB_SERVER_URL:-https://github.com}"
WORKFLOW_PATH=".github/workflows/e2e.yaml"
ARTIFACT="e2e-go-test-json"
REQUIRED_TESTS=(TestMultiScaleSetLive TestAdmissionSaturationLive)
# Paths that cannot affect the image or the tests: Markdown documentation
# (including CHANGELOG.md) and the Release Please manifest.
EXCLUDED=(':(exclude,glob)**/*.md' ':(exclude).release-please-manifest.json')

summary() {
	if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
		printf '%s\n' "$@" >>"$GITHUB_STEP_SUMMARY"
	fi
}

if [[ "$CHANNEL" != "release" || "$PRERELEASE" == "true" ]]; then
	echo "qualification not required (channel=${CHANNEL} prerelease=${PRERELEASE})"
	summary "Release qualification: not required (channel \`${CHANNEL}\`, prerelease \`${PRERELEASE}\`)."
	exit 0
fi
if [[ ! "$COMMIT_SHA" =~ ^[0-9a-f]{40}$ ]]; then
	echo "::error::commit sha must be 40 lower-case hex characters, got '${COMMIT_SHA}'" >&2
	exit 1
fi
if ! git cat-file -e "${COMMIT_SHA}^{commit}" 2>/dev/null; then
	echo "::error::release commit ${COMMIT_SHA} is not in the checkout (full history required)" >&2
	exit 1
fi

# same_tree SHA: the commit's tree equals the release tree apart from the
# EXCLUDED paths.
same_tree() {
	local sha="$1"
	if ! git cat-file -e "${sha}^{commit}" 2>/dev/null; then
		git fetch --quiet --no-tags origin "$sha" 2>/dev/null || return 1
	fi
	git diff --quiet "$sha" "$COMMIT_SHA" -- . "${EXCLUDED[@]}"
}

# evidence FILE: the go test JSON proves required cross-repository E2E.
evidence() {
	local f="$1" t
	jq -e -s '
		([.[] | select(.Test != null and (.Action == "fail" or .Action == "skip"))] | length == 0)
		and ([.[] | select(.Test != null and .Action == "pass")] | length > 0)
		and any(.[]; .Action == "output" and (.Output | contains("CROSS-REPOSITORY VALIDATION: EXECUTED")))
		and any(.[]; .Action == "output" and (.Output | contains("SATURATION RESULT")))
	' "$f" >/dev/null || return 1
	for t in "${REQUIRED_TESTS[@]}"; do
		jq -e -s --arg t "$t" 'any(.[]; .Test == $t and .Action == "pass")' "$f" >/dev/null || return 1
	done
}

runs=$(gh api "repos/${GITHUB_REPOSITORY}/actions/workflows/e2e.yaml/runs?status=success&event=workflow_dispatch&per_page=${MAX_RUNS}" \
	--jq '.workflow_runs[] | [.id, .head_sha, .head_branch, .path, .head_repository.full_name, .conclusion] | @tsv')

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
considered=0
while IFS=$'\t' read -r id sha branch path repo conclusion; do
	[[ -n "$id" ]] || continue
	considered=$((considered + 1))
	if [[ "$repo" != "$GITHUB_REPOSITORY" || "$path" != "$WORKFLOW_PATH" || "$conclusion" != "success" ]]; then
		echo "run ${id}: not a successful ${WORKFLOW_PATH} run of ${GITHUB_REPOSITORY}; ignored"
		continue
	fi
	if ! same_tree "$sha"; then
		echo "run ${id} (${branch}@${sha:0:12}): source tree differs from the release; ignored"
		continue
	fi
	dir="${tmp}/${id}"
	if ! gh run download "$id" -R "$GITHUB_REPOSITORY" -n "$ARTIFACT" -D "$dir" >/dev/null 2>&1 || [[ ! -f "${dir}/e2e.json" ]]; then
		echo "run ${id} (${branch}@${sha:0:12}): same tree, but its ${ARTIFACT} artifact is unavailable (expired?); ignored"
		continue
	fi
	if ! evidence "${dir}/e2e.json"; then
		echo "run ${id} (${branch}@${sha:0:12}): same tree, but the evidence lacks required cross-repository/saturation results; ignored"
		continue
	fi
	url="${SERVER}/${GITHUB_REPOSITORY}/actions/runs/${id}"
	echo "qualified: E2E run ${id} (${branch}@${sha}) tested the release source tree of ${COMMIT_SHA}: ${url}"
	summary "Release qualification: live cross-repository E2E [run ${id}](${url}) (\`${branch}@${sha:0:12}\`) tested the source tree of \`${COMMIT_SHA:0:12}\`."
	exit 0
done <<<"$runs"

echo "::error::no qualifying live E2E evidence for ${COMMIT_SHA} among ${considered} successful E2E run(s): dispatch .github/workflows/e2e.yaml (require_cross_repository=true) on a commit with this source tree, then promote the signed candidate with release-recovery.yaml (docs/operations.md, 'Release qualification')" >&2
summary "Release qualification: **FAILED**, no live cross-repository E2E evidence for this source tree (see docs/operations.md, 'Release qualification')."
exit 1
