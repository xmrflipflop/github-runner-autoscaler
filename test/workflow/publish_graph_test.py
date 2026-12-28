#!/usr/bin/env python3
"""Job-graph tests for .github/workflows/publish.yaml.

Proves, from the workflow definition itself, that a failed native
architecture validation of the signed candidate leaves every consumer tag
(latest, <major>, <major.minor>, <version>, edge, sha-...) unchanged:

  * `promote` is the ONLY job that writes consumer tags;
  * `promote` needs the `native` matrix job and its `if:` evaluates to
    false unless `native` succeeded, on both the normal and the recovery
    path (evaluated for every combination of upstream results);
  * `native` tests the exact candidate digest on native linux/amd64 and
    linux/arm64 runners without registry credentials, and only runs after
    the candidate's signature and attestations were verified;
  * `promote` needs the `qualify` job (stable release qualification: live
    E2E evidence for the release source tree) and never runs unless it
    succeeded; `qualify` runs on both paths, with read-only permissions and
    the workflow token only (no E2E credentials).

Run: python3 test/workflow/publish_graph_test.py [path/to/publish.yaml]
Requires: python3 with PyYAML (preinstalled on GitHub-hosted Ubuntu runners).
"""

import itertools
import pathlib
import re
import sys

import yaml

ROOT = pathlib.Path(__file__).resolve().parents[2]
WORKFLOW = pathlib.Path(sys.argv[1]) if len(sys.argv) > 1 else ROOT / ".github/workflows/publish.yaml"

RESULTS = ("success", "failure", "skipped", "cancelled")
failures = []


def check(cond, msg):
    if not cond:
        failures.append(msg)
    return cond


def evaluate(expr, recovery, results, cancelled=False):
    """Evaluates a GitHub Actions `if:` expression for a scenario.

    Supports the subset used by publish.yaml: !cancelled(), needs.<job>.result,
    needs.prepare.outputs.recovery, string literals, ==, !=, &&, ||, !, ().
    """
    py = " ".join(expr.split())
    py = py.replace("${{", "").replace("}}", "")
    py = re.sub(r"\bcancelled\(\)", repr(cancelled), py)
    py = re.sub(r"\bsuccess\(\)", repr(all(r == "success" for r in results.values())), py)
    py = re.sub(r"\bneeds\.prepare\.outputs\.recovery\b", repr("true" if recovery else "false"), py)

    def result(m):
        job = m.group(1)
        if job not in results:
            raise KeyError(f"expression references unknown job result needs.{job}.result")
        return repr(results[job])

    py = re.sub(r"\bneeds\.([a-z_]+)\.result\b", result, py)
    py = py.replace("&&", " and ").replace("||", " or ")
    py = re.sub(r"!(?!=)", " not ", py)
    if re.search(r"[^\w\s'()=!<>.-]|\bneeds\b|\binputs\b|\bgithub\b", py):
        raise ValueError(f"unsupported expression after translation: {py!r}")
    return bool(eval(py, {"__builtins__": {}}, {}))  # noqa: S307 - restricted, test-only


def steps_text(job):
    parts = []
    for step in job.get("steps", []) or []:
        parts.append(str(step.get("uses", "")))
        parts.append(str(step.get("run", "")))
        parts.append(yaml.safe_dump(step.get("with", {}) or {}))
    return "\n".join(parts)


