# Shadway Managed V1 implementation plan

This is the execution checklist for taking the current hosted runtime and official
SDK foundations to a managed external release. It is intentionally ordered: later
sections depend on the invariants established by earlier sections.

## Product boundary

Customers authenticate with a Shadway API key and select Shadway capabilities. They do
not create or manage Browserbase, Retell, Twilio, email, queue, worker, tunnel, or DBOS
accounts. Shadway provisions and operates those resources as paid add-ons.

Provider identities, credentials, resource assignments, retries, reconciliation, and
cost records are private backend implementation details. Public SDKs continue to use
vendor-neutral names such as `browser.run`, `phone.call`, `sms.send`, and `email.send`.

The managed beta does not require BYOK, custom customer-hosted capabilities, Python,
or separately scaled API and worker services. Those remain post-beta work.

## Release target

An external application can use only an official SDK and a Shadway API key to create
an agent and mandate, execute managed capabilities, follow ordered events, resolve an
approval, and observe completion after a process restart.

The next release is `v1.0.0-beta.2`: managed capabilities, one region, one worker/API
replica, TypeScript first, then Go.

## Approval implementation milestone — 2026-08-18

The secure approval implementation described in section 1.3 is complete. It includes:

- durable, tenant- and mode-scoped approval creation, reads, decisions, expiration,
  cancellation, events, mandate expansion, and exact DBOS wake delivery;
- SHA-256 binding between the human decision and the full original action, with
  non-public arguments redacted from the public approval;
- tenant- and record-bound AES-256-GCM storage for one-shot approval input, with only
  an opaque reference entering DBOS and plaintext reaching only the provider call;
- crash-consistent input cleanup in a separate durable step after the provider outcome
  is checkpointed, so an interrupted effect can retry without losing its OTP/input;
- additive Go SDK seams for action digests, opaque input references, execution-time
  input resolution, and post-checkpoint cleanup;
- approval storage, service, runtime, API conformance, race, replay, expiry,
  confidentiality, cancellation, and tenant-isolation tests;
- Go toolchain and production image pinned to the latest official `go1.26.9`, plus
  the release/security policy in `SECURITY.md`.

Release verification completed under Go 1.26.9:

- `make generate`, `make guard`, `make vet`, and `make build` passed.
- The complete race-enabled multi-module suite passed, including email, Vapi,
  Browserbase, Twilio, daemon conformance, service, storage, and Anthropic modules.
- `govulncheck` reported no reachable vulnerabilities.
- The repository credential-pattern scan found no embedded credentials. `gitleaks`
  was not installed on the release workstation and remains required in CI.
- `git diff --check` is clean.

Deployment requirements:

- GCP staging and production provide separate Shadway and DBOS databases and honor
  the role contract in `MIGRATIONS.md`; production is served at
  `https://api.shadway.com`.
- Both environments have all currently required variables and pin an explicit DBOS
  application version.
- The approval release adds durable workflow steps. Set staging
  `SHADWAYD_APP_VERSION=v1.0.0-beta.2`, deploy and smoke-test staging, then apply the
  same version and exact commit to production. Do not deploy this tree under beta.1.
- Verify `/healthz`, `/readyz`, authenticated approval list/get/approve/reject, replay
  of the same decision, and cross-mode isolation before promoting.

Sections 1.4 (commitment and evidence reads) and 1.5 (mandate SSE streaming)
landed 2026-08-18, completing the public API section. Commitment reads project
the runtime's Phase 8 lifecycle onto the contract's five-state enum in SQL, so
the filter and the returned value share one definition; evidence reads return
metadata with a null `access_url` until managed content storage exists. The
stream polls the events table (the LISTEN/NOTIFY tailer is deferred until
fan-out demands it), resumes by `Last-Event-ID` or the REST cursor, and the
mandate-scoped REST listing now returns ascending sequence order as the
contract promises. These are read paths and add no durable workflow steps, so
they need no DBOS application version bump beyond the pending beta.2.

Section 2 (managed resource provisioning) landed 2026-08-18 as the provisioning
framework: the internal `Provisioner` port and registry, encrypted org- and
mode-scoped resource records with the full state machine, idempotent
provision/suspend/repair/release/reassign operations, the reconciliation loop
for operations stranded by a crash, the `shadwayd resources` operator commands,
an idempotent provider-cost ledger, and automatic webhook targeting with
per-resource encrypted secrets. Provider identifiers and credentials exist at
rest only as AES-256-GCM ciphertext bound to the exact org, mode, row, and
column. No real provider bindings are registered yet — that is section 4 work
by design, since vendor SDKs stay out of the daemon module — so every
provider-facing operation fails closed with `ErrNoProvisioner` until then.
Provisioning is backend-only (no OpenAPI change) and adds no durable workflow
steps, so it needs no DBOS application version bump beyond the pending beta.2.

