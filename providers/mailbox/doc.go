// Package mailbox is the Shadway provider for the "mailbox" capability: sending,
// replying, and reading mail on a user's connected mailbox, and waking parked
// tasks when replies arrive. It is built to the provider standard
// (providers/README.md) and consumed in one line at a composition root:
//
//	p, err := mailbox.New(mailbox.Config{...})
//	err = provider.Bind(registry, p.Descriptor())
//
// See Example for the full wiring recipe, including the webhook edge and the
// account-connection lifecycle.
//
// # The two halves
//
// Execute: a [shadway.Channel] for the declared vocabulary [Actions] —
// mailbox.send, mailbox.reply, mailbox.read_thread. Shape validation is the
// proxy's (from the bound vocabulary) and authorization is the gateway's;
// the channel is faithful execution only.
//
// Ingress: a provider.Translator turning the backend's signed webhook
// deliveries into ingress.RawEvents of kind "mailbox.received" (declared in
// [Events]), with correlation keys [thread_id, message_id]. The webhook-id
// header — stable across the vendor's redeliveries — is the ProviderEventID
// the router dedupes on. Configured by Config.WebhookSecret; without one the
// provider is execute-only.
//
// # The vendor, and its planned exit
//
// The public surface is vendor-free. The current execution backend is
// Composio (a managed tool-execution API), adopted for exactly one reason:
// it fronts the mailbox OAuth so shipping does not wait on Google's app
// security review. It is confined to internal/composio — Go's internal
// visibility guarantees no consumer can depend on it — behind a five-method
// mailbox seam (internal/mail.Mailer) that a direct Gmail/Microsoft Graph
// implementation satisfies identically. The exit is planned, not
// hypothetical; two costs of the interim backend are documented below
// (idempotency, inbound latency) and both disappear with it.
//
// # Output contract
//
// send/reply: {message_id, thread_id, to, subject*} (*send only) — thread_id
// is the correlation key the app persists (task ↔ conversation) for inbound
// routing. read_thread: {thread_id, messages: [{message_id, from, to,
// subject, body_text, sent_at}], truncated}, oldest first within a bounded
// newest-message window. Proof URIs are
// mailbox://message/{id} and mailbox://thread/{id}. Result.Err codes are the
// closed set [ErrCodeSendRejected], [ErrCodeSendIndeterminate],
// [ErrCodeReadFailed].
//
// Resource bounds are contractual: authored message bodies are at most 64
// KiB; backend responses at most 8 MiB; thread results retain the newest 100
// messages with at most 64 KiB of body text each and disclose truncation.
//
// # Idempotency
//
// The backend offers no idempotency key, so sends are store-backed and
// two-phase through the app-implemented [SendStore]: one caller atomically
// claims an idempotency key and writes an intent BEFORE dispatch, then promotes
// it to "sent" or "rejected" afterward. Replays return a completed outcome
// without dispatching. An unpromoted intent is probed in the mailbox's sent
// folder and adopted when found; absence or a failed probe remains
// indeterminate and NEVER causes the same key to dispatch again. This is
// intentionally at-most-once: after a crash before dispatch, the planner may
// need to authorize a new logical attempt once reconciliation refutes the old
// one. Preferring a visible unknown to an invisible duplicate is the only safe
// floor when the backend has no idempotency primitive. Direct mailbox APIs
// remove that availability tradeoff at the planned vendor exit.
//
// # Reconciliation
//
// The Descriptor binds a [shadway.Reconciler] under VerifyReadAfterWrite:
// ambiguous outcomes (timeouts, 5xx — surfaced as [ErrCodeSendIndeterminate]
// with Indeterminate=true) AND clean successes are checked against the
// mailbox itself. A send with a captured message id is read back by that id
// (Gmail: when labels come back, SENT must be among them), which is consistent the
// moment the send returns: in sent mail → confirmed; a failed read → unknown,
// never refuted. A send with no id (its response was lost), or on a toolkit
// that cannot answer by id, falls back to a sent-mail search: found →
// confirmed (and the send record is promoted); absent inside the
// search-visibility window → unknown; absent after it → refuted. The
// transport's word is never the last word.
//
// # Authority
//
// This provider drives no autonomous sub-agent: every action is one bounded
// API call, fully visible to the gateway. Execution.Authority's forwarding
// obligation is therefore vacuous — Prohibitions have no sub-agent to bind
// and MaxSpendMinor no spend to bound. Stated so reviewers know it was
// considered, not missed.
//
// # Inbound latency (interim backend)
//
// Gmail's new-message trigger is a poll (~1 minute); Outlook's is a
// realtime push that delivers only a message id, which the translator
// completes with an idempotent follow-up fetch. Both normalize to the same
// event payload. The polling latency is acceptable for day-scale mandates
// and is the second cost that disappears at the vendor exit.
package mailbox
