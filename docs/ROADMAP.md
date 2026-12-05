# Shadway SDK — roadmap to a day-one product

This is the working tracker for taking the SDK from "governance kernel proven in production"
to the manifesto's day-one: **one mandate that emails suppliers, waits days, wakes on the
reply, makes a phone call, hits an authority boundary, gets a human approval, and
completes — with the whole story reconstructable from the ledger.**

It is written to be self-sufficient: design decisions already made are recorded inline so
a fresh session doesn't need to re-derive or re-litigate them. Check items off as they
land; append decisions when they're made. This repository tracks Shadway only.

**Companion docs:** `README.md` (the invariant and repository boundary),
`openapi/README.md` (the public API contract), `docs/*.mdx` (the public docs —
treat as spec, not description).

---

## Standing rules (apply to every phase)

- **The invariant**: the model proposes; the deterministic gateway disposes; credentials
  live with the executing channel, never the model. Every new feature must preserve it.
- **Isolation**: the runtime imports no application and names no vendor — capability
  names only. `internal/guard` + depguard enforce narrow dependency allowlists.
- **Style bar**: Google/Uber Go standards. Doc comments explain *why* and the invariant
  being protected; tests are table-driven and prove contracts (see the tamper tests in
  `mandate_test.go` for the tone). `gofmt -l` clean, `go vet` clean before commit.
- **Determinism**: anything inside `agent.Run` obeys the DBOS workflow contract — all
  I/O in steps, no wall clock / randomness / map-iteration branching in the body.
  Config changes that alter loop shape require an AppVersion bump.
- **Commit style**: one commit per completed phase (or coherent slice), message explains
  the invariant/behavior change, `Co-Authored-By: Claude Fable 5 <noreply@anthropic.com>`.

## Where we are (verified 2026-08-12)

Built, tested, and proven as a running system:

- **Mandate** — signed (Ed25519), versioned, append-only store; tamper tests cover every
  authority field including capability scope.
- **Gateway** — pure seven-check evaluator: expired → capability → prohibited → deny →
  allow → limits → boundary. Fail-closed.
- **Capabilities & grants** (commit `54d5936`) — action names are namespaced
  (`browser.start_run`); `Mandate.Capabilities` is signed scope (deny reason
  `no_capability`); `Task.Grants` maps capability → credential ref; `channel.Registry.Bind`
  binds capability → executing channel at the composition root. Mandate/grant drift
  surfaces as a recorded `no_grant` result (non-fatal). One task can hold many
  capabilities under one mandate.
- **Channel/Proxy** — credential interlock (no Allow → no credential read), just-in-time
  resolution, idempotency key + Authority forwarded verbatim.
- **Agent loop** — durable DBOS workflow: plan → gate → execute → record; directives
  `continue/sleep/await/done/fail/request_input`; pause→approval and request-input paths
  proven; crash recovery exactly-once on Postgres (cross-process test).
- **Ledger** — hash-chained audit + billing meter + trace export.
- **Scheduler** — DBOS runtime wrapper; durable Sleep/Recv; out-of-workflow `Wake`.

External validation (2026-08 research sweep): the gateway design matches the fix the
confused-deputy literature prescribes for LangChain/LlamaIndex-class frameworks
(deterministic fail-closed per-call authorization, policy out-of-band of the model);
DBOS is a recognized production-grade durable-execution engine; structured state over
transcripts is the research consensus for long-horizon agents. Key refs at the bottom.

---

## Phase 1 — Gateway hardening from the research sweep  ☐

Small, do first. Two findings from the 2026-08 research review.

### 1.1 Close the `amount_minor` omission hole  ☑

**The bug**: `gateway.ActionAmountMinor` (`gateway/gateway.go`, ~line 190) treats a
missing/non-numeric `amount_minor` as zero spend, so *the model chooses whether the spend
cap applies* by omitting the param — exactly the "model supplies the authorization fact"
confused-deputy failure. Earlier consumers happened to use zero-spend actions; the
runtime itself still needed to fail closed for every domain.

**The fix (agreed)**: make spend declaration structural.
- [x] Add `SpendBearing bool` (or `RequiresAmount`) to `shadway.Rule`.
- [x] Gateway: an action matched by a spend-bearing allow rule that does **not** declare a
      numeric `amount_minor` param → `Deny`, reason `undeclared_spend`.
- [x] Tests: omission denied; declared-and-under-cap allowed; declared-and-over-cap still
      routes to boundary; non-spend rules unaffected.
- [x] Doc: update the `ActionAmountMinor` comment — "missing = zero" is only acceptable
      for rules not marked spend-bearing.

### 1.2 Bounded param constraints  ☑

`Rule.Params` is exact-equality only. The negotiation family needs ranges and sets
("accept offers only between X and Y", "destination ∈ approved list") — and value-level
authorization is what the ScopeGate/PAuth line of work says separates real authorization
from capability gating.

- [x] Add a constraint type alongside exact params. Keep it boring — closed set of
      operators, no expression language:
      `Constraint{Key string; Min/Max *float64; OneOf []any}` (equality stays as-is).
      (Decision recorded: an operator-less constraint still requires the param to be
      present; OneOf compares by equality — author values as they arrive post-JSON,
      i.e. numbers as float64.)