Section 3 (entitlements and paid add-ons) landed 2026-08-18. The add-on catalog
and the beta plan are code-owned in `internal/entitlements`; entitlement state
is per organization and mode with monthly unit quotas checked against the
idempotent `usage_records` metering. Granting an add-on provisions its backing
resources through section 2 (a re-grant heals failed or suspended ones);
suspending or ending an add-on suspends them, and releasing stays a separate
explicit operator decision. `entitlements.Service.Check` is the execution gate:
it returns the stable `capability_not_enabled`, `quota_exceeded`, and
`temporarily_unavailable` codes and fails closed on infrastructure faults.
Section 4's production executor MUST call Check before resolving any managed
resource or credential — that call site is where "enforce quotas before
provider execution" becomes load-bearing, and today no provider execution path
exists at all. The `shadwayd entitlements` commands cover manual beta
administration, and `entitlements report` reconciles metered usage and recorded
provider charges against provider invoices. Billing automation stays open by
design until the managed execution path is proven.

Retell replaces Vapi as the calling vendor (decided 2026-08-19). The
`providers/vapi` sketch is removed; the vendor-neutral `phone` capability is now
served by `providers/phone` (Retell confined to its `internal/retell`), with
Telnyx number supply and the per-agent number pool driven from
`shadwayd/internal/phonebind`. Telnyx replaces Twilio as the number and SMS
vendor (decided 2026-09-07); the vendor-neutral `sms` capability is served by
`providers/sms` with the Telnyx messages client confined to
`shadwayd/internal/smsbind`.

Phone number lifecycle: numbers are bought and owned in our Telnyx account,
attached to the deployment's SIP connection and messaging profile at order
time, and imported into Retell. A number is assigned to one agent at a time and
persists across that agent's tasks (each task snapshots it into its resource
pin). Removing the capability drains the number — existing mandates keep using
it until they end — then it detaches, quarantines for a cooldown (a number is a
durable identity a callback can still reach), and returns to the org pool for
reuse. A separate explicit release returns it to Telnyx permanently.

Ops prerequisites (one-time, out of band): in the Telnyx portal create a
credentials-auth SIP connection (its id is `SHADWAYD_TELNYX_CONNECTION_ID`, its
credentials `SHADWAYD_SIP_*`, its region-specific termination domain
`SHADWAYD_SIP_TERMINATION_URI`), set its inbound routing to the FQDN
`sip.retellai.com` over **TCP** (Telnyx-to-Retell over UDP does not connect),
create a messaging profile (`SHADWAYD_TELNYX_MESSAGING_PROFILE_ID`), create the
deployment's Retell voice
agent and PIN its published version in `SHADWAYD_RETELL_AGENT_VERSION` (the agent
must carry no ungoverned consequential tools — speak/listen/hangup/DTMF only),
and configure Retell's account-level call-event webhook at
`SHADWAYD_PUBLIC_BASE_URL/ingress/phone` (a number's inbound webhook alone does
not deliver call_ended/call_analyzed).

The agent's instructions, tools and webhook settings come from the repo:
`shadwayd/scripts/voice-agent/sync.py --agent <id> --base-url <SHADWAYD_PUBLIC_BASE_URL>`
publishes `prompt.md` with every tool below (plus `shadway_record_consent`)
and prints the version to pin. See docs/CALLS.md.

In-call actions (one-time, on the same Retell agent): the voice agent takes
governed actions mid-call through two custom function tools, not through tools of
its own. Register `shadway_action` (take an action) pointing at
`SHADWAYD_PUBLIC_BASE_URL/ingress/phone/action`, and `shadway_request_input` (ask
the principal for a value) — both are the only consequential tools the agent
carries, and everything they do is authorized by Shadway, never by the agent.
Insert `{{shadway_tool_manifest}}` into the agent's prompt: Shadway compiles the
per-call set of allowed actions and their argument shapes into that dynamic
variable at call time, so the agent only ever proposes tools this specific
mandate may attempt. Because an action runs the full authorization chain and may
place durable work, a call is a long-running function: set the function timeout
to about **2 minutes with 2 retries** (the default the agent should assume), and
enable **Talk While Waiting** so the agent keeps the counterparty engaged instead
of going silent. Shadway answers the synchronous call within a few seconds; an
action still running past that budget returns `pending`, and the completed result
is injected back into the live call when it settles.

## 1. Complete the public API

### 1.1 Mandate lifecycle

