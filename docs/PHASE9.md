# Phase 9 — hosted execution and external beta

Phase 9 turns the proven runtime into the hosted Shadway product. The public
surface remains the OpenAPI contract and official SDKs; DBOS, provider vendors,
credential storage, retries, reconciliation, and prompt-security labels remain
backend implementation details.

## External-beta exit contract

An external application can authenticate with a Shadway key, create an agent
and mandate, use a managed capability, follow ordered events, answer an
approval, and observe completion after a process restart. It never receives a
provider credential and does not need to run a queue, worker, tunnel, or DBOS.

## Workstreams

1. **Identity bootstrap** — an operator-only command creates an organization and
   its first live and test administration keys. Authenticated key CRUD remains
   the rotation path. Secret-bearing idempotency responses are encrypted.
2. **Connections and grants** — provider credentials are encrypted per
   organization and mode. A task load resolves its authorized capabilities to
   opaque credential references; only the channel proxy opens them after an
   Allow verdict.
3. **Hosted providers** — email, phone, browser, and SMS descriptors bind at the
   `shadwayd` composition root. Provider identity stays capability-based; Retell,
   Browserbase, Twilio, and Composio never appear in mandate actions.
4. **Ingress and approvals** — authenticated vendor webhooks enter the durable
   ingress router. Approval requests are persisted before notification and the
   decision endpoint wakes the exact DBOS topic idempotently.
5. **Public completion** — lifecycle commands, commitment/evidence reads, SSE,
   the TypeScript SDK, quickstart, deployment checks, and the day-one acceptance
   test pass against hosted `shadwayd`.

## GCP beta topology

The first deployment runs one `shadwayd` replica in `both` mode and two separate
Cloud SQL databases: one for Shadway application data and one owned by DBOS. The
application container has no persistent filesystem. A stable DBOS application
version is held across workflow-compatible deploys; workflow-shape changes retain
an old worker until its version drains.

Required deployment material is supplied only through secret environment
variables: application and DBOS DSNs, the mandate signing seed and key id, the
secret-encryption master key, the model key, and whichever managed-provider
keys are enabled. Atlas migrates only the application database as a blocking
release step; DBOS owns its database schema.

## Release boundary

The first tag is `v1.0.0-beta.1`: one region, one replica, TypeScript first, and
managed capabilities. General-availability gates—three public SDKs, the full
custom-capability runtime, multi-version worker draining, billing automation,
and enterprise administration—follow without changing the mandate-centered
product model.
