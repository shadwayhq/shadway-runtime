// Package email is the Shadway provider for the "email" capability: sending
// outbound mail through Resend, reading a message's delivery disposition, and
// waking parked tasks on delivery events. It is built to the provider standard
// (providers/README.md) and consumed in one line at a composition root:
//
//	p, err := email.New(email.Config{...})
//	err = provider.Bind(registry, p.Descriptor())
//
// See Example for the full wiring recipe, including the webhook edge and the
// sender-provisioning lifecycle.
//
// # The two halves
//
// Execute: a [shadway.Channel] for the declared vocabulary [Actions] —
// email.send and email.get_delivery. Shape validation is the proxy's (from the
// bound vocabulary) and authorization is the gateway's; the channel is faithful
// execution only. There is deliberately no "from" parameter: the sending
// identity comes from the task's credential (a packed [Sender]), never from
// model-authored input.
//
// Ingress: a provider.Translator turning Resend's Svix-signed webhook
// deliveries into ingress.RawEvents of kind email.delivered / email.bounced /
// email.complained / email.failed / email.suppressed (declared in [Events]),
// each correlated by "message:<resend id>". The svix-id header — stable across
// Resend's redeliveries — is the ProviderEventID the router dedupes on.
// Configured by Config.WebhookSecret; without one the provider is execute-only.
//
// # The vendor
//
// The public surface is vendor-free. Resend is confined to internal/resend —
// Go's internal visibility guarantees no consumer can depend on it — behind a
// hand-written stdlib client (no vendor SDK, so nothing to unwind if the mail
// backend is ever swapped). This module's go.mod promises core-SDK + stdlib
// only.
//
// # Idempotency
//
// Sends are store-backed and two-phase through the app-implemented [SendStore],
// AND forward the loop's idempotency key to Resend as its Idempotency-Key
// header. Within Resend's 24-hour key-retention window a same-key, same-payload
// replay is deduped by Resend to one send, so a crash-replay re-POST adopts the
// original outcome rather than duplicating. The store persists the COMPLETE
// canonical request plus its SHA-256 hash so a replay's payload can be proven
// byte-identical before the key is reused; a mismatch is a definitive
// integrity rejection, never a second send. Beyond the retention window an
// unpromoted record is effect-unknown and never re-dispatched — a visible
// unknown, reconciled, is preferred to an invisible duplicate.
//
// # The RFC Message-ID enrichment lifecycle
//
// Resend's send response carries ONLY its own message id, not the RFC 5322
// Message-ID a reply will quote in In-Reply-To. The Message-ID is resolved
// afterward — via GET /emails/{id} on the send path, and again on reconcile or
// when the email.sent webhook arrives. A record that is sent but still missing
// its RFC id is enrich-only: it is filled when available and NEVER a reason to
// re-POST. All Message-IDs are stored canonicalized (brackets stripped, domain
// lower-cased) so the value Resend reports and the value a reply carries compare
// identically — the basis of the cross-provider reply bridge.
//
// # get_delivery ownership
//
// The platform Resend key is shared across tenants, so email.get_delivery first
// proves the caller sent the message it names: [SendStore.GetSendByMessageID]
// must return a record whose task and sender ref match the current execution
// before any Resend read. An unknown or foreign id fails as read_failed with no
// provider call.
//
// # Output contract
//
// send: {message_id, rfc_message_id, from, to, subject} — message_id is
// Resend's id (the delivery-event correlation key and the get_delivery handle);
// rfc_message_id is the bridge a reply carries, "" until enrichment resolves it.
// get_delivery: {message_id, status} where status is the exhaustive
// normalization sent | delivered | delayed | bounced | complained | failed |
// suppressed (opens and clicks normalize to delivered). Proof URIs are
// email://message/{resend id}. Result.Err codes are the closed set
// [ErrCodeSendRejected], [ErrCodeRateLimited], [ErrCodeSendIndeterminate],
// [ErrCodeReadFailed].
//
// # Reconciliation
//
// The Descriptor binds a [shadway.Reconciler] under VerifyReadAfterWrite.
// Reconciliation answers a narrow question — "did Resend ACCEPT this send?" —
// not "was it delivered": a promoted record (its id captured) is confirmed;
// a definitively rejected one is refuted; an attempting record with no captured
// id is unknown (Resend offers no lookup by idempotency key). Delivery
// disposition is email.get_delivery plus ingress events, never reconciliation.
//
// # Authority
//
// This provider drives no autonomous sub-agent: every action is one bounded API
// call, fully visible to the gateway. Execution.Authority's forwarding
// obligation is therefore vacuous — stated so reviewers know it was considered,
// not missed.
package email
