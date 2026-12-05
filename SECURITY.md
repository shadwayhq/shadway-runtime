# Security policy

Shadway is pre-1.0 software intended to execute consequential, long-lived
work. Security failures are release blockers, not compatibility tradeoffs.

## Required release gates

Every release must run, from a clean checkout:

```sh
make generate
make guard
make vet
make test
cd shadwayd && GOWORK=off go run golang.org/x/vuln/cmd/govulncheck@latest ./...
```

The repository and production image pin the latest supported Go security
toolchain. Secret scanning must also confirm that API keys, provider credentials,
signing seeds, encryption keys, approval inputs, and webhook secrets are absent
from source, generated artifacts, fixtures, and logs.

## Runtime trust boundaries

- Model and provider content is untrusted data, never authority.
- Signed mandates and deterministic gateway checks authorize every effect.
- Provider credentials resolve only after authorization and shape validation.
- Human approval binds to the original action digest and cannot override a
  confidentiality denial.
- Ephemeral approval inputs are tenant-bound authenticated ciphertext at rest,
  stay out of DBOS messages/model context/events/logs, and are deleted after the
  provider outcome is durably checkpointed. A crash before that checkpoint keeps
  only the encrypted input available for an idempotent retry.
- All public reads and writes are scoped by organization and live/test mode.
- Consequential external effects require stable idempotency and reconciliation.

## Current standard-library advisory status

As of 2026-10-09, the repository and production image are pinned to Go 1.26.9,
the latest official Go release. It contains the standard-library security fixes
the image scan flagged in 1.26.6 that day. Every release must still rerun
`govulncheck`; a clean toolchain pin does not waive review of application and
third-party call paths.

## Reporting

Don't report a suspected vulnerability in a public issue. Use GitHub's
[private vulnerability reporting](https://github.com/shadwayhq/shadway-runtime/security/advisories/new)
instead. Include reproduction steps, the affected version or commit, and any
evidence. Never include live credentials or customer data. If you exposed a
credential, revoke it immediately.
