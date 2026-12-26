#!/usr/bin/env bash
# Image promotion helpers for .github/workflows/publish.yaml.
#
# The publish workflow pushes a multi-platform candidate ONCE, scans, signs,
# attests and verifies its immutable index digest, and only then calls this
# script to attach consumer tags to that exact digest. Nothing here builds or
# rebuilds an image: tags are created with `docker buildx imagetools create`
# from IMAGE@DIGEST.
#
# Usage (from the workflow):
#   promote.sh validate-inputs   # env: CHANNEL VERSION PRERELEASE COMMIT_SHA
#   promote.sh platforms IMAGE DIGEST
#   promote.sh verify-candidate IMAGE DIGEST VERSION COMMIT_SHA
#   promote.sh promote           # env: IMAGE DIGEST CHANNEL VERSION COMMIT_SHA PRERELEASE
#   promote.sh verify-tags IMAGE DIGEST TAG...
#
# Tests source this file (test/workflow/promote_test.sh) and call the
# functions directly with a PATH-shimmed fake `docker`; sourcing never runs
# main and never changes shell options.
#
# Guards enforced before ANY tag is written (plan first, then apply):
#   - Immutable tags (exact `<version>`, `sha-<sha>`, `sha-edge-<sha>`): an
#     existing tag with a different digest fails the promotion; the same
#     digest is a no-op. Exception, logged as a warning: an existing SHA tag
#     whose org.opencontainers.image.revision label equals <sha> is a build
#     of the same commit (a retry of the same channel); it is kept, never
#     overwritten. The edge and release channels use SEPARATE SHA tag
#     namespaces (`sha-edge-<sha>` vs `sha-<sha>`) so a concurrent edge and
#     release publish of the same commit can never race on one tag.
#   - Floating tags (`latest`, `<major>`, `<major.minor>`): monotonic. The
#     version behind the current tag (org.opencontainers.image.version label)
#     is compared with SemVer 2.0 precedence; a newer current version is never
#     replaced (the tag is skipped with a warning, e.g. for a backport
#     release); an equal version with a different digest, or an unreadable
#     version, fails closed.
#   - The `edge` tag only moves FORWARD along the repository history: the
#     commit behind the current tag (org.opencontainers.image.revision label)
#     is compared with the candidate commit through the GitHub compare API
#     (GITHUB_REPOSITORY, GH_TOKEN). A candidate built from an OLDER commit
#     (e.g. a re-run of an earlier edge publish) leaves `edge` unchanged with
#     a warning; another build of the same commit may replace it; diverged
#     history, an unreadable revision label or a failed comparison fails
#     closed.
#   - Prereleases (explicit flag or a SemVer prerelease suffix) only ever get
#     `<version>` and `sha-<sha>`; never `latest`, `<major>` or
#     `<major.minor>`.
#   - Release drills (`0.0.0-drill.<n>`, release-drill.yaml) only get
#     `<version>`: a drill never claims the `sha-<sha>` tag that a real
#     release of the same commit will use.

OCI_VERSION_LABEL="org.opencontainers.image.version"
OCI_REVISION_LABEL="org.opencontainers.image.revision"

# Exit status used by registry lookups for "tag/manifest does not exist".
NOT_FOUND=3

err() { printf '::error::%s\n' "$*" >&2; }
warn() { printf '::warning::%s\n' "$*" >&2; }
note() { printf '%s\n' "$*" >&2; }

# ---------------------------------------------------------------------------
# SemVer 2.0.0
# ---------------------------------------------------------------------------

# semver_valid VERSION -> 0 if VERSION is MAJOR.MINOR.PATCH[-PRERELEASE] (no
# leading "v", no build metadata: "+" is not a valid OCI tag character).
semver_valid() {
	local num='(0|[1-9][0-9]*)'
	local ident='(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)'
	[[ "$1" =~ ^${num}\.${num}\.${num}(-${ident}(\.${ident})*)?$ ]]
}

# semver_is_prerelease VERSION -> 0 if VERSION carries a prerelease suffix.
semver_is_prerelease() {
	local core="${1%%+*}"
	[[ "$core" == *-* ]]
}