def main():
    wf = yaml.safe_load(WORKFLOW.read_text())
    jobs = wf["jobs"]

    # --- native: exact candidate, native runners, anonymous ----------------
    native = jobs.get("native")
    if not check(native is not None, "publish.yaml has no `native` job (candidate tests must run before promotion)"):
        native = {}
    include = ((native.get("strategy") or {}).get("matrix") or {}).get("include") or []
    plats = {row.get("platform"): row.get("runner") for row in include}
    check(set(plats) == {"linux/amd64", "linux/arm64"}, f"native matrix must cover exactly linux/amd64 and linux/arm64, got {sorted(plats)}")
    check(plats.get("linux/arm64", "").endswith("-arm"), f"linux/arm64 must run on a native arm runner, got {plats.get('linux/arm64')!r}")
    check("${{ matrix.runner }}" in str(native.get("runs-on", "")), "native must run on the matrix runner")
    perms = native.get("permissions") or {}
    check(perms.get("packages") in (None, "read", "none"), f"native must not have packages: write (got {perms.get('packages')!r})")
    text = steps_text(native)
    check("docker/login-action" not in text, "native must not log in to the registry (anonymous like a consumer)")
    check("candidate_digest" in str((native.get("env") or {}).get("DIGEST", "")) and "build.outputs.digest" in str((native.get("env") or {}).get("DIGEST", "")),
          "native DIGEST must be the candidate digest (recovery input or build output)")
    for needle in ("--version", "validate-config", "preflight", "cosign verify", "verify-attestation"):
        check(needle in text, f"native must run `{needle}`")
    native_needs = set(native.get("needs") or [])
    check({"verify", "verify_recovered"} <= native_needs, f"native must need verify and verify_recovered, got {sorted(native_needs)}")

    # --- qualify: stable release qualification, read-only -------------------
    qualify = jobs.get("qualify")
    if not check(qualify is not None, "publish.yaml has no `qualify` job (stable releases need live E2E evidence)"):
        qualify = {}
    qneeds = qualify.get("needs") or []
    qneeds = {qneeds} if isinstance(qneeds, str) else set(qneeds)
    check(qneeds == {"prepare"}, f"qualify must need only prepare, got {qualify.get('needs')!r}")
    check("if" not in qualify, "qualify must run on every path (the script decides when evidence is required)")
    check((qualify.get("permissions") or {}) == {"contents": "read", "actions": "read"},
          f"qualify must have exactly contents: read + actions: read, got {qualify.get('permissions')!r}")
    qtext = steps_text(qualify) + yaml.safe_dump(qualify)
    check("qualify-release.sh" in qtext, "qualify must run .github/scripts/qualify-release.sh")
    for needle in ("needs.prepare.outputs.commit_sha", "inputs.channel", "needs.prepare.outputs.prerelease"):
        check(needle in qtext, f"qualify must pass {needle}")
    check("secrets." not in qtext, "qualify must not use any secret (workflow token only, no E2E credentials)")

    # --- promote: the only consumer-tag writer, gated on native -------------
    promote = jobs["promote"]
    check("native" in set(promote.get("needs") or []), "promote must need native")
    check("qualify" in set(promote.get("needs") or []), "promote must need qualify")
    writers = []
    for name, job in jobs.items():
        t = steps_text(job)
        if "promote.sh promote" in t or "imagetools create" in t:
            writers.append(name)
        if "docker/build-push-action" in t:
            tags = [str(s.get("with", {}).get("tags", "")) for s in job.get("steps", []) if "build-push-action" in str(s.get("uses", ""))]
            check(all("CANDIDATE" in tg for tg in tags), f"{name}: build-push-action may only push the candidate tag, got {tags}")
    check(writers == ["promote"], f"only promote may write consumer tags, writers: {writers}")

    # --- semantic gating: evaluate the `if:` expressions --------------------
    upstream = ("build", "verify", "verify_recovered", "native", "qualify")
    for recovery in (False, True):
        for combo in itertools.product(RESULTS, repeat=len(upstream)):
            results = dict(zip(upstream, combo))
            results.setdefault("prepare", "success")
            try:
                runs = evaluate(str(promote.get("if", "success()")), recovery, results)
            except (KeyError, ValueError) as e:
                check(False, f"promote.if: {e}")
                return
            if results["native"] != "success":
                check(not runs, f"promote would run with native={results['native']} (recovery={recovery}, {results})")
            if results["qualify"] != "success":
                check(not runs, f"promote would run with qualify={results['qualify']} (recovery={recovery}, {results})")
            ok_normal = not recovery and results["build"] == "success" and results["verify"] == "success"
            ok_recovery = recovery and results["verify_recovered"] == "success"
            if results["native"] == "success" and results["qualify"] == "success" and (ok_normal or ok_recovery):
                check(runs, f"promote must run when native, qualify and the verification path succeeded (recovery={recovery}, {results})")
            if runs:
                check(ok_normal or ok_recovery, f"promote would run without a verified candidate (recovery={recovery}, {results})")

        if native:
            for combo in itertools.product(RESULTS, repeat=3):
                results = dict(zip(("build", "verify", "verify_recovered"), combo))
                runs = evaluate(str(native.get("if", "success()")), recovery, results)
                verified = (not recovery and results["build"] == "success" and results["verify"] == "success") or (
                    recovery and results["verify_recovered"] == "success")
                check(runs == verified, f"native.if must run exactly after a verified candidate (recovery={recovery}, {results}, runs={runs})")
        # A cancelled workflow never promotes.
        results = {"prepare": "success", "build": "success", "verify": "success", "verify_recovered": "success", "native": "success", "qualify": "success"}
        check(not evaluate(str(promote.get("if", "success()")), recovery, results, cancelled=True), "promote must not run when the workflow is cancelled")

    if failures:
        print(f"FAIL {WORKFLOW}")
        unique = list(dict.fromkeys(failures))
        for f in unique[:15]:
            print(f"  - {f}")
        if len(unique) > 15:
            print(f"  ... and {len(unique) - 15} more")
        sys.exit(1)
    print(f"ok   {WORKFLOW}: promote is the only consumer-tag writer and requires native amd64+arm64 and release qualification success on both paths")


if __name__ == "__main__":
    main()