- [x] Implement `POST /v1/mandates/{mandate_id}/pause`.
- [x] Implement `POST /v1/mandates/{mandate_id}/resume`.
- [x] Implement `POST /v1/mandates/{mandate_id}/cancel`.
- [x] Make each transition atomic with its public event.
- [x] Make repeated commands safe under request idempotency.
- [x] Reject invalid lifecycle transitions with stable, actionable API errors.
- [x] Add storage, service, handler, conformance, and tenant-isolation tests.

### 1.2 Mandate amendments

- [x] Implement amendment creation and listing.
- [x] Validate that amendments only attenuate or validly replace authority.
- [x] Sign and persist the new authority version atomically.
- [x] Emit `mandate.amended` exactly once.
- [x] Ensure an in-flight task reads the current signed authority after wakeup.
- [x] Add pagination, idempotency, and concurrency tests.

### 1.3 Approvals

- [x] Implement approval create/persist behavior from the runtime notifier.
- [x] Implement approval list and retrieve.
- [x] Implement approve and reject commands.
- [x] Populate mandate `current_approval` expansion.
- [x] Resolve a pending approval exactly once.
- [x] Recheck authority before an approved action executes.
- [x] Encrypt one-time sensitive approval input and delete it after consumption.
- [x] Handle approval expiration and mandate cancellation.
- [x] Emit `mandate.approval_requested` and `approval.resolved` atomically.
- [x] Wake the exact durable workflow topic after resolution.
- [x] Add concurrency, expiry, replay, and tenant-isolation tests.

### 1.4 Commitments and evidence

- [x] Implement commitment retrieve and mandate-scoped list routes.
- [x] Implement evidence retrieve and mandate-scoped list routes.
- [x] Preserve bounded resource reads and cursor pagination.
- [x] Enforce organization and live/test isolation.
- [x] Add contract and storage tests for Phase 8 fields.

### 1.5 Event streaming

- [x] Implement the handwritten mandate SSE handler.
- [x] Support `Last-Event-ID` reconnects.
- [x] Send typed events with stable IDs and mandate sequence numbers.
- [x] Detect sequence gaps and support REST recovery.
- [x] Add heartbeats, bounded buffering, cancellation, and slow-client handling.
- [x] Add reconnect, deduplication, authorization, and shutdown tests.

## 2. Build managed resource provisioning

- [x] Define an internal provider `Provisioner` interface.
- [x] Add organization- and mode-scoped managed-resource records.
- [x] Model `provisioning`, `active`, `suspended`, `failed`, and `releasing` states.
- [x] Encrypt provider credentials and sensitive resource identifiers at rest.
- [x] Make provision, suspend, repair, and release operations idempotent.
- [x] Add a reconciliation worker for interrupted provisioning operations.
- [x] Add operator commands for inspect, retry, reassign, suspend, and release.
- [x] Record provider cost and usage without exposing provider details publicly.
- [x] Automatically configure provider webhooks during provisioning.

Managed resources include inboxes, browser capacity, phone numbers, calling
configuration, and SMS senders. They are not public API resources.

## 3. Add entitlements and paid add-ons

