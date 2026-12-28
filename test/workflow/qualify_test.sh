#!/usr/bin/env bash
# Tests for .github/scripts/qualify-release.sh (stable release
# qualification: live E2E evidence for the release source tree).
#
# Run: bash test/workflow/qualify_test.sh [test-name-regex]
# Requires: bash >= 4, git, jq. No network: `gh` is a PATH-shimmed fake
# (test/workflow/fake-gh-qualify.sh) serving E2E runs and artifacts from
# fixtures; commits live in a temporary git repository.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
SCRIPT="$ROOT/.github/scripts/qualify-release.sh"
ORIG_PATH="$PATH"

PASS=0
FAIL=0
FAILED=()

# --- fixtures -------------------------------------------------------------

# commit MESSAGE PATH=CONTENT...: writes the files and commits; prints the SHA.
commit() {
	local msg="$1" kv
	shift
	for kv in "$@"; do
		mkdir -p "$(dirname "${kv%%=*}")"
		printf '%s\n' "${kv#*=}" >"${kv%%=*}"
	done
	git add -A >/dev/null
	git -c user.name=t -c user.email=t@example.invalid commit -q -m "$msg"
	git rev-parse HEAD
}

setup() {
	TMP="$(mktemp -d)"
	export FAKE_GH="$TMP/gh"
	mkdir -p "$FAKE_GH/artifacts" "$TMP/bin"
	: >"$FAKE_GH/calls.log"
	echo '{"workflow_runs":[]}' >"$FAKE_GH/runs.json"
	cp "$HERE/fake-gh-qualify.sh" "$TMP/bin/gh"
	chmod +x "$TMP/bin/gh"
	export GITHUB_REPOSITORY="example/app"
	unset GITHUB_STEP_SUMMARY
	PATH="$TMP/bin:$ORIG_PATH"
	REPO="$TMP/repo"
	mkdir -p "$REPO"
	cd "$REPO" || return 1
	git init -q -b main
	# TESTED: the commit the E2E run tested. DOCS records the results
	# (Markdown only), RELEASE is Release Please's commit (CHANGELOG.md and
	# manifest): both keep TESTED's source tree.
	TESTED=$(commit base "go.mod=module example" "internal/x.go=package x" \
		".github/workflows/e2e.yaml=on: workflow_dispatch" "test/e2e/e2e_test.go=package e2e" \
		"README.md=readme" ".release-please-manifest.json={\".\": \"1.0.0\"}")
	DOCS=$(commit docs "docs/security-validation.md=results of the E2E run")
	RELEASE=$(commit release "CHANGELOG.md=## 1.1.0" ".release-please-manifest.json={\".\": \"1.1.0\"}")
	# Commits that change what the E2E run executed.
	git checkout -q -b other "$TESTED"
	SRC=$(commit src "internal/x.go=package x // changed")
	git checkout -q "$TESTED"
	WF=$(commit wf ".github/workflows/e2e.yaml=on: [workflow_dispatch, push]")
	git checkout -q main
}

teardown() {
	cd "$ROOT" || true
	PATH="$ORIG_PATH"
	rm -rf "$TMP"
}

# add_run ID SHA [REPOSITORY] [PATH]: an E2E run fixture, appended after the
# existing ones (the API lists newest first).
add_run() {
	local repo="${3:-example/app}" path="${4:-.github/workflows/e2e.yaml}" tmp
	tmp=$(mktemp)
	jq --argjson id "$1" --arg sha "$2" --arg repo "$repo" --arg path "$path" \
		'.workflow_runs += [{id: $id, head_sha: $sha, head_branch: "feature", path: $path, head_repository: {full_name: $repo}, conclusion: "success"}]' \
		"$FAKE_GH/runs.json" >"$tmp"
	mv "$tmp" "$FAKE_GH/runs.json"
}

# add_evidence ID [VARIANT]: the run's e2e-go-test-json artifact. VARIANT:
# good (default), not-executed (development run without the second
# repository), skipped, failed, no-saturation-test.
add_evidence() {
	local dir="$FAKE_GH/artifacts/$1/e2e-go-test-json" cross="EXECUTED"
	mkdir -p "$dir"
	[[ "${2:-good}" == "not-executed" ]] && cross="NOT EXECUTED"
	{
		printf '%s\n' "{\"Action\":\"output\",\"Test\":\"TestMultiScaleSetLive\",\"Output\":\"    multi_test.go:139: CROSS-REPOSITORY VALIDATION: ${cross} test=TestMultiScaleSetLive\\n\"}"
		printf '%s\n' '{"Action":"pass","Test":"TestMultiScaleSetLive"}'
		if [[ "${2:-good}" != "no-saturation-test" ]]; then
			printf '%s\n' '{"Action":"output","Test":"TestAdmissionSaturationLive","Output":"    saturation_test.go:131: SATURATION RESULT: max containers=2\n"}'
			printf '%s\n' '{"Action":"pass","Test":"TestAdmissionSaturationLive"}'
		fi
		[[ "${2:-good}" == "skipped" ]] && printf '%s\n' '{"Action":"skip","Test":"TestRunnerSecurity"}'
		[[ "${2:-good}" == "failed" ]] && printf '%s\n' '{"Action":"fail","Test":"TestScaleToZero"}'
		printf '%s\n' '{"Action":"pass"}'
	} >"$dir/e2e.json"
}

