#!/usr/bin/env bash
# Tests for .github/scripts/promote.sh (publish promotion guards).
#
# Run: bash test/workflow/promote_test.sh
# Requires: bash >= 4, jq. No Docker daemon or registry: `docker` is a
# PATH-shimmed fake (test/workflow/fake-docker.sh) backed by a temporary
# directory that models registry tags, image labels and raw indexes; `gh`
# (test/workflow/fake-gh.sh) answers commit comparisons from fixtures.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../.." && pwd)"
# shellcheck source-path=SCRIPTDIR source=../../.github/scripts/promote.sh
source "$ROOT/.github/scripts/promote.sh"

IMAGE="ghcr.io/example/app"
SHA="0123456789abcdef0123456789abcdef01234567"
NEWER_SHA="fedcba9876543210fedcba9876543210fedcba98"
D_NEW="sha256:$(printf 'a%.0s' {1..64})"
D_OLD="sha256:$(printf 'b%.0s' {1..64})"
D_OTHER="sha256:$(printf 'c%.0s' {1..64})"
D_AMD="sha256:$(printf '1%.0s' {1..64})"
D_ARM="sha256:$(printf '2%.0s' {1..64})"
D_ATT="sha256:$(printf '3%.0s' {1..64})"

PASS=0
FAIL=0
FAILED=()

# --- fake registry --------------------------------------------------------

setup() {
	TMP="$(mktemp -d)"
	export FAKE_REGISTRY="$TMP/registry"
	export FAKE_DOCKER_LOG="$TMP/docker.log"
	unset FAKE_DOCKER_FAIL FAKE_DOCKER_WARN
	mkdir -p "$FAKE_REGISTRY/tags" "$FAKE_REGISTRY/images" "$FAKE_REGISTRY/raw" "$FAKE_REGISTRY/compare" "$TMP/bin"
	: >"$FAKE_DOCKER_LOG"
	cp "$HERE/fake-docker.sh" "$TMP/bin/docker"
	cp "$HERE/fake-gh.sh" "$TMP/bin/gh"
	chmod +x "$TMP/bin/docker" "$TMP/bin/gh"
	export GITHUB_REPOSITORY="example/app"
	PATH="$TMP/bin:$ORIG_PATH"
	# The candidate digest exists in the registry.
	add_image "$D_NEW" "9.9.9" "$SHA"
}

teardown() {
	PATH="$ORIG_PATH"
	rm -rf "$TMP"
}

# add_image DIGEST VERSION REVISION: multi-platform image config fixture.
add_image() {
	local cfg
	cfg=$(printf '{"config":{"Labels":{"org.opencontainers.image.version":"%s","org.opencontainers.image.revision":"%s"}}}' "$2" "$3")
	printf '{"linux/amd64":%s,"linux/arm64":%s}\n' "$cfg" "$cfg" >"$FAKE_REGISTRY/images/${1#sha256:}.json"
}

# set_tag TAG DIGEST
set_tag() { printf '%s\n' "$2" >"$FAKE_REGISTRY/tags/$1"; }

get_tag() { cat "$FAKE_REGISTRY/tags/$1" 2>/dev/null || echo absent; }

create_calls() { grep -c 'imagetools create' "$FAKE_DOCKER_LOG" || true; }

compare_calls() { grep -c '^gh api' "$FAKE_DOCKER_LOG" || true; }

# set_relation BASE HEAD STATUS: GitHub compare fixture (ahead, behind,
# identical, diverged) for BASE...HEAD.
set_relation() { printf '%s\n' "$3" >"$FAKE_REGISTRY/compare/$1...$2"; }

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