- [x] Define plans, add-ons, capability entitlements, and quotas.
- [x] Track entitlement state per organization and mode.
- [x] Provision resources when an add-on activates.
- [x] Suspend execution safely when entitlement ends.
- [x] Enforce quotas before provider execution (via `entitlements.Service.Check`;
      section 4's executor must call it before resolving a resource).
- [x] Return stable `capability_not_enabled`, `quota_exceeded`, and
      `temporarily_unavailable` errors.
- [x] Meter provider usage once per stable operation ID.
- [x] Reconcile provider invoices against Shadway usage records.
- [x] Support manual entitlement administration for the first beta.
- [ ] Connect billing automation after the managed execution path is proven.

## 4. Execute managed capabilities

- [x] Replace `deferredExecutor` with the production channel registry.
- [x] Resolve capability to managed resource only after an `Allow` verdict.
- [x] Keep credentials out of model context, public events, and application logs.
- [x] Create an effect intent before every consequential provider call.
- [x] Pass a stable idempotency key to providers when supported.
- [x] Reconcile providers that cannot guarantee native idempotency.
- [x] Emit execution started, completed, and failed events.
- [x] Record evidence and usage idempotently.
- [x] Bind managed Steel-backed browser capabilities (async store-claimed runs, durable
      fenced runner loop, egress-proxy domain enforcement).
- [x] Bind managed Retell-backed calling capabilities (pool-and-reuse, agent-scoped).
- [x] Bind managed Telnyx-backed SMS capabilities.
- [x] Bind managed email capabilities.
- [x] Execute mailbox send and reply, waking the sending task on an inbound reply.
- [x] Pass every provider conformance suite against its production adapter.

## 5. Process external events and approvals

- [x] Add authenticated provider webhook endpoints.
- [x] Verify signatures over the original request bytes.
- [x] Claim and deduplicate provider deliveries under a recoverable lease.
- [x] Normalize provider payloads into vendor-neutral external events.
- [x] Correlate events to the correct organization, mode, mandate, and task.
- [x] Record unmatched events rather than dropping them.
- [x] Emit `external_event.received` atomically with persisted state.
- [x] Wake the exact waiting workflow idempotently.
- [x] Replace `unavailableNotifier` with durable approval delivery.
- [x] Add redelivery, crash, orphan, and cross-tenant tests.

## 6. Deliver outbound webhooks

- [ ] Add a transactional-outbox delivery worker.
- [ ] Sign the exact outbound bytes with HMAC-SHA256.
- [ ] Support overlapping secrets during rotation.
- [ ] Retry with bounded backoff and stable delivery identity.
- [ ] Disable or quarantine persistently failing endpoints safely.
- [ ] Expose delivery diagnostics to operators.
- [ ] Add signature, rotation, replay, retry, and recovery tests.

## 7. Prove hosted durability and operations

- [ ] Complete staging and production configuration validation.
- [ ] Prove a waiting mandate survives a deployment.
- [ ] Prove provider effects cannot duplicate after a crash.
- [ ] Prove approval and external-event wakeups survive restart.
- [ ] Prove tenant and live/test isolation across every new path.
- [ ] Prove application and DBOS database backup and restore.
- [ ] Retain and restore mandate signing and secret-encryption keys.
- [ ] Add managed-resource and outbox operational metrics and alerts.
- [ ] Document workflow-version changes and old-worker draining.

## 8. Finish the TypeScript SDK

- [ ] Freeze the managed-beta OpenAPI contract.
- [ ] Regenerate from the pinned contract and generator version.
- [ ] Review all generated operation names and model changes.
- [ ] Supply idempotency keys automatically for mutations.
- [ ] Finish automatic pagination.
- [ ] Finish typed SSE reconnect, deduplication, and sequence-gap recovery.
- [ ] Normalize Shadway errors, retryability, and request IDs.
- [ ] Harden webhook verification and secret rotation support.
- [ ] Provide one obvious mandate watch/wait experience.
- [ ] Add hosted staging tests for create, stream, approve, and complete.
- [ ] Document a one-screen managed-capability quickstart.
- [ ] Run package-content, endpoint, credential, and secret scans.
- [ ] Publish `v1.0.0-beta.1` to npm.

The TypeScript SDK must not expose provider accounts, provider keys, managed-resource
records, DBOS, queues, workers, or tunnels.

## 9. Finish the Go SDK

- [ ] Regenerate from the same frozen contract.
- [ ] Preserve the reviewed handwritten layer across regeneration.
- [ ] Supply idempotency keys automatically for mutations.
- [ ] Finish idiomatic pagers and typed event iterators.
- [ ] Handle reconnects, context cancellation, deadlines, and cleanup.
- [ ] Normalize typed errors, retryability, and request IDs.
- [ ] Harden webhook verification and rotation support.
- [ ] Add hosted staging tests for create, stream, approve, and complete.
- [ ] Keep the quickstart conceptually identical to TypeScript and idiomatic in Go.
- [ ] Run module, endpoint, credential, and secret scans.
- [ ] Tag and publish the beta Go module.

## 10. External-beta acceptance

Using only a published SDK and Shadway API key:

- [ ] Create an agent with managed email, phone, SMS, and browser capabilities.
- [ ] Create a mandate.
- [ ] Execute a managed email action.
- [ ] Park waiting for an external reply.
- [ ] Deploy while the mandate is waiting.
- [ ] Receive the reply and resume the same mandate.
- [ ] Execute a managed call or SMS action.
- [x] Execute a managed browser action.
- [ ] Request and resolve a human approval.
- [ ] Complete the mandate.
- [ ] Replay a gap-free event history through REST, SSE, and webhooks.
- [ ] Confirm usage was recorded once per operation.
- [ ] Confirm no provider identity or credential appeared in the SDK or model context.

## Post-beta work

- [ ] Customer-hosted custom-capability runtime and `shadway dev` CLI.
- [ ] BYOK provider support.
- [ ] Python SDK.
- [ ] Separately scaled API and worker services with orphan adoption.
- [ ] Multi-version worker draining automation.
- [ ] Automated billing and self-service plan management.
- [ ] Multi-region execution and enterprise administration.