- [x] Gateway match: every constraint must be satisfied by a present param; missing param
      = no match (fail-closed), consistent with 1.1.
- [x] Tamper tests: constraints are inside the signed bytes (they ride on Rule, so free —
      add two cases: unmark spend-bearing, widen a constraint).
- [ ] Update `docs/authority.mdx` when the public docs get revised.

**Exit**: both landed and available to every mandate author.

---

## Phase 2 — Ingress: external events wake tasks  ☑

**The gap**: `DirectiveAwait` + `scheduler.Wake` exist, but nothing turns "the supplier
replied" into a signal on the right task's topic. Applications otherwise hand-wire
webhooks per case. This
is the missing half of waiting and the prerequisite for every provider.

**Agreed design** (new SDK package `ingress`):

- `ExternalEvent` (root package noun): normalized inbound occurrence —
  `{Provider string; ProviderEventID string; Capability string; Kind string
  ("email.received", "phone.call_ended"); TaskID string; CorrelationKey string;
  Payload map[string]any; Proof string; ReceivedAt time.Time}`.
- `Correlator` port: providers hand ingress a raw event + candidate correlation keys
  (thread ID, call ID, To/From address); the app-implemented Correlator resolves them to
  a task ID. The SDK owns the pipeline, not the lookup — correlation data (which thread
  belongs to which task) is app/provider state, kept via a store the task writes when it
  initiates an outbound interaction ("I sent email in thread T for task X").
- `Router`: on a resolved event — (1) append an event entry to the ledger (this is an
  Observation, see Phase 4), (2) persist it for the context assembler, (3)
  `scheduler.Wake` the task's await topic if it is parked. Duplicate delivery must be
  safe: dedupe on `(provider, provider_event_id)`.
- Await topics today are `await:{taskID}:{wake}` — the router can't know the wake number.
  **Decision (made at build time)**: (a) task-stable topic `await:{taskID}`
  (`agent.AwaitTopic`, exported so the router computes it). Wake-scoped uniqueness
  stays where it was protecting something — approvals and input requests keep their
  per-wake topics. Bonus from DBOS buffering: an event delivered while the task is
  running satisfies the next await instantly, so nothing is missed; the flip side
  (an await can be satisfied by a different event than the planner expected) is
  documented — the planner reads what arrived and re-awaits if it wasn't it.
  **This changes loop shape: deployments adopting it require an AppVersion bump**.

Further decisions recorded while building:
- Dedupe is a durable lease state machine on `(provider, provider_event_id)`:
  atomic `Claim` elects one live delivery, `Complete` makes success final only after
  recording and waking, and `Release` makes ordinary failures immediately retryable.
  Leases expire by database time so process death cannot strand an event. Lease tokens
  are fresh fencing capabilities and are returned only to the owner—never on Busy or
  Completed results.
- Event recording is insert-once by `(provider, provider_event_id)` and task waking is
  at-most-once by `(task_id, ingress_message_id)`. This closes the partial-success windows
  where a retry follows a committed record, delivered wake, or lost completion
  acknowledgement.
- `Correlator.Correlate` returns `("", "", nil)` for "no task claims these keys"
  (→ orphan) and reserves errors for infrastructure failure (→ webhook 5xx → provider
  retry, which happens before the mark lands).
- The wake signal (`agent.EventSignal`) carries the event's compact fields; the loop
  clips the payload to 2KB in the history note (Phase 3's compiler owns real context
  management). The full event stays durable in the app's event record.

Checklist:
- [x] Root nouns: `ExternalEvent` (+ doc: events are *assertions about the world*, not
      commands; the model reads them, the gateway still governs any resulting action).
- [x] `ingress` package: `Router` with injected `Correlator`, dedupe store port, event
      recorder, and `Waker` (an adapter func over `scheduler.Wake`, which is generic
      and so cannot sit behind a method set directly).
- [x] Loop: stable await topic + surface received events into the next prompt
      (history entry, rendered by `describeSignal`; timeout deliberately records
      nothing so presence-of-entry distinguishes "event" from "timed out").
- [x] Tests: event → correlated → recorded → parked task resumes (real DBOS end-to-end
      through the real Router in `agent_test`); duplicate delivered twice wakes once
      (incl. 16-way concurrent race); every partial failure remains retryable; a lost
      completion acknowledgement does not repeat work; orphan recorded, not dropped;
      port failures propagate stage-correctly.
- [x] `adaptertest` holds application implementations to the durable contract across
      concurrency, adapter reconstruction, lease expiry, stale tokens, and identity
      collisions; production database adapters run it against their actual store.

**Exit**: a parked task resumes because an outside system called a webhook, through SDK
machinery, with the event in the ledger.

---

## Phase 3 — Context compiler port + layered state  ☑

**The gap**: `State.History` is replayed into the prompt wholesale every wake
(`agent/agent.go` `assemblePrompt`); `MaxWakes` defaults to 50. Fine for
cancel-a-subscription; collapses on a 3-week 500-event mandate. Research consensus
(StructAgent "unified causal state", MAGE execution-state management): structured state,
not transcripts. **The long-lived thing is the mandate, not the LLM process.**

**Agreed design**:

