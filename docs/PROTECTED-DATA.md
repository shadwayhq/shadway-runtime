# Protected Data — build status and pickup guide

First-class PII / secret handling for Shadway. This doc is the handoff for
finishing the build. It records what is committed, how to run and verify it, the
one pre-existing test failure to expect, and exactly where to pick up.

Branch: `protected-data` (off `master`). One commit per phase.
Approved plan (full design, rev 2): `~/.claude/plans/can-you-help-me-gentle-graham.md`.

## The rule everything serves

The model reasons over **task-scoped aliases** and approved projections. Disclosure
is a **deterministic, individually governed child action**. Plaintext exists only
inside the broker and the exact authorized sink. Every durable or model-visible
surface carries a **reference**, never the value.

Two orthogonal axes, kept separate:
- `SecurityLabel` (integrity, confidentiality, readers) answers *who may receive*.
- `ProtectedPolicy` (kind, exposure, allowed projections) answers *may the model
  possess or materialize*.

## Concept model

```
ProtectedSubject (person/household/business) ── memberships (actor, role)
   └─ Slot  "identity.ssn"  → current ProtectedValue version
        └─ ProtectedValue (immutable, encrypted) | ProtectedBlob (encrypted object)
Task-scoped Alias  "identity_ssn" ↔ (slot, value version)   ← the ONLY thing the model sees
DisclosureIntent (alias→value, parent/child op, capability, sink, destination, field, projection)
   → broker.Authorize  → consent rule (auto) | approval (pause) | deny
   → Authorization (immutable, per intent)
   → broker.Materialize (idempotent on child op) → Plaintext → sink
Audit: requested | authorized | denied | materialized | delivered | delivery_unknown | failed
```

## Package layout

```
protecteddata/                     root module, storage-neutral vocabulary
  kinds.go, slot.go, policy.go, intent.go, plaintext.go, sanitize.go, guard.go
shadwayd/internal/protectedstore/  ISOLATED repo: own pgx pool + DB role + schema `protected`
  store.go, aliases.go, governance.go, keys.go, keys_gcpkms.go, envelope.go,
  blob.go, blob_store.go, broker.go, guard.go, firewall.go, probe.go
shadwayd/internal/protectedbind/   adapters binding protectedstore to runtime ports
  inventory.go (agent.ProtectedInventory), disclosure.go (runtimeadapt.ProtectedDisclosureBroker)
shadwayd/migrations/               0030a schema+roles, 0031a disclosure, 0032a aliases
```

**Guard allowlist (design guideline, only partially test-enforced):** only `channel`,
`browserbind`, `phonebind`, `protectedbind`, and the protected API handlers may
import `protectedstore`. `planner`, `runtimeadapt`, `agent` must not — they use
neutral ports. `runtimeadapt` and `channel` reach the plane through ports
(`runtimeadapt.ProtectedDisclosureBroker`, `channel.ProtectedMaterializer`).

## What is committed (P1–P7 + P6b)

| Phase | Commit | What landed |
|------|--------|-------------|
| P1 | `442d4ce` | Root `protecteddata` vocabulary: Kind/DataClass/Exposure/Projection + fail-closed `DefaultPolicy`; `SlotKey`, `Alias`; `Plaintext` (unmarshalable, `Clear`, `NewPlaintext`); `SanitizedImage` (no public ctor); `ParamSpec.Protected` sidecar; `Execution.Protected map[string]Plaintext json:"-"`. |
| P2 | `2824beb` | Envelope crypto. `KeyProvider` (local via `secrets.Cipher`, refuses live at wrap; `gcpkms` Cloud KMS). AAD excludes KEK version; rotation touches only wrap metadata. Chunked authenticated blob streaming. |
| P3 | `8fed1d8` | Isolated `ProtectedStore` (migration 0030a): schema `protected`, subjects/memberships/slots/values/blobs/access_events, `shadwayd_protected` role, `VerifyIsolation` boot probe. Delete = crypto-erase; supersede = new version + slot repoint. |
| P4 | `c88984d` | Disclosure broker (migration 0031a): `consent_rules` (durable, mutable by `revoked_at`), `authorizations` (append-only, one per intent), `attempts` (idempotent on child op). `Authorize`/`Materialize` (no DB tx across KMS)/`MarkDelivered`/`MarkUnknown`/`ApproveDisclosure`/`DenyDisclosure`. |
| P5 | `abe30ff` | Leak boundary. `Guard` (HMAC fingerprints + shape patterns), `FirewallDriver` over model driver, `CheckDurable` on every durable sink. |
| P6 | `d1fe2e0` | Capture API (`/v1/protected/*`), task-scoped alias inventory rendered to the model, `protected.aliases` (migration 0032a). Native keyset pagination on the list endpoints. Also fixed a pre-existing input-lane leak (empty-kind inputs). |
| P6b | `3d520a1` | `request_input` protected lane: protected `InputKind`s + slot; `ResolveApproval` vaults protected answers (out of the one-shot store) and puts only `{alias, masked, slot}` on the Signal; agent records a masked, `ProvenanceProfile`-backed fact. |
| P7 | `221f4a0` | Capability protected params disclosed at API sinks. See below. |

