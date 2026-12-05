package email

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound is returned by [SendStore.GetSend] and [SendStore.GetSendByMessageID]
// when no record matches. It is the normal first-attempt outcome for GetSend,
// not a failure.
var ErrNotFound = errors.New("email: send record not found")

// SendRecord statuses. The two-phase discipline: a record exists BEFORE Resend
// is asked to send (SendAttempting), and is promoted once the id or a
// definitive rejection is in hand. Unlike the mailbox provider, Resend offers a
// native idempotency key, so an unpromoted record within the key's retention
// window is safe to re-POST (Resend dedupes); beyond the window it is
// effect-unknown and never re-dispatched.
const (
	SendAttempting = "attempting"
	SendSent       = "sent"
	SendRejected   = "rejected"
)

// SendRecord is the durable intent-and-outcome row for one send, keyed by the
// loop's idempotency key. It persists the COMPLETE canonical request so a
// replay reconstructs a byte-identical payload (Resend's idempotency key
// dedupes only when the payload matches), plus the outcome and the identifiers
// the app's ingress Correlator and the get_delivery ownership check need.
type SendRecord struct {
	// IdempotencyKey is the loop's key, verbatim ("exec:{task}:{wake}:{idx}") —
	// also the value forwarded to Resend as its Idempotency-Key header.
	IdempotencyKey string
	// TaskID is derived from the key so the app can query records per task and
	// the get_delivery ownership check can confirm the caller sent the message.
	TaskID string
	// Ref is the packed sender identity the attempt used (see [PackSender]).
	// Identity only — never the API key.
	Ref string
	// Status is SendAttempting, SendSent, or SendRejected.
	Status string
	// ErrorCode is the stable Result.Err captured with SendRejected, so a replay
	// returns the original outcome instead of turning one logical attempt into a
	// fresh send.
	ErrorCode string

	// The complete canonical request. Replay MUST reproduce these bytes exactly.
	From    string
	To      []string
	CC      []string
	BCC     []string
	ReplyTo string
	Subject string
	Body    string
	HTML    bool
	// RequestHash is the SHA-256 of the canonical payload (see requestHash). A
	// replay whose payload hashes differently is a wiring bug, not a resend.
	RequestHash string

	// MessageID is Resend's id, set on promotion to SendSent.
	MessageID string
	// RFCMessageID is the canonical RFC 5322 Message-ID, filled by enrichment
	// after the send (the POST response carries only the Resend id). Empty on a
	// freshly-sent record; such a record is enrich-only, never re-POSTed.
	RFCMessageID string

	// AttemptedAt anchors the idempotency-key retention window and the probe.
	AttemptedAt time.Time
}

// SendStore is the app-backed persistence port for send records. The app
// implements it over a table it also indexes by provider_message_id (for
// delivery-event correlation and the get_delivery ownership check) and by
// rfc_message_id (for the cross-provider reply bridge). All methods run inside
// the durable loop's execute step, so implementations should share a database
// with the app's other stores — a failure here fails the step, the correct
// fate-sharing.
type SendStore interface {
	// GetSend returns the record for the key, or [ErrNotFound].
	GetSend(ctx context.Context, idempotencyKey string) (SendRecord, error)
	// ClaimSend atomically inserts rec when its IdempotencyKey is absent. It
	// returns (rec, true, nil) to the one caller that acquired the right to
	// dispatch, or (the existing record, false, nil) to every competing caller.
	// A GetSend-then-PutSend is not an acceptable implementation: two processes
	// could both observe absence and both dispatch.
	ClaimSend(ctx context.Context, rec SendRecord) (current SendRecord, claimed bool, err error)
	// PutSend upserts the record by its IdempotencyKey.
	PutSend(ctx context.Context, rec SendRecord) error
	// GetSendByMessageID returns the record whose MessageID (Resend id) matches,
	// or [ErrNotFound]. It backs email.get_delivery's ownership check: the
	// platform key is shared across tenants, so a message id must be proven to
	// belong to the calling task before any Resend read.
	GetSendByMessageID(ctx context.Context, messageID string) (SendRecord, error)
}

// DispatchAuthorizer is the optional hosted-service gate over the final wire
// recipients. Implementations must read current permissions on every dispatch.
type DispatchAuthorizer interface {
	AuthorizeEmailDispatch(context.Context, string, []string, []string, []string) (bool, error)
}