- New port in `agent`:
  `type ContextCompiler interface { Compile(task Task, st State, trigger Trigger) (shadway.Prompt, error) }`
  where `Trigger` says why we woke (event arrived / timer / input provided / fresh).
  Today's `assemblePrompt` becomes `DefaultCompiler` — behavior-identical so consumers
  opt into richer compilation deliberately.
- Layered state (introduce types now, populate incrementally):
  - `MandateSpec` — already have (the mandate itself).
  - `WorldState` — typed facts with status `asserted | verified | stale | conflicted`
    and provenance (which event/result produced them). Starts as a small struct; the
    full claims/verification machinery is Phase 8.
  - `Commitments` — promises made/received that still bind future behavior.
  - `WorkingState` — current plan/goal, model-writable, small.
  - `History` — stays as the audit record; stops being the default prompt payload.
- Budgeted compilation: mandate+authority always; verified world state; active
  commitments; recent N events; retrieved evidence on demand. Percentages are guidance,
  not code — start with fixed sections.
- Dashboard hook (Phase 7): persist the compiled context per reasoning step ("what the
  model knew when it decided") — design the storage now, even if unexposed.

Decisions recorded while building:
- `Trigger` gained a fifth kind, `continue` (a DirectiveContinue wake is a real cause,
  distinct from initial/timer/event/input), plus `Wake` and — for event wakes — the
  received `Signal`. An await TIMEOUT maps to `timer` ("time, not information, woke
  us"), distinguishable from an event both by kind and by the absent history entry.
- `Compile` runs in the workflow BODY (not a step) and therefore MUST be pure — the
  port doc spells out the contract: no IO/clock/randomness/map-iteration; retrieved
  evidence is staged into State by step-executed machinery beforehand. `WorldState`
  holds facts as an ordered slice, not a map, for the same replay-determinism reason.
- `WorkingState` is wired as model-writable NOW via `Plan.Working` (replaced whole —
  no merge semantics to get wrong; carries no authority). World/Commitments writers
  land with Phase 4 (reconciliation observations) and later provider work.
- `CompiledContext` recording is an optional `ContextRecorder` dep: nil = skipped
  step, so wiring it into a live deployment is an AppVersion bump. The record stores
  the compiled Prompt verbatim — fidelity to what was actually sent, immune to
  later compiler changes.
- The byte-identical proof is a GOLDEN captured from the pre-refactor
  `assemblePrompt` (testdata/golden_*.json) — regenerating it from current code
  would make the test circular; the test says so in its doc comment.

Checklist:
- [x] `ContextCompiler` port + `DefaultCompiler` extraction (pure refactor, no behavior
      change; nil Compiler selects the default).
- [x] `Trigger` type; loop passes it (initial / continue / timer / event / input);
      `applyDirective` is the single place the directive→next-trigger mapping lives.
- [x] Layered state types on `State` (WorldState/Commitments/WorkingState), persisted via
      the existing `Store` (JSON), zero-value = today's behavior (proven: zero-value
      State serializes with no new keys).
- [x] A `CompiledContext` record per planning step via the optional `ContextRecorder`
      port, carrying task/wake/trigger/prompt/clock for an internal observability
      projection. Compiled context is not a top-level public resource.
- [x] Tests: default compiler output byte-identical to the pre-refactor golden across
      all trigger kinds; a full workflow run proves a custom compiler sees every
      trigger kind (with the event signal attached), the model's WorkingState update,
      and one CompiledContext per wake.

**Exit**: an app can replace prompt assembly without forking the loop, and state has
somewhere structured to live besides the transcript.

---

## Phase 4 — Observation & reconciliation  ☑

**The gap**: `Result.OK` is trusted. Real world: API times out but the email is in Sent;
carrier says booked but no confirmation exists. What the agent *intended*, what the API
*returned*, and what *actually happened* are three different things.

**Agreed design (minimal v1 — not the full epistemics)**:

- Ledger event vocabulary grows two entry kinds: `action.executed` (transport result —
  today's Result) and `action.reconciled` (post-hoc judgment). Design the schema now so
  it never needs rewriting; full claims/evidence lands Phase 8.
- Optional per-channel `Reconciler` port:
  `Reconcile(ctx, ex Execution, transport Result, err error) (Observation, error)` —
  invoked inside a step when execution errored ambiguously (timeout, 5xx, unknown), and
  optionally read-after-write on success for high-consequence actions.
- `Observation` (root noun): `{Status: confirmed | refuted | unknown; Evidence string;
  Output map[string]any}`. `unknown` after reconciliation → surface to planner; the
  planner (not the SDK) decides retry/replan/escalate — retrying an *effect* is a
  business decision.
- Verification policy per capability (`NONE | READ_AFTER_WRITE`) declared at `Bind` time
  via an options struct — the seam where richer policies
  (`AUTHORITATIVE_SOURCE`, `INDEPENDENT_CONFIRMATION`, `HUMAN`) land later without
  re-plumbing.

Decisions recorded while building (built at full fidelity, plus the Phase-8
pull-forward of observation→world-state wiring):
- Reconciliation lives in the PROXY, not the loop: checking an effect (reading
  the Sent folder, fetching the run artifact) needs the same credential
  performing it did, and credentials never reach the loop. The reconciler
  receives the exact resolved Execution the channel got.
- `Result.Indeterminate` is the channel's honest "I don't know if it landed"
  (timeout, 5xx) — the trigger for ambiguity reconciliation. Definitive
  failures (auth rejected) are NOT reconciled: nothing to find out. A channel
  transport ERROR with a reconciler bound is recovered into an indeterminate
  result + observation instead of failing the run — a timeout stops being
  fatal the moment something can go look. Without a reconciler it propagates
  exactly as before.
- A broken reconciler degrades to `unknown` with the failure as evidence — a
  failing checker must not kill a run, and "we still don't know" is the
  truthful account.
- `WithVerification(VerifyReadAfterWrite)` without a reconciler is rejected at
  Bind time (a verification promise with nothing to keep it fails at the
  composition root). Richer policies (authoritative-source, independent,
  human) are additive values at this same seam.
- Pull-forward: observation Output writes WorldState facts. Both confirmed AND
  refuted produce VERIFIED facts (a refutation verifies what was found
  instead); only unknown teaches nothing. Upsert is conflict-not-overwrite:
  verified-over-different-verified marks `conflicted` (newest value kept,
  status is the flag; both-sides conflict records are Phase 8);
  verified-over-asserted/stale replaces (verification correcting a claim is
  the system working). Keys walked sorted — map iteration in the workflow
  body would break replay.
- Ledger `Kind` ("" reads as action.executed for pre-kind entries) and
  `Observation` ride omitempty, so every pre-existing chain digest verifies
  unchanged — pinned by test, including a mixed legacy/kinded chain and an
  Observation tamper case. The recorder writes kinds explicitly and the read path
  reconstructs faithfully (chain verified through a Postgres round-trip).

Checklist:
- [x] `Observation` noun + ledger entry kinds (append-only-compatible schema change).
- [x] `Reconciler` port; proxy invokes on ambiguous outcomes (indeterminate result,
      channel error) and on read-after-write success; loop records both entries.
- [x] `Bind` options: `WithVerification(policy)` + `WithReconciler`; default `NONE`
      (today's behavior).
- [x] Tests: timeout + reconciler-confirms → recorded as confirmed, facts written
      verified, no duplicate execution, both lines surface to the planner;
      reconciler-unknown → planner sees it next wake, world state untouched; the
      full proxy matrix (definitive vs indeterminate vs read-after-write vs
      recovered channel error vs degraded reconciler).

**Exit**: a channel timeout no longer forces a blind retry-or-give-up; the ledger
distinguishes "we called the API" from "the thing is true".

---

## Phase 5 — Mandate expressiveness  ☑

Driven by what the day-one demo and the negotiate family actually need — resist the
policy DSL (explicitly deferred; the writeup and the research both say start boring).

- [x] **Success criteria**: `Mandate.Success []Constraint` — machine-checkable
      conditions; `DirectiveDone` cross-checked against them (planner says done +
      criteria unmet → recorded discrepancy → StatusFailed, not silently trusted).
- [x] **Temporal rules**: per-capability quiet hours + rolling-window rate + per-capability
      count, as `Limits.PerCapability []CapabilityLimit`. Uses the clock the gateway
      already receives; per-capability action times live in `gateway.State`. (Per-COUNTERPARTY
      scoping deferred to Phase 8, which owns first-class counterparty state.)
- [x] **Deadline vs expiry**: `Mandate.Deadline` (objective due date) added, informational
      to the planner, distinct from `ExpiresAt` (authority cutoff); gateway never reads it.
- [x] Escalation rules: `Mandate.Escalation` — declared conditions (soft spend threshold,
      consecutive-failure run) that force `Pause` regardless of OnBoundary. Declared
      conditions, not a rule language. (Counterparty-dispute escalation → Phase 8.)

Decisions recorded while building (slice 1 — Success + Deadline):
- Success criteria reuse `Constraint` (not a new type): success is value-level
  authorization over the OUTCOME, the same vocabulary rules use over params. The
  value test moved onto `Constraint.Satisfies` (out of the gateway), so param
  matching and success-checking share one definition and cannot drift.
- The cross-check is OUTCOME verification, not authorization, so it lives in the
  loop's `DirectiveDone` path — the gateway stays pure and untouched. A criterion
  is met only by a fact that is present AND `FactVerified` (asserted/conflicted
  do not count): success is judged against what was CONFIRMED, extending Phase 4's
  asserted-vs-verified discipline. A "done" with unmet criteria records a
  discrepancy and ends `StatusFailed` — never `StatusDone`.
- Both fields are `omitzero`/`omitempty`, so every pre-Phase-5 signed mandate
  marshals to identical `SigningBytes` (existing signatures/ledger digests verify
  unchanged, pinned by the tamper suite). Rendering in `DefaultCompiler` is
  guarded on presence, keeping the byte-identical golden green.

Decisions recorded while building (slice 2 — Temporal + Escalation):
- Temporal ceilings live in `Limits.PerCapability` (scoped to one capability), and
  the gateway stays deterministic: quiet hours carry an explicit signed IANA
  timezone, while rate/count read state accumulated by the workflow. Lifetime
  per-capability counts are stored separately from rolling timestamps; timestamps
  are allocated only for rolling limits and pruned to the active window.
- Temporal violations are HARD denials (the planner reschedules — sleeps until the
  window opens — rather than a human being pestered off-hours). Escalation is the
  opposite tool: it forces `Pause` even under `OnBoundary = Reject`, because its
  whole purpose is human involvement. New gateway checks slot in at steps 6
  (temporal, within limits) and 7 (escalation, before the clean allow).
- Consecutive-failure escalation reads a run counter the loop maintains
  (`State.ConsecutiveFailures`): advanced on an executed failure, reset on a
  confirmed success. When reconciliation is present its real-world judgment wins:
  refuted/unknown advances the run even if the transport returned OK.
- Zero-value = pre-Phase-5 behavior throughout (a mandate with no temporal/escalation
  fields gets identical decisions and an unchanged step sequence, so in-flight tasks
  replay unchanged). Adopting this still requires an AppVersion bump per the
  standing determinism rule, since gateway evaluation and `gateway.State` shape changed.

Hardening audit (2026-08):
- [x] Validate policy before signing/verifying: reject negative or partial limits,
      duplicate capability/constraint clauses, invalid bounds, invalid weekdays,
      and missing/invalid quiet-hours timezones.
- [x] Re-check time immediately before every action and after approval waits; an
      approval can never carry execution past expiry or into disallowed hours.
- [x] Make temporary denials actionable with `Decision.RetryAt`; the default compiler
      exposes retry time plus the signed timezone, weekdays, and current local time.
- [x] Reject negative, fractional, non-finite, and out-of-range spend amounts; compare
      and tally without integer overflow. Non-spending actions do not re-trip a spend
      boundary merely because an earlier human-approved action crossed it.
- [x] Make `OneOf` safe for JSON arrays/objects and reject non-finite numeric facts.
- [x] Prove an application adapter can persist opaque supplemental SDK state alongside
      its own projections and reconstruct state losslessly. This preserves rate history,
      failure runs, and verified success facts across resume without application coupling.
- [x] Proving deployment workflow version bumped for the additional durable clock
      checkpoints.

**Exit** (met): the procurement-style mandate in the manifesto ("target $3.80, never
above $4.20, delivery within 30 days, ask before nonstandard terms") is expressible
without prose-only authority — spend cap + soft escalation threshold, success criteria,
deadline, and per-capability temporal windows, all under the signature.

---

## Phase 6 — Providers  ◐ (standard + email landed; browser/phone remain)

**Rule**: the capability is `phone.call`; the vendor is a binding. Every provider is its
own Go module under `providers/` (own go.mod, so the core keeps zero vendor deps and the
breakout stays clean — `git filter-repo` takes them along or not, either works).

A provider implements **two halves**:
1. **Execute** — `shadway.Channel` for its capability's action vocabulary. MUST honor
   `IdempotencyKey` for non-idempotent effects and forward `Authority.Prohibitions` into
   any autonomous sub-agent.
2. **Ingress** — translate its webhooks into `ExternalEvent`s with correlation keys
   (needs Phase 2).

Decisions recorded while building (2026-08-12):
- **The provider standard is normative**: `providers/README.md` (layout, naming, closed
  error vocabularies, idempotency floor, review checklist). Uniform surface =
  `provider.Descriptor` consumed via `provider.Bind(registry, desc)` — one line binds
  channel + vocabulary + reconciler + verification, so a root cannot forget the pieces
  that make a binding safe. `Descriptor.Name` must EQUAL the capability: recorded
  identity (the ingress dedupe namespace) survives a vendor swap by construction.
- **LLM→tool invocation is structurally fail-closed** (core SDK): capabilities declare
  `shadway.Vocabulary` (ActionSpec/ParamSpec — a closed ParamType set mapping 1:1 onto
  JSON Schema, so the same declaration later feeds planner tool definitions and the
  Phase-7 OpenAPI). The PROXY validates every proposal between routing and credential
  resolution: undeclared action / malformed param → recorded result (`unknown_action` /
  `invalid_params`, violations in Output, the no_grant precedent) with the resolver
  untouched. Placement rationale (do not re-litigate): the gateway judges AUTHORITY and
  runs pure in the workflow body (changing it = AppVersion bump for in-flight tasks);
  the binding judges MECHANISM inside the execute step (no bump, and a malformed
  proposal can never cause a credential read). Vocab-less bindings keep old behavior —
  transitional, pinned by test; backfill deck via `WithActions` at its lift.
- **Email shipped as `providers/email`** (capability-named, NOT vendor-named). The
  execution backend is Composio, adopted for exactly one reason — it fronts mailbox
  OAuth so shipping doesn't wait on Google's app security review — and confined to
  `internal/composio` behind a five-method mailbox seam (`internal/mail.Mailer`); the
  planned exit to direct Gmail/Graph swaps the seam's implementation with zero public
  changes. Gmail + Outlook toolkits both landed to force the seam neutral (scalar vs
  array recipients; thread- vs message-addressed replies; rich-poll vs id-only-push
  triggers with follow-up fetch). Because the backend has no idempotency keys, sends are
  store-backed two-phase (atomic intent claim before dispatch, promote after; recovery
  probes the sent folder and never auto-resends an unresolved key). This chooses a
  visible indeterminate outcome over a duplicate effect; a refuted attempt can become a
  new governed action. The `SendStore` table doubles as the app's ingress correlation
  source (thread_id → task_id). Reconciler bound under `VerifyReadAfterWrite`.
- **Application wiring is outside this repository**. Consumers back `SendStore`, expose
  their webhook edge (`Translate` → `RouteEvent`), and bind descriptors at their own
  composition root. The provider contract contains no application schema or adapter.

Checklist:
- [x] Provider standard (`providers/README.md`) + `shadway/provider` Descriptor/Bind +
      structural action validation (`shadway.Vocabulary` + proxy enforcement).
- [x] **`providers/email`** — both halves built and proven module-internally against an
      httptest fake backend: vocabulary `email.send` / `email.reply` /
      `email.read_thread`; ingress kind `email.received` correlated on
      `[thread_id, message_id]`, deduped on the redelivery-stable webhook-id;
      connect lifecycle (`BeginConnect` → hosted OAuth URL; `EnableInbound` →
      per-toolkit trigger upsert); compiling composition-root recipe in
      `example_test.go`.
- [x] Provider conformance test — `shadway/providertest.RunProvider`, spec-driven off
      the Descriptor (rejection fuzz per declared param, replay = exactly one backend
      dispatch per key, credential-leak walk, translator redelivery stability), itself
      negatively self-tested; the email provider passes it.
- [x] **`providers/browser`** per the standard (Steel-backed; store-claimed async runs;
      `run_status` is its declared Output and Descriptor.Name stays the vendor-neutral
      `browser` dedupe namespace; superseded `providers/browserbase` removed).
- [ ] **`providers/phone`** (capability `phone`) and **`providers/sms`** (capability
      `sms`, plus Notifier implementation) per the same standard.
- [ ] Standalone composition-root proof for the day-one demo.

**Exit**: `provider.Bind(registry, email.New(...).Descriptor())` +
`provider.Bind(registry, phone...)` at a composition root, both halves proven.

---

## Phase 7 — Control plane: `shadwayd`, the API, generated SDKs, dashboard  ☐

**The architecture (re-decided 2026-08-12 — contract-first)**:
- The Go module is the **runtime**, not the product surface. The canonical public
  product is `openapi/openapi.yaml`, a deliberately designed OpenAPI 3.1.2 contract.
  It is NEVER generated from Go handlers or runtime structs. Server interfaces/types
  are generated FROM it and conformance-tested against it, so implementation cannot
  accidentally become API.
- One canonical hosted service — working name `shadwayd` — is a standalone Shadway
  composition root. Applications consume it only through generated SDKs and public
  protocols; they do not share its packages, schema, or persistence.
- The public ontology is deliberately small: `Agent`, `Mandate`, `Capability`,
  `Approval`, `Event`, `Actor`, `Commitment`, and `Evidence`. A Mandate is the durable
  stateful work object — there is no top-level Run resource. DBOS workflows, leases,
  checkpoints, model invocations, context compiler internals, verification jobs, and
  ledger mechanics remain implementation details.
- REST/boring JSON for resources and commands, SSE for live mandate events, signed
  webhooks for durable integration. Configuration is CRUD; consequential state changes
  are commands (`pause`, `resume`, `cancel`, `approve`, `reject`). Authority changes
  create immutable mandate amendments, never patch history.
- **Generated SDK foundations**: feed the canonical contract to **Speakeasy** for Go,
  TypeScript, and Python transport, models, serialization, and basic resource clients.
  The shipped SDKs add a very small reviewed ergonomic layer: automatic idempotency,
  auto-pagination, typed event streaming, webhook verification, capability definition/
  runtime, native schema integration, and test helpers. Generated code guarantees
  consistency; SDK authors guarantee taste.
- **Source and publication boundary**: `shadwayhq/shadway` stays private and
  proprietary. It contains the authority/policy engine, durable execution runtime,
  context compiler, reconciliation and verification machinery, provider orchestration,
  and hosted-control-plane implementation. The public interface is open: the versioned
  OpenAPI contract and the official TypeScript, Python, and Go SDKs, including models,
  webhook verification, capability/worker client protocol, examples, and client-side
  CLI pieces. Public visibility never implies that hosted implementation machinery is
  part of the supported product surface.
- **Private incubation, deliberate publication**: every SDK repository begins private.
  Speakeasy owns the generated foundation; Shadway owns the package surface, ergonomic
  layer, documentation, examples, compatibility policy, and release quality. No SDK is
  made public merely because generation, compilation, or publishing succeeded.
- **The dashboard eats the public API**: it imports the published `@shadway/sdk` and may
  not call any endpoint absent from the OpenAPI spec. No private API. If the mandate
  page needs data the public model cannot express, improve the public resource/event
  first instead of exposing an internal mechanism. Auth differs only in token type
  (WorkOS session vs API key).

**DX constitution** (review every contract and SDK change against it):
1. One obvious way to perform every common operation; happy paths fit on one screen.
2. Safe production defaults; every consequential mutation is idempotent.
3. No infrastructure concept leaks unless a developer must reason about it.
4. TypeScript, Python, and Go express the same conceptual program idiomatically.
5. Every failure is actionable (`code`, `param`, `request_id`, docs, retryability).
6. Every resource is inspectable; every asynchronous change emits a typed event.
7. Anything an SDK does is explainable from request/event logs.
8. Test mode can reproduce time, counterparty, approval, and failure behavior.
9. The dashboard uses exactly the public SDK and semantics.
10. The public API describes the Shadway product model, never its implementation.

Decisions captured in the first contract slice:
- All objects use opaque prefixed IDs, UTC RFC 3339 timestamps, `object`, `livemode`,
  and bounded string metadata where applicable. Money is integer minor units plus a
  lowercase ISO 4217 currency — never floating point.
- Every mutation accepts `Idempotency-Key`; official SDKs generate one by default.
  Every response carries `Shadway-Request-Id`. `Shadway-Version` pins date-versioned
  API behavior independently from SDK SemVer.
- Pagination has one cursor envelope. Resource reads stay bounded: event history,
  commitments, and evidence are separate collections. `expand` is explicit and small.
- Events are a discriminated union. Their `sequence` is gap-free and monotonic within
  a mandate; webhook/SSE delivery is at-least-once, so event ID deduplication plus
  sequence-based gap recovery is part of the contract.
- Outbound webhooks are described with OpenAPI 3.1's `webhooks` object and carry the
  same Event schema as REST/SSE. Endpoint signing secrets are returned once; request
  bytes must be verified before parsing.
- Free-text mandate `constraints` guide goal reasoning but NEVER grant authority;
  deterministic limits live under `authority`. The distinction is explicit on-wire.

**Repository extraction gate (must precede code generation)**:
1. Commit a coherent Shadway-only tree; `git filter-repo` operates on history, not
   uncommitted files.
2. From a fresh clone, run
   `git filter-repo --path shadway/ --path-rename shadway/: --force` and push that
   history to the canonical `github.com/shadwayhq/shadway` repository.
3. In the extracted repository, require `make guard`, `make test`, and `make vet` on
   pull requests. The repository-local `Makefile` and CI cover the core plus every
   nested provider module independently.
4. Verify `rg` finds no application module/path references and `go list -deps` stays
   inside the dependency allowlists. Tag the first standalone runtime release.
5. Only then connect Speakeasy to the canonical repository's
   `openapi/openapi.yaml`. Generated SDK repositories consume the published contract;
   they are never generated from a directory inside another product repository.

Temporary repository-policy exception (2026-08-12): the canonical repository is
private on GitHub Free, so GitHub does not expose branch protection or required-status
rules. CI still runs on every push and pull request; enforcement is deferred until the
repository becomes public or the organization plan supports it.

**Official SDK public-release gate** (all apply independently to TypeScript, Python,
and Go):
1. The repository regenerates cleanly from the pinned public contract and generator
   version; generated and handwritten boundaries are obvious and overwrite-safe.
2. Build, formatting, lint, unit, generated-client, packaging, and supported-runtime
   matrix checks pass in a fresh clone and in CI.
3. Create/retrieve/list a mandate, follow ordered events, answer an approval, and verify
   a webhook read as the same conceptual program in all three languages while remaining
   idiomatic in each.
4. Automatic idempotency, pagination, retry, timeout, request-ID, error, SSE reconnect,
   and webhook-signature behavior has explicit contract tests, including failure paths.
5. The package exposes a small Shadway-owned ergonomic layer for mandate events and
   typed capability registration; generated transport types do not dictate the public
   developer experience.
6. The README opens with the Shadway value proposition, install command, a working
   quickstart, and Quickstart/API Reference/Examples/Changelog links. Generator
   attribution is present but never leads the product story.
7. Package metadata, semantic versioning, changelog, contributing guide, security
   policy, code of conduct, ownership, license, examples, and release automation are
   complete; secret and private-endpoint scans are clean.
8. A maintainer reviews the generated diff and the rendered docs. Publication is a
   conscious visibility change only after this checklist is recorded as passing.

Checklist:
- [x] Design the canonical OpenAPI 3.1.2 surface (`openapi/openapi.yaml`): public
      ontology, commands, immutable amendments, typed events, SSE, signed webhooks,
      pagination, errors, request/version/idempotency headers, examples, Speakeasy
      group/name hints. A Go contract test rejects unresolved refs, duplicate YAML keys,
      missing mutation idempotency, lifecycle PATCHes, event-union drift, and mechanism
      leaks.
- [x] Make the tree standalone-ready: repository-local Makefile/CI, self-
      contained docs and OpenAPI, generic dependency allowlists, and no parent-relative
      source or documentation requirements.
- [x] Extract and push the canonical Shadway repository, run its CI from repository
      root, and tag the first standalone runtime release. **Blocks all SDK generation.**
- [ ] Generate and inspect private Speakeasy Go/TS/Python clients. Lock operation names
      and schema shapes only after the happy paths look native; add generator lint to
      CI. Configure auto-pagination/retries in Speakeasy only after validating the
      emitted API rather than guessing generator extensions in the contract.
- [ ] Publish the versioned OpenAPI contract at a stable unauthenticated URL from the
      private canonical source, with an automated drift check. Choose and apply the
      public contract/SDK license before the first public release.
- [ ] Pass the official SDK public-release gate independently in TypeScript, Python,
      and Go; only then make each repository public and publish its package.
- [ ] Generate the Go server boundary from the contract and build `shadwayd` as a
      multi-tenant-ready Shadway service (organization → agents → mandates), API keys,
      idempotency store, request log, and the endpoints above. Add black-box contract
      tests; no handler-owned public structs.
- [ ] Event stream: SSE per mandate, projected from the ledger.
- [ ] Capability developer runtime: native Zod/Pydantic/Go typed registration, schema
      derivation, authenticated local execution, timeouts, retries, trace propagation,
      and result reporting behind the SDK. The transport protocol may expose mechanism
      to the SDK internals, never as new top-level product nouns.
- [ ] Official SDK ergonomics: automatic idempotency, auto-pagination, typed SSE,
      webhook verification, stable error subclasses, request IDs, and test helpers.
- [ ] `shadway dev` CLI: auth, local capability discovery/execution, event forwarding,
      mandate watch, request logs, approval commands, fixtures, simulated time,
      external events, and capability failures — no tunnel or queue setup.
- [ ] Dashboard v1 (mandate page answers: what's the objective / what's happening now /
      what happened / what's the authority / does a human need to do anything;
      approvals inbox) — built on `@shadway/sdk` exclusively.
- [ ] `docs/rest-api.mdx` + SDK docs regenerated from the spec.

**Exit**: an external developer can install an official SDK, define or select an agent,
give it typed capabilities, create a mandate against hosted `shadwayd`, watch ordered
events, and answer an approval in minutes — and Shadway's dashboard uses the same public
SDK and contract.

---

## Phase 8 — Deeper epistemics & relationship state (post-day-one)  ☑

Sequenced after real multi-week workloads exist to drive the design. Recorded here so
the intent isn't lost:

- [x] **Claims/evidence/verification**: assertions with provenance and status
      (`observed/asserted/verified/derived/stale/contradicted/unknown`), freshness TTLs,
      conflict-not-overwrite. Extends Phase 4's Observation schema.
- [x] **Param provenance (CaMeL's lesson)**: track whether an action's param values
      originated from untrusted channel output; stricter verdict/verification for
      tainted values → the research-grade prompt-injection answer.
- [x] **Counterparty** as first-class (person/org, channels, negotiation state) —
      ingress correlation (Phase 2) will already be storing the seeds of it.
- [x] **Commitment** as first-class with lifecycle (offered/conditional/discharged).
- [x] **Attenuated delegation**: `Authority` forwarded to sub-agents becomes a signed,
      attenuated grant (IBCT-style token chain) rather than a trusted struct.
- [x] Recovery semantics as policy: retry / reconcile / replan / escalate / abort as
      distinct, declarable responses.

Implementation and compatibility notes: [`PHASE8.md`](PHASE8.md).

---

## Phase 9 — Hosted execution and external beta  ◐

Phase 9 is the integration and release phase that replaces `shadwayd`'s
fail-closed execution and notification stubs with the real hosted composition
root, completes the public asynchronous API, and proves an official SDK against
the deployed service. Its normative plan and beta exit contract live in
[`PHASE9.md`](PHASE9.md).

- [ ] Operator-safe organization and first-key bootstrap; production key lifecycle.
- [ ] Encrypted provider connections, credential resolver, and durable grants.
- [~] Bind managed email, phone, browser, and SMS providers in `shadwayd` (email, phone,
      browser bound; SMS remains).
- [ ] Provider webhook ingress, approval persistence/delivery, and decision wakeups.
- [ ] Complete documented lifecycle, approval, evidence, commitment, and SSE routes.
- [ ] TypeScript SDK quickstart against a hosted GCP staging environment.
- [ ] Day-one acceptance, crash/deploy recovery, tenant isolation, and restore proof.

**Exit**: an external application completes the day-one scenario using only an
official SDK and a Shadway API key.

---

## The day-one acceptance test

One mandate, run end-to-end against `shadwayd` through an official SDK:

> Objective: get quotes from two suppliers and accept the cheaper one under $X.
> 1. `email.send` to two addresses (Gmail provider) — gateway-allowed, ledger-recorded.
> 2. `DirectiveAwait` — task parks (durably, survives a deploy mid-wait).
> 3. Reply arrives → Pub/Sub webhook → ingress correlates thread → task wakes with the
>    event in context.
> 4. `phone.call` to the silent supplier (Retell provider).
> 5. An accept-offer over the cap → gateway `Pause` → approval notification → human
>    approves → the specific action executes.
> 6. Success criteria met → `DirectiveDone`; the mandate page / ledger replays the whole
>    story; the billing meter shows active minutes, not wall-clock days.

Phases required: 1 (safety), 2 (step 3), 4 (step 1's send verification), 5 (the cap +
criteria), 6 (gmail + retell), 3 (context stays sane across the waits). Phase 7 turns the
demo into the product.

---

## Research references (2026-08 sweep)

Validation and the two adopted improvements come from:

- Confused-deputy failures / ScopeGate — https://arxiv.org/html/2606.28679 (our gateway
  ≈ their prescribed PDP/PEP; source of Phase 1).
- PAuth task-scoped authorization — https://arxiv.org/pdf/2603.17170 (value-level
  constraints; Phase 1.2).
- CaMeL, prompt-injection by design — https://arxiv.org/pdf/2503.18813 (param
  provenance; Phase 8).
- IBCT capability token chains — attenuated delegation (Phase 8).
- DBOS vs Temporal 2026 — https://tiarebalbi.com/en/blog/dbos-vs-temporal-postgres-durable-execution
  (stack validated; no action).
- Long-horizon memory: structured state over transcripts —
  https://arxiv.org/pdf/2606.06090 (MAGE), StructAgent et al. (Phase 3's basis).
