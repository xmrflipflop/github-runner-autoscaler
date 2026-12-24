# Security policy

## Reporting a vulnerability

Please **do not** open public issues for security vulnerabilities.

Report vulnerabilities privately through GitHub's private vulnerability
reporting for this repository (Security tab → "Report a vulnerability"), or
contact the maintainer through their GitHub profile.

Include:

- a description of the issue and its impact,
- steps to reproduce or a proof of concept,
- affected versions or image digests,
- any suggested mitigation.

We aim to acknowledge reports within 72 hours and will keep you informed of
remediation progress.

## Scope

In scope:

- the controller, its configuration handling, secret redaction, Docker API
  usage and runner provisioning,
- the published container image and its build process,
- the deployment examples and workflows.

Out of scope (by design, documented in docs/threat-model.md):

- compromises requiring a privileged DinD container escape,
- shared-kernel attacks,
- abuse of credentials legitimately issued to a workflow job,
- missing external network controls (operator responsibility).

## Supported versions

Only the latest released minor version receives security fixes. Always
deploy immutable image digests and verify signatures and provenance
attestations (docs/security-validation.md).

## Disclosure

We follow coordinated disclosure: please allow reasonable time for a fix
and patch release before public disclosure.