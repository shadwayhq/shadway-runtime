package mailbox

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound is returned by [SendStore.GetSend] when no record exists for
// the key. It is the normal first-attempt outcome, not a failure.
var ErrNotFound = errors.New("mailbox: send record not found")

// SendRecord statuses. The two-phase discipline: a record exists BEFORE the
// backend is asked to send (SendAttempting), and is promoted once the receipt
// or a definitive rejection is in hand. The gap is exactly the crash window
// the recovery probe exists for; an unpromoted key is never dispatched again.
const (
	SendAttempting = "attempting"
	SendSent       = "sent"
	SendRejected   = "rejected"
)

// SendRecord is the durable intent-and-outcome row for one non-idempotent
// send or reply, keyed by the loop's idempotency key. It serves three
// masters at once:
//
//   - idempotency: a replayed Execute finds the record and returns the
//     recorded outcome instead of dispatching again;
//   - crash recovery: a record still SendAttempting means a previous attempt
//     died mid-send — the channel probes the mailbox but never auto-resends;
//   - correlation: ThreadID → TaskID is exactly the lookup the app's ingress
//     Correlator needs, so the table backing this store doubles as the
//     correlation source for inbound replies (index thread_id).
type SendRecord struct {
	// IdempotencyKey is the loop's key, verbatim ("exec:{task}:{wake}:{idx}").
	IdempotencyKey string
	// TaskID is derived from the key so the app can query records per task
	// (and correlate threads to tasks) without parsing keys itself.
	TaskID string
	// Ref is the packed account identity the attempt used (see [PackRef]).
	// Identity only — never secret material.
	Ref string
	// Action is the action name ("mailbox.send" | "mailbox.reply").
	Action string
	// Status is SendAttempting, SendSent, or SendRejected.
	Status string
	// ErrorCode is the stable Result.Err captured with SendRejected. Persisting
	// definitive failures makes replay return the original outcome rather than
	// silently turning the same logical attempt into a fresh send.
	ErrorCode string
	// MessageID and ThreadID are the receipt, set when Status is SendSent.
	// ThreadID is set earlier for replies (known at attempt time).
	MessageID string
	ThreadID  string
	// To and Subject are the recovery probe's inputs, captured at attempt
	// time. To holds every recipient; the probe uses the first.
	To      []string
	Subject string
	// AttemptedAt anchors the probe's time window.
	AttemptedAt time.Time
}

// SendStore is the app-backed persistence port for send records. The app
// implements it over a table it also indexes by thread_id for its ingress
// Correlator (see [SendRecord]). All methods are called inside the durable
// loop's execute step, so implementations should share a database with the
// app's other stores — a failure here fails the step, which is the correct
// fate-sharing.
type SendStore interface {
	// GetSend returns the record for the key, or [ErrNotFound].
	GetSend(ctx context.Context, idempotencyKey string) (SendRecord, error)
	// ClaimSend atomically inserts rec when its IdempotencyKey is absent. It
	// returns (rec, true, nil) to the one caller that acquired the right to
	// dispatch, or (the existing record, false, nil) to every competing caller.
	// A GetSend followed by PutSend is not an acceptable implementation: two
	// processes can both observe absence and both perform the external effect.
	ClaimSend(ctx context.Context, rec SendRecord) (current SendRecord, claimed bool, err error)
	// PutSend upserts the record by its IdempotencyKey.
	PutSend(ctx context.Context, rec SendRecord) error
}

// DispatchAuthorizer is the optional hosted-service gate over the final wire
// recipients. Implementations must read current permissions on every dispatch.
type DispatchAuthorizer interface {
	AuthorizeEmailDispatch(context.Context, string, []string, []string, []string) (bool, error)
}
