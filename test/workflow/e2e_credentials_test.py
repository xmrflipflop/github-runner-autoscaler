#!/usr/bin/env python3
"""E2E credentials never reach untrusted workflows.

The live E2E suite uses a dedicated GitHub App installation and a token
(the `e2e` environment). This test proves, from the workflow definitions:

  * only .github/workflows/e2e.yaml references the `e2e` environment or any
    E2E_* secret;
  * e2e.yaml runs only on workflow_dispatch (optionally schedule): never on
    pull_request, pull_request_target, push, workflow_run or workflow_call,
    so neither fork code nor a caller can obtain the credentials;
  * no workflow uses pull_request_target (it would run with secrets in the
    context of untrusted pull requests).

Release qualification (publish.yaml `qualify`) consumes E2E results through
the workflow token only; publish_graph_test.py checks that it uses no secret.

Run: python3 test/workflow/e2e_credentials_test.py
Requires: python3 with PyYAML (preinstalled on GitHub-hosted Ubuntu runners).
"""

import pathlib
import re
import sys

import yaml

ROOT = pathlib.Path(__file__).resolve().parents[2]
WORKFLOWS = ROOT / ".github/workflows"
E2E = "e2e.yaml"
failures = []


def triggers(wf):
    # PyYAML (YAML 1.1) parses the key `on` as True.
    on = wf.get("on", wf.get(True))
    if isinstance(on, str):
        return {on}
    if isinstance(on, list):
        return set(on)
    return set(on or {})


def uses_e2e_environment(wf):
    for job in (wf.get("jobs") or {}).values():
        env = job.get("environment")
        name = env.get("name") if isinstance(env, dict) else env
        if name == "e2e":
            return True
    return False


def main():
    files = sorted(WORKFLOWS.glob("*.y*ml"))
    if not files:
        failures.append(f"no workflows found in {WORKFLOWS}")
    for path in files:
        text = path.read_text()
        wf = yaml.safe_load(text)
        on = triggers(wf)
        if "pull_request_target" in on:
            failures.append(f"{path.name}: pull_request_target runs with secrets on untrusted pull request code")
        refs = re.findall(r"secrets\.(E2E_\w+)", text)
        if path.name == E2E:
            if not uses_e2e_environment(wf):
                failures.append(f"{E2E}: the suite must take its credentials from the `e2e` environment")
            if not on <= {"workflow_dispatch", "schedule"} or "workflow_dispatch" not in on:
                failures.append(f"{E2E}: triggers must be workflow_dispatch (optionally schedule), got {sorted(on)}")
            continue
        if refs:
            failures.append(f"{path.name}: references E2E secrets {sorted(set(refs))}; only {E2E} may")
        if uses_e2e_environment(wf):
            failures.append(f"{path.name}: uses the `e2e` environment; only {E2E} may")

    if failures:
        print("FAIL E2E credential scope")
        for f in failures:
            print(f"  - {f}")
        sys.exit(1)
    print(f"ok   E2E credentials are confined to {E2E} (workflow_dispatch only); no pull_request_target workflow")


if __name__ == "__main__":
    main()