# qualify SHA [CHANNEL] [PRERELEASE]: runs the gate in the fixture repository;
# sets OUT and RC.
qualify() {
	OUT=$("$SCRIPT" "$1" "${2:-release}" "${3:-false}" 2>&1) && RC=0 || RC=$?
}

# --- assertions -----------------------------------------------------------

fail() {
	printf '    assertion failed: %s\n' "$*" >&2
	return 1
}

assert_eq() {
	[[ "$1" == "$2" ]] || fail "expected [$2], got [$1]${3:+ ($3)}"
}

assert_contains() {
	grep -qF -- "$2" <<<"$1" || fail "expected output to contain [$2]; got: $1"
}

run_test() {
	local name="$1" rc
	setup
	(
		set -e
		"$name"
	) 2>"$TMP/stderr"
	rc=$?
	if ((rc == 0)); then
		PASS=$((PASS + 1))
		printf 'ok   %s\n' "$name"
	else
		FAIL=$((FAIL + 1))
		FAILED+=("$name")
		printf 'FAIL %s\n' "$name"
		sed 's/^/    | /' "$TMP/stderr"
	fi
	teardown
}

# --- not required ---------------------------------------------------------

test_edge_and_prereleases_need_no_evidence() {
	qualify "$RELEASE" edge false
	assert_eq "$RC" 0 "edge: $OUT"
	qualify "$RELEASE" release true
	assert_eq "$RC" 0 "prerelease: $OUT"
	assert_eq "$(grep -c '^gh ' "$FAKE_GH/calls.log" || true)" 0 "no API call when not required"
}

# --- qualifying evidence --------------------------------------------------

test_release_qualified_by_run_on_tested_tree() {
	# The run tested TESTED; the results were recorded (DOCS) and Release
	# Please wrote CHANGELOG.md and the manifest (RELEASE): same source tree.
	add_run 11 "$TESTED"
	add_evidence 11
	GITHUB_STEP_SUMMARY="$TMP/summary.md"
	export GITHUB_STEP_SUMMARY
	qualify "$RELEASE"
	assert_eq "$RC" 0 "$OUT"
	assert_contains "$OUT" "qualified: E2E run 11"
	assert_contains "$(cat "$TMP/summary.md")" "run 11"
}

test_older_qualifying_run_is_found_behind_newer_unqualified_ones() {
	add_run 30 "$SRC"
	add_evidence 30
	add_run 20 "$TESTED"
	add_evidence 20 not-executed
	add_run 10 "$DOCS"
	add_evidence 10
	qualify "$RELEASE"
	assert_eq "$RC" 0 "$OUT"
	assert_contains "$OUT" "qualified: E2E run 10"
}

# --- refused --------------------------------------------------------------

test_no_runs_fails_closed() {
	qualify "$RELEASE"
	assert_eq "$RC" 1 "$OUT"
	assert_contains "$OUT" "no qualifying live E2E evidence"
}

test_source_change_after_the_run_disqualifies() {
	add_run 11 "$SRC"
	add_evidence 11
	qualify "$RELEASE"
	assert_eq "$RC" 1 "$OUT"
	assert_contains "$OUT" "source tree differs"
}

test_changed_e2e_workflow_disqualifies() {
	# The run's workflow is part of the compared tree.
	add_run 11 "$WF"
	add_evidence 11
	qualify "$RELEASE"
	assert_eq "$RC" 1 "$OUT"
}

test_run_of_unknown_commit_is_ignored() {
	add_run 11 "0123456789abcdef0123456789abcdef01234567"
	add_evidence 11
	qualify "$RELEASE"
	assert_eq "$RC" 1 "$OUT"
}

test_foreign_repository_or_other_workflow_is_ignored() {
	add_run 11 "$TESTED" "fork/app"
	add_evidence 11
	add_run 12 "$TESTED" "example/app" ".github/workflows/ci.yaml"
	add_evidence 12
	qualify "$RELEASE"
	assert_eq "$RC" 1 "$OUT"
	assert_eq "$(grep -c 'run download' "$FAKE_GH/calls.log" || true)" 0 "artifacts of ignored runs are never read"
}

test_expired_artifact_disqualifies() {
	add_run 11 "$TESTED"
	qualify "$RELEASE"
	assert_eq "$RC" 1 "$OUT"
	assert_contains "$OUT" "artifact is unavailable"
}

test_incomplete_evidence_disqualifies() {
	local variant id=10
	for variant in not-executed skipped failed no-saturation-test; do
		id=$((id + 1))
		add_run "$id" "$TESTED"
		add_evidence "$id" "$variant"
	done
	qualify "$RELEASE"
	assert_eq "$RC" 1 "$OUT"
	assert_eq "$(grep -c 'lacks required' <<<"$OUT")" 4 "$OUT"
}

test_invalid_or_missing_release_commit_fails() {
	qualify "not-a-sha"
	assert_eq "$RC" 1 "$OUT"
	qualify "0123456789abcdef0123456789abcdef01234567"
	assert_eq "$RC" 1 "$OUT"
	assert_contains "$OUT" "not in the checkout"
}

mapfile -t TESTS < <(declare -F | awk '{print $3}' | grep '^test_' | sort)
if [[ $# -gt 0 ]]; then
	mapfile -t TESTS < <(printf '%s\n' "${TESTS[@]}" | grep -E "$1")
fi
for t in "${TESTS[@]}"; do
	run_test "$t"
done

printf '\n%d passed, %d failed\n' "$PASS" "$FAIL"
if ((FAIL > 0)); then
	printf 'failed: %s\n' "${FAILED[@]}"
	exit 1
fi