### P7 detail (most relevant to what remains)

- **Schema threading:** `service/managed_capabilities.go` `propertySchema` emits an
  `x-protected: {kind, projection}` extension keyword — the only channel by which
  the sidecar survives schema compilation. `runtimeadapt/actionresolver.go`
  `protectedParamsFromSchema` reads it back.
- **Resolver authorization (invariant 4a):** `ActionResolver.resolveProtected` runs
  inside the existing `compileProposal` `dbos.RunAsStep` (replay-safe: the step is
  memoized, so `broker.Authorize`'s DB writes happen once). It resolves the alias,
  builds an `api_field` `DisclosureIntent` (`parent == child` op =
  `disclosureOperationID`, a sha256 of name+params; `Destination = action.Audience[0]`;
  `Field = paramKey`; `Projection` from the schema), calls `Authorize` **first**, and
  only on `DisclosureAuthorized` stamps `ParamLabels[key] = {Restricted,
  Readers:[canonical Destination], Sources:[{ProvenanceProfile, alias}]}` and appends
  `Action.ProtectedDisclosures{ParamKey, Alias, AuthorizationID}`. Readers come only
  from policy. Enforced by `gateway.Evaluate` → `EvaluateActionSecurity`
  (`gateway/gateway.go:185`, Audience ⊆ Readers); `channel/channel.go:406` is
  defense-in-depth.
- **Execution:** `channel.Proxy.Execute` materializes each authorization into
  `Execution.Protected` (keyed by alias), `defer`-clears it, and
  `MarkDelivered`/`MarkUnknown` after the call. An action carrying a disclosure with
  **no materializer** is refused — a value is never sent as its bare alias. A channel
  reads the value only through `shadway.Execution.ProtectedField(key) ([]byte, bool)`
  — a structural whole-field substitution that never stringifies the plaintext.
- **Ports/wiring:** `runtimeadapt.ProtectedDisclosureBroker` port +
  `protectedbind.NewDisclosure` adapter (store `ResolveAlias` + broker `Authorize`);
  `*protectedstore.Broker` satisfies `channel.ProtectedMaterializer` directly.
  `app/build.go` builds `app.protectedBroker = NewBroker(store, guard.(*Guard))`
  (the type-assertion reuses the **same** guard instance the leak boundary uses) and
  injects it into `worker.Deps.Disclosure` and, through `buildExecutor`,
  `channel.WithProtectedMaterializer`.

**Two deliberate scope decisions in P7 (not gaps):**
1. **Structured `api_field` only.** A protected param's whole value is the alias, and
   the whole field at the sink becomes the value. Splicing a secret token into a
   freeform email body is **intentionally unsupported** — it forfeits the "this param
   *is* this value" guarantee and routes secrets through model-authored prose.
2. **Consent-only.** A disclosure with no standing consent rule is **rejected**
   (`agent.RejectProtectedDisclosure`), so the planner learns consent is missing and
   can ask the user to grant it via the Permissions API. `needs_approval` and `denied`
   both reject. The interactive approve-a-disclosure round-trip is the first follow-up
   below.

## How to build, run, and verify

Two Go modules; always use `GOWORK=off` and run per module.

```bash
# from repo root (module github.com/shadwayhq/shadway-runtime)
GOWORK=off go build ./...
GOWORK=off go test ./...            # root: agent, channel, protecteddata, gateway, ...

# from ./shadwayd (module github.com/shadwayhq/shadway-runtime/shadwayd)
cd shadwayd && GOWORK=off go build ./...

# DB-backed tests need a fresh throwaway Postgres. The dbtest harness auto-migrates
# and creates the shadwayd_protected role.
psql -h localhost -U postgres -d postgres \
  -c "DROP DATABASE IF EXISTS shadwayd_scratch;" -c "CREATE DATABASE shadwayd_scratch;"
cd shadwayd && GOWORK=off \
  SHADWAYD_TEST_DATABASE_URL="postgres://postgres@localhost:5432/shadwayd_scratch?sslmode=disable" \
  go test -race ./...
# drop it again when done; use a fresh DB each run.
```

Regenerate on schema/contract changes, then check idempotence:
```bash
# root Makefile
make generate          # runs go generate in every module (oapi-codegen, sqlc)
make generate-check    # fails if regeneration leaves the tree dirty
make guard             # dependency allowlist test
```

OpenAPI contract test lives at `openapi/contract_test.go` (root module). It enforces
repo-wide rules — e.g. every `list*` operationId must declare cursor pagination.

### The gcpkms guard violation (fixed)

`TestServiceImportsOnlyApprovedDependencies` used to fail on this branch because
P2 put `keys_gcpkms.go` inside `internal/protectedstore`, importing the Cloud KMS
SDK directly into the service module.

It now lives in its own module at `shadwayd/keys/gcpkms`, implementing the
`protectedstore.KeyProvider` port, with the composition root selecting it. The
allowlist route was considered and rejected: the SDK drags roughly twenty
indirect dependencies (gRPC, the Google API stack, s2a, otel-grpc, genproto) into
the service's module graph, which is exactly what the guard exists to stop. Those
now arrive as indirect dependencies of a nested module instead, the same shape as
the provider and model modules.

`ProviderGCPKMS` had to be exported from `protectedstore` so the module can stamp
and check the same stored provider id. Nothing else about the envelope changed.

## Current status and where to pick up

P7 through P11 are implemented in this worktree. Continue with the acceptance
canaries, then P12 (optional chat-ingress DLP) and the PSP client that P11's
payment sink is waiting on.

### 0. P7 follow-up — interactive approve-a-disclosure (implemented)

Pending API-field disclosures now travel as reference-only action metadata, pause
with `requirements:protected_disclosure`, and the hosted approval service exchanges
them for broker authorization references before execution. The approval API includes
`remember`. Remaining before the larger acceptance gate: database-backed
plaintext-leak canary coverage.

`broker.Authorize` returning `needs_approval` now produces a real pause rather than
a rejection. Approval routes to `ApproveDisclosure`; denial routes to
`DenyDisclosure`; `remember` creates the standing consent rule. Resume binds the
exact returned authorization references and fails closed on missing, duplicate,
unexpected, or mismatched references before a fresh gateway check.

### P8 — Browser: protected disclosure as a governed child action (implemented)

`browser.run` accepts and durably snapshots a bounded, canonicalized
`protected_aliases` allowlist, and replay identity includes that allowlist. Protected
tools are exposed only on such runs. The reasoner can propose protected fill/upload,
but the driver owns alias membership, child-operation identity, broker authorization,
materialization, delivery marking, and the reference-only child ledger entry.

An approved fill uses a distinct `ProtectedFill` provider sink that accepts
`protecteddata.Plaintext`; it cannot pass through the ordinary model-authored `type`
action. Denials are recorded without materialization. `needs_approval` records a
Pause child decision and settles the run as `browser.input_required`/`waiting_input`.
An ambiguous vendor response marks the disclosure delivery unknown and the browser
step indeterminate.

Protected upload proposals are deliberately refused before alias resolution or
materialization because the current protected plane has no blob-slot/object-store
pointer and the browser port has no file-input sink. That is the safe completed P8
behavior; enabling upload depends on the blob offload chore below and a P9-grade
DOM/file-input implementation.

The autonomous browser sub-agent therefore never discloses on an injected page's
say-so: `propose_protected_fill {alias, element_handle, semantic}` and
`propose_protected_upload {alias, element_handle}` are proposals only. The runtime
turns a fill into `exec:<run>:<step>:disclose`, builds the browser-field intent with
the active page origin and structured field binding, and calls the broker. The
`action.disclosed` ledger kind records successful/ambiguous delivery with an
authorization proof reference, while Deny/Pause use `action.denied` with the actual
verdict.

### P9 — DOM/frame-bound secure fill + durable `sensitive` mode (implemented)

Every protected fill now validates against a fresh DOM/accessibility snapshot
before the broker is even consulted: the proposed element must exist, be a
visible editable field, live in a frame whose origin matches the page origin,
and still overlap the reasoner's claimed semantic. Any drift settles the step
`not_applied` with a recorded Deny (`protected_element_missing`,
`protected_frame_origin_mismatch`, `protected_semantic_drift`, ...) and the
reasoner decides again from a fresh observation. No snapshot means no fill —
there is deliberately no bbox fallback. The disclosure intent's destination is
the verified element's `frame_origin`, and the driver clicks the verified
node's center itself before typing, so the keystrokes land in the node the DOM
check bound, not wherever the caret last was.

The durable `sensitive` bit (migration `0035`, `browser_runs.sensitive`) is
stamped — fenced, sticky, never cleared — after authorization and before
`Materialize`, so a takeover inherits it. While sensitive, `observe` never
hands the model a raw frame: the DOM text is checked through the leak guard
(fingerprints of materialized values plus shape patterns), and only when it
proves clean does the driver fetch pixels — then only as a
`protecteddata.SanitizedImage` with every editable element's bounds painted
over (defense in depth; the DOM text is the primary evidence). A tainted or
unavailable DOM withholds the view entirely: URL-only observation with an
explanation the model can act on. A nil leak guard fails closed to withheld.

The firewall's raw-image rejection from P5 now engages: the reasoner sets
`Request.SensitiveVision` from the durable run row, image parts carry the
sanitizer proof in `ContentPart.Sanitized` (only `protecteddata.Sanitize` can
construct one), vendor drivers encode via `ContentPart.ImageBytes()`, and
`FirewallDriver` refuses any raw `PartImage` on a sensitive request — and any
part carrying both raw bytes and a proof, on every request.

The Steel client's `DOMSnapshot` (`GET /v1/sessions/{id}/dom`) is a provisional
wire contract; a vendor without the surface answers 404/405/501, which
`IsDOMUnavailable` classifies and the driver treats as "no DOM evidence" —
protected fills blocked, sensitive visuals withheld. Only the internal client
changes when Steel's real endpoint shape is confirmed.

Touched: `browserbind/{driver,reasoner,runner}.go`,
`providers/browser/{dom,session,sessions}.go`, `internal/steel/dom.go`,
migration `0035`, `storage/browser_runs.go` (`MarkBrowserRunSensitive`),
`modeldriver` (`Sanitized` part, `SensitiveVision`), `protectedstore/firewall.go`.
Step redaction for protected fills (`{kind, alias, element}`, no length/hash)
already landed in P8's `protectedStepParams`.

### P10 — Phone, only as far as the vendor allows (implemented)

`phone.call` accepts `protected_aliases`, a bounded list (four) of task-scoped
aliases the voice agent may use to identify the caller. The list is part of the
call's replay identity, so the same operation id with a different alias set is
refused rather than dialed twice.

**The sink picks the projection, not the capability author and not the model.**
The alias list is declared with a new sidecar, `protecteddata.ProtectedAliasList
{Sink}`, carried into the tool schema as `x-protected-list` and read back by the
resolver. For each alias, `protecteddata.SinkProjection(sink, kind)` returns the
narrowest projection the sink may carry: over the phone that is `last4`, or
`exists` for a kind with no last4 (DOB, document). A kind whose only legal
projection is `full` (password, OTP) cannot be disclosed over voice at all.

**A value the sink cannot protect pauses to a person, and is never approval
gated.** The resolver records it as `Action.BlockedProtectedDisclosures` and
never resolves it further: no intent is built, the broker is never asked, and
nothing is materialized. `applyRequirements` then pauses with
`requirements:protected_sink_unsupported`, which outranks the
`requirements:protected_disclosure` approval pause, and the notification carries
the blocked aliases. The only thing a person can approve here is running the
action *without* that value. This is deliberate: an approval cannot make a sink
able to protect what it cannot protect.

**The vendor gap this exists for.** Retell gives Shadway no way to suppress DTMF
capture or call recording. A whole secret spoken or keyed into a recorded call
lands in a vendor-side recording outside Shadway's control and outside the
broker's audit, so the plane refuses the disclosure rather than pretending the
audit trail covers it. Enabling full projections over voice depends on a vendor
contract for per-call recording suppression and DTMF masking; until then
`SinkProjection` is the single place that decision lives.

**Execution.** The authorized path reuses P7's machinery end to end: the resolver
authorizes inside `compileProposal`'s step, stamps `ParamLabels
["protected_aliases"]` Restricted with the broker's canonical E.164 as the sole
reader, and `channel.Proxy` materializes each authorization into
`Execution.Protected` before the channel runs. The phone channel reads each
value through the new `Execution.ProtectedAlias(alias)`, the list-shaped sibling
of `ProtectedField`, and places it as a Retell dynamic variable named
`protected_<alias>` — namespaced so a disclosure can never overwrite a runtime
context variable. The bytes stay `[]byte` the whole way: `retell.CallVariables`
has a hand-written `MarshalJSON` that escapes them straight into the request
body, and the encoded body is zeroed once the request completes, the same
discipline as P8's `protectedTypeAction`.

**Post-call `summary`.** The summary is already covered by P5's leak boundary
rather than by anything new here. It arrives as `phone.get_call` output, is
labelled untrusted, and reaches the model only through durable sinks that run
`CheckDurable` (ledger `Record`, `SaveState`, `RecordContext`). A summary
echoing a materialized value aborts the write instead of persisting it. Note the
guard fingerprints full disclosures; a `last4` projection is the approved
projection and is not treated as a leak.

Touched: `protecteddata/policy.go` (`ProtectedAliasList`, `SinkProjection`),
`actionspec.go` (`ParamSpec.ProtectedList` + alias-shape check per item),
`shadway.go` (`BlockedProtectedDisclosure`, `Execution.ProtectedAlias`),
`service/managed_capabilities.go` (`x-protected-list`),
`runtimeadapt/actionresolver.go` (alias-list authorization, `authorizeDisclosure`),
`agent/{enforce,agent}.go` (the blocked pause and its notification metadata),
`providers/phone/{actions,channel}.go`, `providers/phone/internal/retell/`
(`CallVariables`, request-body zeroing).

No `phonebind` change was needed: the broker reaches the phone channel through
the materializer the composition root already installs on the proxy.

### P11 — Payment instruments (implemented)

P11 follows the **Agentic Commerce Protocol Delegate Payment specification**
(OpenAI and Stripe, Apache 2.0, spec version `2026-04-17`) rather than a shape of
Shadway's own. Two reasons. First, a payment credential is only as safe as the
constraints the receiving PSP enforces, so those constraints have to be stated in
a vocabulary the PSP already validates. Second, an agent payment plane nobody
else speaks is not a plane, it is a private convention.

AP2 was considered and rejected as unimplementable here: it needs user-held
signing keys, SD-JWT verifiable credentials, a trusted signing surface, and
counterparties that verify mandates. Shadway has none of those.

**Shadway sits on the agent side of that specification, never the PSP side.** The
PSP side of `delegate_payment` accepts a raw PAN and is inside PCI DSS scope. The
agent side holds a processor-issued instrument reference, asks its PSP to mint a
vault token scoped by an allowance, and forwards only that token. Per the PCI SSC
tokenization guidance a system stays outside the cardholder data environment only
while it cannot store, process, or transmit a PAN, so that boundary is enforced
structurally rather than by discipline:

- `service.Capture` refuses a card-shaped value for `payment_instrument`
  (`protecteddata.LooksLikeCardNumber`: 12 to 19 digits, Luhn) and requires the
  PSP's masked display. The refused value is never echoed, logged, or named.
- `service.VaultInput` refuses `payment_instrument` outright. A value a person
  typed into a conversation is not a processor reference.
- A `payment_instrument` may reach **only** `SinkPayment`. Browser field, phone,
  API field, and upload all deny it in `DisclosureIntent.Validate`, so a
  compromised page cannot make the agent read a card into a form.

**The allowance is the purchase binding.** `protecteddata.Allowance` is the ACP
Allowance object field for field: `reason` (only `one_time`), `max_amount` in
minor units, lowercase ISO-4217 `currency`, `checkout_session_id`, `merchant_id`,
`expires_at`. It is required for `SinkPayment` and forbidden elsewhere. It rides
inside the authorization's `intent` jsonb, already the immutable record of what
was allowed, so it needs no column of its own.

Every allowance field is folded into `AttemptKey`, so an authorization to pay one
merchant one amount for one checkout cannot be replayed for a different one. The
allowance is checked for expiry twice: at `Authorize`, and again at `Materialize`
right before anything is decrypted, because an approval can sit for hours between
the two.

**Consent carries a cap.** Migration `0036` adds `payment` to the consent sink set
and adds `allowance_max_amount`, `allowance_currency`, `allowance_merchant_id` to
`protected.consent_rules`, with a check constraint making them inseparable from
the payment sink in both directions. Approving with `remember` stores the
approved amount as the standing ceiling, so "remember this" means "up to what I
just approved". A purchase rides a rule only when the merchant and currency match
and the amount is at or under the cap; anything else falls back to approval.
`ErrSpendCapRequired` refuses a payment rule with no cap, and a cap on any other
sink. The cap is on the wire as `spend_cap` on `ConsentRule` and
`ConsentRuleCreateParams`.

**Not built: the PSP client.** There is no payment provider in `providers/` yet,
so nothing calls `delegate_payment` to exchange the instrument reference for a
vault token. P11 is the plane, the way P7 was the plane before P8 gave it a
browser. The sink is defined, governed, audited, and fails closed; wiring a PSP
is the follow-up, and it is the piece that decides which processor Shadway speaks
to first. Stripe's Shared Payment Token is the first ACP-compatible
implementation and the obvious candidate.

Touched: `protecteddata/payment.go` (new: `Allowance`, `LooksLikeCardNumber`),
`protecteddata/intent.go` (`SinkPayment`, `DisclosureIntent.Allowance`,
`validatePayment`, allowance in `AttemptKey`), `service/protected.go` (capture
refusals), `api/handlers/protected.go` (`spend_cap` mapping and the payment error
responses), `protectedstore/broker.go` (payment destination, allowance expiry,
`spendWithinRule`, cap on remember), `protectedstore/governance.go` (`SpendCap`),
`openapi/openapi.yaml`, `migrations/0036_payment_allowance.sql`.

### P12 (optional) — Chat-ingress DLP

- SSN/ID spans → vault + `<PROTECTED:alias>`; PAN → redirect to PSP capture, not
  vaulted; CVV → dropped. Fallback only.

### Carried-forward chores (not a phase)

- **Retention sweeper**: hard-delete crypto-erased values past retention and clear
  expired `approval_inputs` and `once` protected values. No sweeper exists yet. The
  `once`-capture expiry and crypto-erase (`wrapped_dek` null + `deleted_at`) are
  already written; nothing reclaims them.
- **Blob slot pointer + object-store offload** for `ProtectedBlob` (P2/P3 stored blob
  chunks in the DB with `object_key` reserved).

## Acceptance gate — the canary tests (build these alongside P8+)

The plan's P5 names these as the gate; they are **not built yet** and need the P7
param wiring plus a production capability that declares a protected param:

1. `agent/agent_test.go` harness: vault a `SHADWAY_CANARY_<rand>` SSN, run a scripted
   plan that uses a protected param, and assert prompts, executor calls, recorder
   events, notifier, and context recorder contain the **alias only**, and that
   `Execution.Protected` held the plaintext exactly once.
2. `shadwayd/conformance/protected_canary_test.go` on Postgres: dump every table and
   assert zero hits outside `protected.values.ciphertext`.
   Cases: crash injection at authorize/materialize/sink/mark-delivered, concurrent
   attempts, KEK rotation mid-mandate, superseded/deleted value, cross-subject alias,
   model-response echo. Repeat for `password` and `gov_id`.

Note: no production capability sets `ParamSpec.Protected` yet, so the P7 path is live
but unexercised in production until one does. The canary tests will need a fixture
capability that declares a protected param.

## Invariants (assert these in tests)

1. Only `protectedstore/broker.go` reads ciphertext; the app DB role cannot SELECT it.
2. `Plaintext` is not JSON-marshalable; `Execution.Protected` is `json:"-"`;
   `SanitizedImage` has no public constructor.
3. Same attempt key ⇒ replay returns the same plaintext; a different child op ⇒ a new
   authorization.
4. Every disclosure state transition is recorded atomically with its mutation
   (access event in the same tx), including denials; no DB tx is held across KMS.
4a. `Readers` on a protected param come only from `Authorization.Intent.Destination`;
    `inferAudience` is a proposal input, never a reader source. (P7, done.)
4b. `Authorization` rows are immutable and intent-specific; durability lives in
    `consent_rules`.
5. Every durable/textual sink runs `CheckDurable`; model request and completion run
   the firewall.
6. Alias scope is validated against the task's derived subject/org/mode, never trusted.
7. One value, many aliases; supersede/delete acts on the single version.
8. Data AAD never contains the KEK version; rotation touches only wrap metadata.