assert_not_contains() {
	! grep -qF -- "$2" <<<"$1" || fail "expected output NOT to contain [$2]; got: $1"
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

# --- semver ---------------------------------------------------------------

test_semver_compare_core_and_prerelease_precedence() {
	# SemVer 2.0.0 section 11 example chain, strictly increasing.
	local chain=(1.0.0-alpha 1.0.0-alpha.1 1.0.0-alpha.beta 1.0.0-beta 1.0.0-beta.2
		1.0.0-beta.11 1.0.0-rc.1 1.0.0 1.0.1 1.1.0 1.10.0 2.0.0 10.0.0)
	local i j
	for ((i = 0; i < ${#chain[@]}; i++)); do
		for ((j = 0; j < ${#chain[@]}; j++)); do
			local want=0
			((i < j)) && want=-1
			((i > j)) && want=1
			assert_eq "$(semver_compare "${chain[$i]}" "${chain[$j]}")" "$want" "${chain[$i]} vs ${chain[$j]}"
		done
	done
	# Numeric comparison, not lexical; arbitrary length.
	assert_eq "$(semver_compare 0.10.0 0.9.0)" 1
	assert_eq "$(semver_compare 1.0.0-rc.10 1.0.0-rc.9)" 1
	assert_eq "$(semver_compare 99999999999999999999.0.0 9.0.0)" 1
	# Numeric identifiers sort before alphanumeric ones.
	assert_eq "$(semver_compare 1.0.0-1 1.0.0-a)" -1
	# Build metadata is ignored for precedence.
	assert_eq "$(semver_compare 1.0.0+build.1 1.0.0+build.2)" 0
}

test_semver_validation() {
	local v
	for v in 0.0.0 1.2.3 1.2.3-rc.1 1.2.3-0.3.7 1.2.3-x.7.z.92 1.0.0-x-y-z.--; do
		semver_valid "$v" || fail "expected valid: $v"
	done
	for v in v1.2.3 1.2 01.2.3 1.02.3 1.2.3-01 1.2.3+meta 1.2.3- "" latest 1.2.3-rc..1; do
		! semver_valid "$v" || fail "expected invalid: $v"
	done
	! semver_compare 1.2 1.2.3 >/dev/null 2>&1 || fail "compare must reject invalid input"
}

# --- input validation and tag computation ---------------------------------

test_validate_inputs_rejects_ambiguous_config() {
	! validate_inputs release "" false "$SHA" || fail "release without version"
	! validate_inputs release v1.0.0 false "$SHA" || fail "v-prefixed version"
	! validate_inputs edge 1.0.0 false "$SHA" || fail "edge with version"
	! validate_inputs edge "" true "$SHA" || fail "edge prerelease"
	! validate_inputs nightly "" false "$SHA" || fail "unknown channel"
	! validate_inputs release 1.0.0 false "${SHA:0:12}" || fail "short sha"
	! validate_inputs release 1.0.0 yes "$SHA" || fail "non-boolean prerelease"
	validate_inputs release 1.0.0 false "$SHA"
	validate_inputs edge "" false "$SHA"
}

test_compute_tags_edge() {
	assert_eq "$(compute_tags edge "" "$SHA" false)" "immutable sha-edge-$SHA
ordered edge"
}

test_compute_tags_release_stable() {
	assert_eq "$(compute_tags release 1.4.2 "$SHA" false)" "immutable 1.4.2
immutable sha-$SHA
floating 1.4
floating 1
floating latest"
	assert_eq "$(compute_tags release 0.2.0 "$SHA" false | awk '{print $2}' | tr '\n' ' ')" "0.2.0 sha-$SHA 0.2 0 latest "
}

test_compute_tags_prerelease_never_gets_stable_tags() {
	local want="immutable 1.5.0-rc.1
immutable sha-$SHA"
	# Detected from the SemVer suffix even if the caller says prerelease=false.
	assert_eq "$(compute_tags release 1.5.0-rc.1 "$SHA" false)" "$want"
	assert_eq "$(compute_tags release 1.5.0-rc.1 "$SHA" true)" "$want"
	# Explicit flag on a plain version.
	assert_eq "$(compute_tags release 1.5.0 "$SHA" true)" "immutable 1.5.0
immutable sha-$SHA"
}

# --- immutable tag guard --------------------------------------------------

test_immutable_tag_absent_is_created() {
	assert_eq "$(plan_tag immutable 1.0.0 "$IMAGE" "$D_NEW" 1.0.0 "$SHA")" create
}

test_immutable_tag_same_digest_is_noop() {
	set_tag 1.0.0 "$D_NEW"
	assert_eq "$(plan_tag immutable 1.0.0 "$IMAGE" "$D_NEW" 1.0.0 "$SHA")" noop
}

test_immutable_tag_different_digest_fails() {
	add_image "$D_OLD" 1.0.0 "$SHA"
	set_tag 1.0.0 "$D_OLD"
	local out rc=0
	out=$(plan_tag immutable 1.0.0 "$IMAGE" "$D_NEW" 1.0.0 "$SHA" 2>&1) || rc=$?
	assert_eq "$rc" 1 "plan must fail"
	assert_contains "$out" "refusing to overwrite"
}

test_sha_tag_different_digest_other_commit_fails() {
	add_image "$D_OLD" dev "fedcba9876543210fedcba9876543210fedcba98"
	set_tag "sha-$SHA" "$D_OLD"
	! plan_tag immutable "sha-$SHA" "$IMAGE" "$D_NEW" 1.0.0 "$SHA" >/dev/null 2>&1 || fail "must refuse"
}

test_sha_tag_same_commit_other_channel_is_kept() {
	# The edge build of the release commit already owns sha-<sha>.
	add_image "$D_OLD" dev "$SHA"
	set_tag "sha-$SHA" "$D_OLD"
	assert_eq "$(plan_tag immutable "sha-$SHA" "$IMAGE" "$D_NEW" 1.0.0 "$SHA" 2>/dev/null)" skip
}

test_registry_error_is_not_treated_as_absent() {
	export FAKE_DOCKER_FAIL=auth
	local rc=0
	plan_tag immutable 1.0.0 "$IMAGE" "$D_NEW" 1.0.0 "$SHA" >/dev/null 2>&1 || rc=$?
	assert_eq "$rc" 1 "auth failure must be fatal, not 'create'"
}

test_stderr_warnings_do_not_corrupt_lookups() {
	export FAKE_DOCKER_WARN="current commit information was not captured"
	set_tag 1.0.0 "$D_NEW"
	assert_eq "$(registry_digest "$IMAGE:1.0.0" 2>/dev/null)" "$D_NEW"
	assert_eq "$(image_label "$IMAGE:1.0.0" org.opencontainers.image.version 2>/dev/null)" 9.9.9
}

# --- CLI entry point (as invoked by publish.yaml) -------------------------

test_cli_validate_inputs_edge_without_version() {
	local out
	out=$(env -u VERSION CHANNEL=edge PRERELEASE=false COMMIT_SHA="$SHA" "$ROOT/.github/scripts/promote.sh" validate-inputs)
	assert_eq "$out" false
	out=$(CHANNEL=release VERSION=2.0.0-beta.1 PRERELEASE=false COMMIT_SHA="$SHA" "$ROOT/.github/scripts/promote.sh" validate-inputs)
	assert_eq "$out" true "SemVer prerelease suffix implies prerelease"
	! CHANNEL=release VERSION="" PRERELEASE=false COMMIT_SHA="$SHA" "$ROOT/.github/scripts/promote.sh" validate-inputs >/dev/null 2>&1 ||
		fail "release without version must fail"
}

test_cli_promote() {
	local out
	out=$(IMAGE="$IMAGE" DIGEST="$D_NEW" CHANNEL=edge VERSION="" PRERELEASE=false COMMIT_SHA="$SHA" \
		"$ROOT/.github/scripts/promote.sh" promote 2>/dev/null)
	assert_eq "$(tr '\n' ' ' <<<"$out")" "sha-edge-$SHA edge "
	"$ROOT/.github/scripts/promote.sh" verify-tags "$IMAGE" "$D_NEW" "sha-edge-$SHA" edge 2>/dev/null
}

# --- latest / floating monotonicity ---------------------------------------

test_latest_newer_version_is_allowed() {
	add_image "$D_OLD" 0.1.1 "$SHA"
	set_tag latest "$D_OLD"
	assert_eq "$(plan_tag floating latest "$IMAGE" "$D_NEW" 0.2.0 "$SHA")" create
}

test_latest_final_after_its_prerelease_is_allowed() {
	add_image "$D_OLD" 1.0.0-rc.1 "$SHA"
	set_tag latest "$D_OLD"
	assert_eq "$(plan_tag floating latest "$IMAGE" "$D_NEW" 1.0.0 "$SHA")" create
}

test_latest_semver_older_is_refused() {
	add_image "$D_OLD" 0.10.0 "$SHA"
	set_tag latest "$D_OLD"
	local out
	out=$(plan_tag floating latest "$IMAGE" "$D_NEW" 0.9.5 "$SHA" 2>"$TMP/err")
	assert_eq "$out" skip
	assert_contains "$(cat "$TMP/err")" "not moving it to older 0.9.5"
}

test_latest_same_version_different_digest_fails() {
	add_image "$D_OLD" 0.2.0 "$SHA"
	set_tag latest "$D_OLD"
	! plan_tag floating latest "$IMAGE" "$D_NEW" 0.2.0 "$SHA" >/dev/null 2>&1 || fail "must refuse"
}

test_latest_unreadable_version_fails_closed() {
	add_image "$D_OLD" dev "$SHA"
	set_tag latest "$D_OLD"
	! plan_tag floating latest "$IMAGE" "$D_NEW" 0.2.0 "$SHA" >/dev/null 2>&1 || fail "must refuse"
}

test_latest_inconsistent_platform_labels_fail_closed() {
	printf '{"linux/amd64":{"config":{"Labels":{"org.opencontainers.image.version":"0.1.0"}}},"linux/arm64":{"config":{"Labels":{"org.opencontainers.image.version":"0.3.0"}}}}\n' \
		>"$FAKE_REGISTRY/images/${D_OLD#sha256:}.json"
	set_tag latest "$D_OLD"
	! plan_tag floating latest "$IMAGE" "$D_NEW" 0.2.0 "$SHA" >/dev/null 2>&1 || fail "must refuse"
}

# --- end-to-end promote ---------------------------------------------------

test_promote_release_creates_all_tags_from_digest() {
	add_image "$D_OLD" 0.1.1 "$SHA"
	set_tag latest "$D_OLD"
	set_tag 0 "$D_OLD"
	local out
	out=$(promote "$IMAGE" "$D_NEW" release 0.2.0 "$SHA" false)
	assert_eq "$(tr '\n' ' ' <<<"$out")" "0.2.0 sha-$SHA 0.2 0 latest "
	assert_eq "$(create_calls)" 1 "exactly one imagetools create"
	assert_contains "$(cat "$FAKE_DOCKER_LOG")" "imagetools create --tag $IMAGE:0.2.0 --tag $IMAGE:sha-$SHA --tag $IMAGE:0.2 --tag $IMAGE:0 --tag $IMAGE:latest $IMAGE@$D_NEW"
	local t
	for t in 0.2.0 "sha-$SHA" 0.2 0 latest; do
		assert_eq "$(get_tag "$t")" "$D_NEW" "tag $t"
	done
}

test_promote_conflict_writes_nothing() {
	add_image "$D_OTHER" 0.2.0 "$SHA"
	set_tag 0.2.0 "$D_OTHER"
	local rc=0
	promote "$IMAGE" "$D_NEW" release 0.2.0 "$SHA" false >/dev/null 2>&1 || rc=$?
	assert_eq "$rc" 1 "promotion must fail"
	assert_eq "$(create_calls)" 0 "no tag may be written when any guard fails"
	assert_eq "$(get_tag latest)" absent
	assert_eq "$(get_tag "sha-$SHA")" absent
}

test_promote_prerelease_leaves_stable_tags_untouched() {
	add_image "$D_OLD" 0.1.1 "$SHA"
	set_tag latest "$D_OLD"
	set_tag 0 "$D_OLD"
	set_tag 0.1 "$D_OLD"
	local out
	out=$(promote "$IMAGE" "$D_NEW" release 0.2.0-rc.1 "$SHA" false)
	assert_eq "$(tr '\n' ' ' <<<"$out")" "0.2.0-rc.1 sha-$SHA "
	assert_eq "$(get_tag latest)" "$D_OLD"
	assert_eq "$(get_tag 0)" "$D_OLD"
	assert_eq "$(get_tag 0.1)" "$D_OLD"
	assert_eq "$(get_tag 0.2)" absent
	assert_not_contains "$(cat "$FAKE_DOCKER_LOG")" ":latest"
}

test_promote_backport_does_not_move_newer_floating_tags() {
	add_image "$D_OLD" 0.3.0 "$SHA"
	add_image "$D_OTHER" 0.2.4 "$SHA"
	set_tag latest "$D_OLD"
	set_tag 0 "$D_OLD"
	set_tag 0.2 "$D_OTHER"
	local out
	out=$(promote "$IMAGE" "$D_NEW" release 0.2.5 "$SHA" false 2>/dev/null)
	assert_eq "$(tr '\n' ' ' <<<"$out")" "0.2.5 sha-$SHA 0.2 "
	assert_eq "$(get_tag latest)" "$D_OLD"
	assert_eq "$(get_tag 0)" "$D_OLD"
	assert_eq "$(get_tag 0.2)" "$D_NEW"
}

test_promote_edge_moves_edge_and_adds_sha() {
	local older="00000000000000000000000000000000000000aa"
	add_image "$D_OLD" dev "$older"
	set_tag edge "$D_OLD"
	set_tag latest "$D_OLD"
	set_relation "$older" "$SHA" ahead
	local out
	out=$(promote "$IMAGE" "$D_NEW" edge "" "$SHA" false)
	assert_eq "$(tr '\n' ' ' <<<"$out")" "sha-edge-$SHA edge "
	assert_eq "$(get_tag edge)" "$D_NEW"
	assert_eq "$(get_tag latest)" "$D_OLD" "edge never touches latest"
	assert_eq "$(get_tag "sha-$SHA")" absent "edge never writes the release sha namespace"
}

# test_edge_and_release_sha_tags_do_not_collide proves the channel
# namespacing: an edge publish of a commit and a release publish of the same
# commit write different SHA tags, so neither can race on or overwrite the
# other's immutable tag.
test_edge_and_release_sha_tags_do_not_collide() {
	local edge_out rel_out
	edge_out=$(promote "$IMAGE" "$D_NEW" edge "" "$SHA" false)
	assert_eq "$(tr '\n' ' ' <<<"$edge_out")" "sha-edge-$SHA edge "
	rel_out=$(promote "$IMAGE" "$D_NEW" release 1.0.0 "$SHA" false)
	assert_eq "$(tr '\n' ' ' <<<"$rel_out")" "1.0.0 sha-$SHA 1.0 1 latest "
	assert_eq "$(get_tag "sha-edge-$SHA")" "$D_NEW"
	assert_eq "$(get_tag "sha-$SHA")" "$D_NEW"
	# A second edge publish (retry) must not touch the release tags.
	promote "$IMAGE" "$D_NEW" edge "" "$SHA" false >/dev/null
	assert_eq "$(get_tag latest)" "$D_NEW"
	assert_eq "$(get_tag 1.0.0)" "$D_NEW"
}

# --- edge ordering ----------------------------------------------------------

# test_promote_edge_rerun_of_older_publication_keeps_newer_edge is the
# regression test for edge rollback: commit A is published, then the newer
# commit B; re-running A's publication afterwards must not move `edge` back
# to A. Its immutable sha-edge-<A> tag is still verified/kept.
test_promote_edge_rerun_of_older_publication_keeps_newer_edge() {
	add_image "$D_OTHER" dev "$NEWER_SHA"
	promote "$IMAGE" "$D_NEW" edge "" "$SHA" false >/dev/null
	assert_eq "$(get_tag edge)" "$D_NEW"

	set_relation "$SHA" "$NEWER_SHA" ahead
	promote "$IMAGE" "$D_OTHER" edge "" "$NEWER_SHA" false >/dev/null
	assert_eq "$(get_tag edge)" "$D_OTHER" "newer commit moves edge forward"

	# Re-run of the older publication.
	set_relation "$NEWER_SHA" "$SHA" behind
	local out
	out=$(promote "$IMAGE" "$D_NEW" edge "" "$SHA" false 2>"$TMP/err")
	assert_eq "$(get_tag edge)" "$D_OTHER" "edge must not roll back to the older commit"
	assert_eq "$(tr '\n' ' ' <<<"$out")" "sha-edge-$SHA " "edge is not reported as promoted"
	assert_eq "$(get_tag "sha-edge-$SHA")" "$D_NEW"
	assert_contains "$(cat "$TMP/err")" "not moving it back to older commit $SHA"
}

# A rebuild of an older commit (new digest) is rejected the same way.
test_promote_edge_rebuild_of_older_commit_keeps_newer_edge() {
	add_image "$D_OTHER" dev "$NEWER_SHA"
	add_image "$D_OLD" dev "$SHA"
	set_tag edge "$D_OTHER"
	set_relation "$NEWER_SHA" "$SHA" behind
	promote "$IMAGE" "$D_OLD" edge "" "$SHA" false >/dev/null 2>&1
	assert_eq "$(get_tag edge)" "$D_OTHER"
}

# Another build of the commit already behind edge may replace it (no
# comparison needed).
test_promote_edge_same_commit_rebuild_moves() {
	add_image "$D_OLD" dev "$SHA"
	set_tag edge "$D_OLD"
	promote "$IMAGE" "$D_NEW" edge "" "$SHA" false >/dev/null
	assert_eq "$(get_tag edge)" "$D_NEW"
	assert_eq "$(compare_calls)" 0
}

# Diverged history, an unreadable revision label or a failed comparison
# fails closed and writes nothing.
test_promote_edge_fails_closed_when_order_unknown() {
	add_image "$D_OTHER" dev "$NEWER_SHA"
	set_tag edge "$D_OTHER"

	set_relation "$NEWER_SHA" "$SHA" diverged
	! promote "$IMAGE" "$D_NEW" edge "" "$SHA" false >/dev/null 2>&1 || fail "diverged history accepted"
	assert_eq "$(get_tag edge)" "$D_OTHER"
	assert_eq "$(get_tag "sha-edge-$SHA")" absent "nothing written when a guard fails"

	rm -f "$FAKE_REGISTRY/compare/$NEWER_SHA...$SHA" # comparison API fails
	! promote "$IMAGE" "$D_NEW" edge "" "$SHA" false >/dev/null 2>&1 || fail "failed comparison accepted"
	assert_eq "$(get_tag edge)" "$D_OTHER"

	add_image "$D_OTHER" dev "" # revision label missing
	! promote "$IMAGE" "$D_NEW" edge "" "$SHA" false >/dev/null 2>&1 || fail "unreadable revision accepted"
	assert_eq "$(get_tag edge)" "$D_OTHER"
	assert_eq "$(create_calls)" 0

	unset GITHUB_REPOSITORY
	add_image "$D_OTHER" dev "$NEWER_SHA"
	set_relation "$NEWER_SHA" "$SHA" ahead
	! promote "$IMAGE" "$D_NEW" edge "" "$SHA" false >/dev/null 2>&1 || fail "comparison without repository accepted"
}

# The ordering guard never affects the release channel's tags.
test_release_channel_does_not_compare_commits() {
	promote "$IMAGE" "$D_NEW" release 1.0.0 "$SHA" false >/dev/null
	assert_eq "$(compare_calls)" 0
}

test_promote_rerun_is_idempotent() {
	local t
	for t in 0.2.0 "sha-$SHA" 0.2 0 latest; do set_tag "$t" "$D_NEW"; done
	promote "$IMAGE" "$D_NEW" release 0.2.0 "$SHA" false >/dev/null
	assert_eq "$(create_calls)" 0 "nothing to create"
}

test_verify_tags_detects_mismatch() {
	set_tag edge "$D_OLD"
	set_tag "sha-$SHA" "$D_NEW"
	verify_tags "$IMAGE" "$D_NEW" "sha-$SHA"
	! verify_tags "$IMAGE" "$D_NEW" "sha-$SHA" edge 2>/dev/null || fail "mismatch must fail"
	! verify_tags "$IMAGE" "$D_NEW" missing 2>/dev/null || fail "missing tag must fail"
}

# --- platform validation --------------------------------------------------

raw_index() { # raw_index ENTRY_JSON... -> writes the candidate's raw index
	local IFS=,
	printf '{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[%s]}\n' "$*" \
		>"$FAKE_REGISTRY/raw/${D_NEW#sha256:}.json"
}
m() { # m DIGEST OS ARCH [VARIANT]
	if [[ -n "${4:-}" ]]; then
		printf '{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"%s","size":1,"platform":{"os":"%s","architecture":"%s","variant":"%s"}}' "$1" "$2" "$3" "$4"
	else
		printf '{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"%s","size":1,"platform":{"os":"%s","architecture":"%s"}}' "$1" "$2" "$3"
	fi
}
att() { # att DIGEST REF_DIGEST
	printf '{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"%s","size":1,"annotations":{"vnd.docker.reference.digest":"%s","vnd.docker.reference.type":"attestation-manifest"},"platform":{"os":"unknown","architecture":"unknown"}}' "$1" "$2"
}

test_platforms_exact_amd64_arm64_with_attestations() {
	raw_index "$(m "$D_AMD" linux amd64)" "$(m "$D_ARM" linux arm64 v8)" "$(att "$D_ATT" "$D_AMD")" "$(att "$D_OTHER" "$D_ARM")"
	local out
	out=$(validate_platforms "$IMAGE" "$D_NEW")
	assert_eq "$out" "[{\"platform\":\"linux/amd64\",\"arch\":\"amd64\",\"digest\":\"$D_AMD\"},{\"platform\":\"linux/arm64\",\"arch\":\"arm64\",\"digest\":\"$D_ARM\"}]"
}

test_platforms_real_published_index() {
	# Raw index of ghcr.io/xmrflipflop/github-runner-autoscaler:0.1.0 as
	# served by GHCR (buildx output incl. attestation manifests); its sha256
	# is sha256:56166822f53797440420627e363c4f03fcda563edca57ec0a8b22a2abb6db18c.
	local real="sha256:56166822f53797440420627e363c4f03fcda563edca57ec0a8b22a2abb6db18c"
	cp "$HERE/testdata/ghcr-index-0.1.0.json" "$FAKE_REGISTRY/raw/${real#sha256:}.json"
	local out
	out=$(validate_platforms "$IMAGE" "$real")
	assert_eq "$(jq -r '[.[].platform] | join(",")' <<<"$out")" "linux/amd64,linux/arm64"
	assert_eq "$(jq -r '.[0].digest' <<<"$out")" "sha256:4945059a288dcef05e6f8cdd6df9ce0b72facd2395d05dceb69b23f26ea8bf88"
}

test_platforms_missing_arm64_fails() {
	raw_index "$(m "$D_AMD" linux amd64)" "$(att "$D_ATT" "$D_AMD")"
	! validate_platforms "$IMAGE" "$D_NEW" >/dev/null 2>&1 || fail "must fail"
}

test_platforms_extra_platform_fails() {
	raw_index "$(m "$D_AMD" linux amd64)" "$(m "$D_ARM" linux arm64)" "$(m "$D_OTHER" linux arm v7)"
	! validate_platforms "$IMAGE" "$D_NEW" >/dev/null 2>&1 || fail "must fail"
}

test_platforms_duplicate_platform_fails() {
	raw_index "$(m "$D_AMD" linux amd64)" "$(m "$D_OTHER" linux amd64)" "$(m "$D_ARM" linux arm64)"
	! validate_platforms "$IMAGE" "$D_NEW" >/dev/null 2>&1 || fail "must fail"
}

test_platforms_single_manifest_fails() {
	printf '{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{}}\n' \
		>"$FAKE_REGISTRY/raw/${D_NEW#sha256:}.json"
	! validate_platforms "$IMAGE" "$D_NEW" >/dev/null 2>&1 || fail "must fail"
}

# --- candidate binding (release recovery) ---------------------------------

# platform_image DIGEST VERSION REVISION: single-platform image config.
platform_image() {
	printf '{"config":{"Labels":{"org.opencontainers.image.version":"%s","org.opencontainers.image.revision":"%s"}}}\n' "$2" "$3" \
		>"$FAKE_REGISTRY/images/${1#sha256:}.json"
}

test_verify_candidate_accepts_matching_release_build() {
	raw_index "$(m "$D_AMD" linux amd64)" "$(m "$D_ARM" linux arm64)" "$(att "$D_ATT" "$D_AMD")"
	platform_image "$D_AMD" 1.2.3 "$SHA"
	platform_image "$D_ARM" 1.2.3 "$SHA"
	verify_candidate "$IMAGE" "$D_NEW" 1.2.3 "$SHA"
	# CLI entry point used by publish.yaml.
	(cd "$ROOT" && .github/scripts/promote.sh verify-candidate "$IMAGE" "$D_NEW" 1.2.3 "$SHA") 2>/dev/null
}

test_verify_candidate_rejects_edge_build() {
	raw_index "$(m "$D_AMD" linux amd64)" "$(m "$D_ARM" linux arm64)"
	platform_image "$D_AMD" dev "$SHA"
	platform_image "$D_ARM" dev "$SHA"
	local out
	out=$(verify_candidate "$IMAGE" "$D_NEW" 1.2.3 "$SHA" 2>&1) && fail "edge candidate accepted"
	assert_contains "$out" "org.opencontainers.image.version='dev', expected '1.2.3'"
}

test_verify_candidate_rejects_revision_mismatch_on_one_platform() {
	raw_index "$(m "$D_AMD" linux amd64)" "$(m "$D_ARM" linux arm64)"
	platform_image "$D_AMD" 1.2.3 "$SHA"
	platform_image "$D_ARM" 1.2.3 "fedcba9876543210fedcba9876543210fedcba98"
	local out
	out=$(verify_candidate "$IMAGE" "$D_NEW" 1.2.3 "$SHA" 2>&1) && fail "foreign arm64 build accepted"
	assert_contains "$out" "linux/arm64 has org.opencontainers.image.revision"
}

test_verify_candidate_rejects_version_mismatch() {
	raw_index "$(m "$D_AMD" linux amd64)" "$(m "$D_ARM" linux arm64)"
	platform_image "$D_AMD" 1.2.2 "$SHA"
	platform_image "$D_ARM" 1.2.2 "$SHA"
	! verify_candidate "$IMAGE" "$D_NEW" 1.2.3 "$SHA" >/dev/null 2>&1 || fail "older release build accepted as 1.2.3"
}

test_verify_candidate_requires_both_platforms() {
	raw_index "$(m "$D_AMD" linux amd64)"
	platform_image "$D_AMD" 1.2.3 "$SHA"
	! verify_candidate "$IMAGE" "$D_NEW" 1.2.3 "$SHA" >/dev/null 2>&1 || fail "single-platform candidate accepted"
}

test_compute_tags_drill_gets_only_its_version() {
	assert_eq "$(compute_tags release 0.0.0-drill.7 "$SHA" true)" "immutable 0.0.0-drill.7"
	assert_eq "$(compute_tags release 0.0.0-drill.7 "$SHA" false)" "immutable 0.0.0-drill.7"
	# Only the exact drill form is special.
	assert_eq "$(compute_tags release 0.0.1-drill.7 "$SHA" false)" "immutable 0.0.1-drill.7
immutable sha-$SHA"
}

test_promote_drill_rerun_writes_nothing() {
	set_tag 0.0.0-drill.7 "$D_NEW"
	local out
	out=$(promote "$IMAGE" "$D_NEW" release 0.0.0-drill.7 "$SHA" true)
	assert_eq "$(create_calls)" 0
	assert_eq "$(get_tag "sha-$SHA")" absent
	assert_eq "$(get_tag latest)" absent
	assert_contains "$out" "0.0.0-drill.7"
}

# --- runner ---------------------------------------------------------------

ORIG_PATH="$PATH"
command -v jq >/dev/null || {
	echo "jq is required" >&2
	exit 1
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
