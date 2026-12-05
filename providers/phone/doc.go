// Package phone is the Shadway provider for the "phone" capability: placing
// outbound voice calls through Retell, reading a call's status, and waking
// parked tasks on call lifecycle events. It is built to the provider standard
// (providers/README.md) and consumed in one line at a composition root:
//
//	p, err := phone.New(phone.Config{...})
//	err = provider.Bind(registry, p.Descriptor())
//
// See Example for the full wiring recipe, including the webhook edge and the
// number/agent lifecycle helpers.
//
// # The two halves
//
// Execute: a [shadway.Channel] for the declared vocabulary [Actions] —
// phone.call and phone.get_call. Shape validation is the proxy's (from the bound
// vocabulary) and authorization is the gateway's; the channel is faithful
// execution only. There is deliberately no "from" parameter: the calling number
// comes from the task's credential (a packed [Number]), never from
// model-authored input.
//
// Ingress: a provider.Translator turning Retell's signed call-event webhook
// deliveries into ingress.RawEvents of kind phone.call_started / phone.call_ended
// / phone.call_analyzed (declared in [Events]), each correlated by "call:<id>",
// "operation:<id>", and "number:<e164>". Retell carries no delivery id, so the
// derived "<call_id>:<event>" pair is the ProviderEventID the router dedupes on.
// The synchronous inbound-call decision hook is NOT a translator event — no call
// object exists when it fires — and is handled at the control plane.
//
// # The vendor
//
// The public surface is vendor-free. Retell is confined to internal/retell —
// Go's internal visibility guarantees no consumer can depend on it — behind a
// hand-written stdlib client (no vendor SDK, so nothing to unwind if the calling
// backend is ever swapped). This module's go.mod promises core-SDK + stdlib
// only.
//
// # Idempotency: the strict no-redial rule
//
// Retell offers NO idempotency key, so the store's two-phase claim is the only
// thing between a crash-replay and a duplicate call. The discipline is strict:
// claim the record, POST create-phone-call EXACTLY ONCE, and on any ambiguous
// outcome (timeout, 5xx, or a replay of an unconfirmed attempt) settle
// indeterminate and NEVER POST again for that operation id. Shadway's operation
// id is written into the call's metadata, so an ambiguous placement can be
// adopted from a webhook that echoes it — the recovery path never depends on a
// vendor list-by-metadata query. A definitive 4xx is a recorded rejection that
// replays; only a captured call id promotes a record to placed.
//
// # get_call ownership
//
// The Retell key is account-wide, so phone.get_call first proves the caller
// placed the call it names: [CallStore.GetCallByProviderID] must return a record
// whose task and number ref match the current execution before any Retell read.
// An unknown or foreign id fails as read_failed with no provider call.
//
// # Output contract
//
// call: {call_id, status} — status is always "registered" on a successful
// placement, so a replay returns an identical result regardless of the call's
// later lifecycle (that is what get_call is for). get_call: {call_id, status,
// summary?} where status is the exhaustive normalization registered | ongoing |
// ended | not_connected | error. Proof URIs are phone://call/{id}. Result.Err
// codes are the closed set [ErrCodeInvalidNumber], [ErrCodeNumberUnassigned],
// [ErrCodeCallRejected], [ErrCodeCallIndeterminate], [ErrCodeProviderUnavailable],
// [ErrCodeReadFailed].
//
// # Reconciliation
//
// The Descriptor binds a [shadway.Reconciler] under VerifyReadAfterWrite.
// Reconciliation answers "did Retell PLACE this call?": a promoted record (its
// id captured) is confirmed; a definitively rejected one is refuted; an
// attempting record with no captured id is unknown (Retell offers no lookup we
// depend on). Disposition is phone.get_call plus ingress events, never
// reconciliation.
//
// # Authority
//
// A voice call IS an autonomous sub-agent: one Execute is an entire opaque
// session the gateway cannot see inside. The channel therefore forwards the
// mandate's Authority — its prohibitions and spend ceiling — into the call's
// compiled context (dynamic variables), so the user's "never" list binds the
// voice agent. This is defense-in-depth, not a hard gateway guarantee, so the
// deployment's voice agent must carry NO ungoverned consequential tools: speak,
// listen, hang up, and DTMF only. Consequential effects (transfer, scheduling,
// CRM writes) belong to Shadway-governed actions, never to tools inside the
// voice agent.
//
// # Governed in-call actions
//
// The one governed path out of a live call is the pair of dispatch tools the
// voice agent carries: shadway_action (take an action) and shadway_request_input
// (ask the principal for a value). Both are function tools that call back into
// Shadway; neither does anything itself. A tool call is a proposal, not an
// effect. Three invariants make that safe:
//
// Dialogue is untrusted. The arguments the voice agent sends are model-authored
// from a conversation with an outside counterparty, so they enter the same
// compiler every other action uses (ActionResolver) with an untrusted integrity
// baseline and a live-dialogue provenance source. The full chain then runs for
// the real action name: manifest bounds check (a pre-authorization ceiling on
// which tools this call may even attempt), compile, gateway.Evaluate, and
// requirements, before the executor dispatches anything. Nothing the counterparty
// says can name a tool outside the manifest, widen the mandate's authority, or
// forge a parameter's provenance. A hallucinated action or an out-of-bounds tool
// is a say-able refusal, not an effect.
//
// Results are egress. A result that flows back into the call crosses to the
// counterparty, so it is not returned raw. It passes the declassification gate,
// which releases only the minimum authorized fact — the whole result when it is
// already counterparty-readable, otherwise a deterministic projection or a
// bounded private derivation answering the action's declared question — and
// blocks everything else. Restricted data (a password, a full card number) is
// never spoken; the protected-alias broker handles the narrow cases where a
// projection like a last-four may be voiced.
//
// Input is sealed. shadway_request_input opens a non-parking need the app
// answers out of band. The answered value is sealed on arrival, delivered once
// through the same egress discipline to the resuming action, and never voiced
// back, logged, or exposed to the model. A call that disconnects before the
// answer arrives consumes nothing.
//
// Child work settles cleanly. When an in-call action places a child operation,
// the call may end while that child is still running; the operation stays live
// in a waiting-children phase and settles when the last child resolves. A
// canceled call cascades cancellation to its children.
package phone