# _cmp_numeric A B -> prints -1/0/1. Arbitrary length, no leading zeros
# (guaranteed by semver_valid), so length then lexical order is numeric order.
_cmp_numeric() {
	if ((${#1} != ${#2})); then
		((${#1} < ${#2})) && echo -1 || echo 1
	elif [[ "$1" == "$2" ]]; then
		echo 0
	elif [[ "$1" < "$2" ]]; then
		echo -1
	else
		echo 1
	fi
}

# semver_compare A B -> prints -1 if A<B, 0 if equal precedence, 1 if A>B.
# Implements SemVer 2.0.0 section 11, including prerelease precedence
# (1.0.0-alpha < 1.0.0-alpha.1 < 1.0.0-alpha.beta < 1.0.0-beta <
# 1.0.0-beta.2 < 1.0.0-beta.11 < 1.0.0-rc.1 < 1.0.0). Returns 2 for invalid
# input.
semver_compare() {
	local a="${1%%+*}" b="${2%%+*}"
	if ! semver_valid "$a" || ! semver_valid "$b"; then
		err "semver_compare: invalid version(s) '$1' '$2'"
		return 2
	fi
	local a_core="${a%%-*}" b_core="${b%%-*}"
	local a_pre="" b_pre=""
	[[ "$a" == *-* ]] && a_pre="${a#*-}"
	[[ "$b" == *-* ]] && b_pre="${b#*-}"

	local -a ac bc
	IFS=. read -r -a ac <<<"$a_core"
	IFS=. read -r -a bc <<<"$b_core"
	local i c
	for i in 0 1 2; do
		c=$(_cmp_numeric "${ac[$i]}" "${bc[$i]}")
		if [[ "$c" != 0 ]]; then
			echo "$c"
			return 0
		fi
	done

	# Equal cores: a version without prerelease has higher precedence.
	if [[ -z "$a_pre" && -z "$b_pre" ]]; then echo 0; return 0; fi
	if [[ -z "$a_pre" ]]; then echo 1; return 0; fi
	if [[ -z "$b_pre" ]]; then echo -1; return 0; fi

	local -a ap bp
	IFS=. read -r -a ap <<<"$a_pre"
	IFS=. read -r -a bp <<<"$b_pre"
	local n=${#ap[@]}
	((${#bp[@]} > n)) && n=${#bp[@]}
	local x y xn yn
	for ((i = 0; i < n; i++)); do
		# A larger set of fields has higher precedence when all preceding
		# identifiers are equal.
		if ((i >= ${#ap[@]})); then echo -1; return 0; fi
		if ((i >= ${#bp[@]})); then echo 1; return 0; fi
		x="${ap[$i]}" y="${bp[$i]}"
		xn=0 yn=0
		[[ "$x" =~ ^[0-9]+$ ]] && xn=1
		[[ "$y" =~ ^[0-9]+$ ]] && yn=1
		if ((xn && yn)); then
			c=$(_cmp_numeric "$x" "$y")
		elif ((xn)); then
			c=-1 # numeric identifiers have lower precedence
		elif ((yn)); then
			c=1
		elif [[ "$x" == "$y" ]]; then
			c=0
		elif [[ "$x" < "$y" ]]; then
			c=-1 # ASCII order
		else
			c=1
		fi
		if [[ "$c" != 0 ]]; then
			echo "$c"
			return 0
		fi
	done
	echo 0
}

# ---------------------------------------------------------------------------
# Input validation and tag computation (pure functions)
# ---------------------------------------------------------------------------

# effective_prerelease CHANNEL VERSION PRERELEASE_FLAG -> prints true/false.
# A SemVer prerelease suffix always makes the release a prerelease, even if
# the caller passed prerelease=false.
effective_prerelease() {
	local channel="$1" version="$2" flag="$3"
	if [[ "$channel" == "release" ]] && { [[ "$flag" == "true" ]] || semver_is_prerelease "$version"; }; then
		echo true
	else
		echo false
	fi
}

# validate_inputs CHANNEL VERSION PRERELEASE_FLAG COMMIT_SHA
validate_inputs() {
	local channel="$1" version="$2" flag="$3" sha="$4"
	if [[ ! "$sha" =~ ^[0-9a-f]{40}$ ]]; then
		err "commit SHA must be a full 40-character lowercase hex SHA (got '$sha')"
		return 1
	fi
	if [[ "$flag" != "true" && "$flag" != "false" ]]; then
		err "prerelease must be true or false (got '$flag')"
		return 1
	fi
	case "$channel" in
	release)
		if ! semver_valid "$version"; then
			err "release channel requires a SemVer version without 'v' prefix or build metadata (got '$version')"
			return 1
		fi
		;;
	edge)
		if [[ -n "$version" ]]; then
			err "edge channel must not set a version (got '$version')"
			return 1
		fi
		if [[ "$flag" == "true" ]]; then
			err "edge channel must not set prerelease=true"
			return 1
		fi
		;;
	*)
		err "channel must be 'release' or 'edge' (got '$channel')"
		return 1
		;;
	esac
}

# is_drill_version VERSION -> 0 for the disposable release-drill versions
# 0.0.0-drill.<n> (see .github/workflows/release-drill.yaml).
is_drill_version() {
	[[ "$1" =~ ^0\.0\.0-drill\.[0-9]+$ ]]
}

# compute_tags CHANNEL VERSION COMMIT_SHA PRERELEASE_FLAG
# Prints "<kind> <tag>" lines. Kinds: immutable, floating, ordered.
# Immutable tags are listed first so the plan checks them before anything
# else.
compute_tags() {
	local channel="$1" version="$2" sha="$3" flag="$4"
	validate_inputs "$channel" "$version" "$flag" "$sha" || return 1
	local pre
	pre=$(effective_prerelease "$channel" "$version" "$flag")
	case "$channel" in
	edge)
		# Channel-namespaced SHA tag: the edge channel never writes the
		# shared sha-<sha> tag, so a concurrent edge and release publish of
		# the same commit cannot race on it.
		echo "immutable sha-edge-${sha}"
		echo "ordered edge"
		;;
	release)
		echo "immutable ${version}"
		if is_drill_version "$version"; then
			return 0
		fi
		echo "immutable sha-${sha}"
		if [[ "$pre" == "false" ]]; then
			local major minor
			IFS=. read -r major minor _ <<<"$version"
			echo "floating ${major}.${minor}"
			echo "floating ${major}"
			echo "floating latest"
		fi
		;;
	esac
}

# ---------------------------------------------------------------------------
# Registry lookups (docker buildx imagetools; stubbed in tests)
# ---------------------------------------------------------------------------

# _inspect REF FORMAT... -> stdout of imagetools inspect; returns NOT_FOUND
# when the registry reports the reference does not exist and 1 for any other
# failure (auth, network, ...), which callers must treat as fatal: an
# unreadable registry is never interpreted as "tag absent".
_inspect() {
	local ref="$1" out errout errfile rc=0
	shift
	# stderr is kept apart so warnings can never corrupt JSON on stdout.
	errfile=$(mktemp)
	out=$(docker buildx imagetools inspect "$ref" "$@" 2>"$errfile" </dev/null) || rc=$?
	errout=$(cat "$errfile")
	rm -f "$errfile"
	if ((rc != 0)); then
		if grep -qiE '(^|[^a-z])(not found|manifest unknown|name unknown)' <<<"$errout"; then
			return "$NOT_FOUND"
		fi
		err "registry lookup failed for $ref: $errout"
		return 1
	fi
	printf '%s\n' "$out"
}

# registry_digest REF -> prints the (index) digest REF resolves to.
registry_digest() {
	local out rc=0 digest
	out=$(_inspect "$1" --format '{{json .Manifest}}') || rc=$?
	((rc == 0)) || return "$rc"
	digest=$(jq -r '.digest // empty' <<<"$out") || digest=""
	if [[ ! "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]; then
		err "could not determine digest of $1"
		return 1
	fi
	printf '%s\n' "$digest"
}

# image_label REF LABEL -> prints the label value. For a multi-platform index
# every platform must agree on the value (attestation manifests, which have
# no config, are ignored); disagreement fails closed.
image_label() {
	local out rc=0 value
	out=$(_inspect "$1" --format '{{json .Image}}') || rc=$?
	((rc == 0)) || return "$rc"
	value=$(jq -r --arg l "$2" '
		def lbl: (.config.Labels // {})[$l] // "";
		if type == "object" and has("config") then lbl
		elif type == "object" then
			[ to_entries[] | .value | select(type == "object" and has("config")) | lbl ] | unique
			| if length == 1 then .[0] else error("inconsistent label across platforms") end
		else error("unexpected image format") end
	' <<<"$out" 2>&1) || {
		err "could not read label $2 of $1: $value"
		return 1
	}
	printf '%s\n' "$value"
}

# validate_platforms IMAGE DIGEST -> asserts the index at IMAGE@DIGEST
# contains exactly one linux/amd64 and one linux/arm64 image manifest
# (attestation manifests with platform unknown/unknown are ignored) and
# prints a JSON array [{"platform":..,"arch":..,"digest":..}] for the scan
# matrix.
validate_platforms() {
	local image="$1" digest="$2" raw rc=0 result
	raw=$(_inspect "${image}@${digest}" --raw) || rc=$?
	if ((rc != 0)); then
		((rc == NOT_FOUND)) && err "candidate ${image}@${digest} not found"
		return 1
	fi
	result=$(jq -c '
		def plat: .platform | "\(.os)/\(.architecture)" +
			(if (.variant // "") != "" and (.variant != "v8" or .architecture != "arm64") then "/\(.variant)" else "" end);
		if (.mediaType // "") as $m | ($m != "application/vnd.oci.image.index.v1+json" and $m != "application/vnd.docker.distribution.manifest.list.v2+json")
		then error("candidate is not a multi-platform index (mediaType \(.mediaType // "missing"))") else . end
		| [ .manifests[]
			| select(
				((.annotations // {})["vnd.docker.reference.type"] // "") != "attestation-manifest"
				and ((.platform.os // "") != "unknown" or (.platform.architecture // "") != "unknown")
			)
			| {platform: plat, arch: .platform.architecture, digest: .digest} ]
		| if ([.[].platform] | sort) != ["linux/amd64", "linux/arm64"]
			then error("expected exactly linux/amd64 and linux/arm64, got \([.[].platform] | sort | join(",")) ")
			else sort_by(.platform) end
	' <<<"$raw" 2>&1) || {
		err "platform validation failed for ${image}@${digest}: $result"
		return 1
	}
	printf '%s\n' "$result"
}

# verify_candidate IMAGE DIGEST VERSION COMMIT_SHA -> binds a candidate index
# to a release: exactly linux/amd64 + linux/arm64, and EACH platform image's
# OCI labels must carry version == VERSION and revision == COMMIT_SHA. An
# edge candidate (version label "dev") or a build of another commit is
# rejected. Used by release recovery before any consumer tag is written.
verify_candidate() {
	local image="$1" digest="$2" version="$3" sha="$4" platforms row platform pdigest got
	platforms=$(validate_platforms "$image" "$digest") || return 1
	for row in $(jq -c '.[]' <<<"$platforms"); do
		platform=$(jq -r .platform <<<"$row")
		pdigest=$(jq -r .digest <<<"$row")
		got=$(image_label "${image}@${pdigest}" "$OCI_VERSION_LABEL") || return 1
		if [[ "$got" != "$version" ]]; then
			err "candidate ${image}@${digest} ${platform} has ${OCI_VERSION_LABEL}='${got}', expected '${version}' (edge or foreign build?)"
			return 1
		fi
		got=$(image_label "${image}@${pdigest}" "$OCI_REVISION_LABEL") || return 1
		if [[ "$got" != "$sha" ]]; then
			err "candidate ${image}@${digest} ${platform} has ${OCI_REVISION_LABEL}='${got}', expected '${sha}'"
			return 1
		fi
		note "candidate ${platform} ${pdigest}: version ${version}, revision ${sha}"
	done
}

# commit_relation BASE HEAD -> prints GitHub's comparison status of HEAD
# relative to BASE: ahead (BASE is an ancestor of HEAD), behind (HEAD is an
# ancestor of BASE), identical or diverged. Any API failure returns 1; it is
# never interpreted as an ordering.
commit_relation() {
	local base="$1" head="$2" out
	if [[ -z "${GITHUB_REPOSITORY:-}" ]]; then
		err "GITHUB_REPOSITORY is required to compare commits"
		return 1
	fi
	if ! out=$(gh api "repos/${GITHUB_REPOSITORY}/compare/${base}...${head}" --jq .status 2>&1 </dev/null); then
		err "comparing ${base}...${head} failed: $out"
		return 1
	fi
	case "$out" in
	ahead | behind | identical | diverged) printf '%s\n' "$out" ;;
	*)
		err "unexpected comparison status for ${base}...${head}: '$out'"
		return 1
		;;
	esac
}

# ---------------------------------------------------------------------------
# Promotion plan
# ---------------------------------------------------------------------------

# plan_tag KIND TAG IMAGE DIGEST VERSION COMMIT_SHA -> prints create|noop|skip
# or returns non-zero when a guard refuses the promotion.
plan_tag() {
	local kind="$1" tag="$2" image="$3" digest="$4" version="$5" sha="$6"
	local ref="${image}:${tag}" current rc=0
	current=$(registry_digest "$ref") || rc=$?
	if ((rc == NOT_FOUND)); then
		echo create
		return 0
	elif ((rc != 0)); then
		return 1
	fi
	if [[ "$current" == "$digest" ]]; then
		echo noop
		return 0
	fi

	case "$kind" in
	immutable)
		if [[ "$tag" == "sha-${sha}" || "$tag" == "sha-edge-${sha}" ]]; then
			local rev
			rev=$(image_label "$ref" "$OCI_REVISION_LABEL") || return 1
			if [[ "$rev" == "$sha" ]]; then
				warn "$ref already holds another build of commit $sha ($current); immutable tag kept, not overwritten"
				echo skip
				return 0
			fi
		fi
		err "immutable tag $ref already exists with digest $current (candidate $digest); refusing to overwrite"
		return 1
		;;
	floating)
		local cur_version cmp
		cur_version=$(image_label "$ref" "$OCI_VERSION_LABEL") || return 1
		if ! semver_valid "$cur_version"; then
			err "cannot determine the version behind $ref (label $OCI_VERSION_LABEL='$cur_version'); refusing to move it"
			return 1
		fi
		cmp=$(semver_compare "$version" "$cur_version") || return 1
		case "$cmp" in
		1)
			echo create
			;;
		0)
			err "$ref already points to version $cur_version with a different digest ($current); refusing to overwrite"
			return 1
			;;
		*)
			warn "$ref points to newer version $cur_version; not moving it to older $version"
			echo skip
			;;
		esac
		;;
	ordered)
		# Moves only forward along the history: never back to an older
		# commit (re-run of an earlier publication).
		local cur_rev rel
		cur_rev=$(image_label "$ref" "$OCI_REVISION_LABEL") || return 1
		if [[ ! "$cur_rev" =~ ^[0-9a-f]{40}$ ]]; then
			err "cannot determine the commit behind $ref (label $OCI_REVISION_LABEL='$cur_rev'); refusing to move it"
			return 1
		fi
		if [[ "$cur_rev" == "$sha" ]]; then
			echo create # another build of the same commit
			return 0
		fi
		rel=$(commit_relation "$cur_rev" "$sha") || return 1
		case "$rel" in
		ahead | identical)
			echo create
			;;
		behind)
			warn "$ref points to newer commit $cur_rev; not moving it back to older commit $sha"
			echo skip
			;;
		*)
			err "$ref points to commit $cur_rev, which is not an ancestor of $sha ($rel); refusing to move it"
			return 1
			;;
		esac
		;;
	*)
		err "unknown tag kind '$kind'"
		return 1
		;;
	esac
}

# promote IMAGE DIGEST CHANNEL VERSION COMMIT_SHA PRERELEASE_FLAG
# Plans every tag first; if any guard fails nothing is written. Then creates
# all "create" tags from IMAGE@DIGEST in one imagetools call and re-reads
# every promoted tag to confirm it resolves to DIGEST. Prints the promoted
# tags (created + already-correct), one per line.
promote() {
	local image="$1" digest="$2" channel="$3" version="$4" sha="$5" flag="$6"
	if [[ ! "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]; then
		err "invalid digest '$digest'"
		return 1
	fi
	local tags
	tags=$(compute_tags "$channel" "$version" "$sha" "$flag") || return 1

	local -a create=() promoted=()
	local kind tag action failed=0
	while read -r kind tag; do
		[[ -n "$tag" ]] || continue
		if ! action=$(plan_tag "$kind" "$tag" "$image" "$digest" "$version" "$sha"); then
			failed=1
			continue
		fi
		note "plan: ${image}:${tag} (${kind}) -> ${action}"
		case "$action" in
		create)
			create+=("$tag")
			promoted+=("$tag")
			;;
		noop) promoted+=("$tag") ;;
		skip) ;;
		esac
	done <<<"$tags"
	if ((failed)); then
		err "promotion guards failed; no tags were changed"
		return 1
	fi

	if ((${#create[@]} > 0)); then
		local -a args=()
		for tag in "${create[@]}"; do
			args+=(--tag "${image}:${tag}")
		done
		docker buildx imagetools create "${args[@]}" "${image}@${digest}" >&2 || {
			err "imagetools create failed"
			return 1
		}
	fi

	verify_tags "$image" "$digest" "${promoted[@]}" || return 1
	printf '%s\n' "${promoted[@]}"
}

# verify_tags IMAGE DIGEST TAG... -> every tag must resolve to DIGEST.
verify_tags() {
	local image="$1" digest="$2" tag current bad=0
	shift 2
	for tag in "$@"; do
		if ! current=$(registry_digest "${image}:${tag}"); then
			err "${image}:${tag} cannot be resolved"
			bad=1
		elif [[ "$current" != "$digest" ]]; then
			err "${image}:${tag} resolves to $current, expected $digest"
			bad=1
		else
			note "verified ${image}:${tag} -> $digest"
		fi
	done
	return "$bad"
}

# ---------------------------------------------------------------------------
# Entry point
# ---------------------------------------------------------------------------

_require_env() {
	local v
	for v in "$@"; do
		if [[ -z "${!v+x}" ]]; then
			err "environment variable $v is required"
			return 1
		fi
	done
}

# Inputs arrive through the environment (checked by _require_env). VERSION
# may be empty or unset (edge channel); validate_inputs decides whether that
# is acceptable for the channel.
# shellcheck disable=SC2153
main() {
	set -euo pipefail
	local cmd="${1:-}"
	shift || true
	VERSION="${VERSION:-}"
	case "$cmd" in
	validate-inputs)
		_require_env CHANNEL PRERELEASE COMMIT_SHA
		validate_inputs "$CHANNEL" "$VERSION" "$PRERELEASE" "$COMMIT_SHA"
		effective_prerelease "$CHANNEL" "$VERSION" "$PRERELEASE"
		;;
	platforms)
		[[ $# -eq 2 ]] || { err "usage: promote.sh platforms IMAGE DIGEST"; return 2; }
		validate_platforms "$1" "$2"
		;;
	verify-candidate)
		[[ $# -eq 4 ]] || { err "usage: promote.sh verify-candidate IMAGE DIGEST VERSION COMMIT_SHA"; return 2; }
		verify_candidate "$@"
		;;
	promote)
		_require_env IMAGE DIGEST CHANNEL COMMIT_SHA PRERELEASE
		promote "$IMAGE" "$DIGEST" "$CHANNEL" "$VERSION" "$COMMIT_SHA" "$PRERELEASE"
		;;
	verify-tags)
		[[ $# -ge 3 ]] || { err "usage: promote.sh verify-tags IMAGE DIGEST TAG..."; return 2; }
		verify_tags "$@"
		;;
	*)
		err "usage: promote.sh {validate-inputs|platforms|verify-candidate|promote|verify-tags} ..."
		return 2
		;;
	esac
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
	main "$@"
fi
