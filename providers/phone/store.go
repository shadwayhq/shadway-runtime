package phone

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound is returned by [CallStore.GetCall] and [CallStore.GetCallByProviderID]
// when no record matches. It is the normal first-attempt outcome for GetCall,
// not a failure.
var ErrNotFound = errors.New("phone: call record not found")

// CallRecord statuses. The two-phase discipline: a record exists BEFORE the
// vendor is asked to place the call (CallAttempting), and is promoted once the
// call id or a definitive rejection is in hand. Unlike a provider with a native
// idempotency key, Retell has none, so an attempting record is NEVER
// re-dispatched — a replay of one is effect-unknown and reconciled, never
// re-dialed.
const (
	CallAttempting = "attempting"
	CallRegistered = "registered"
	CallRejected   = "rejected"
)

// CallStore is the app-backed persistence port for call records. The app
// implements it over a table it also indexes by provider_call_id (for the
// get_call ownership check and inbound-event correlation). All methods run
// inside the durable loop's execute step, so implementations should share a
// database with the app's other stores — a failure here fails the step, the
// correct fate-sharing.
type CallStore interface {
	// GetCall returns the record for the operation id, or [ErrNotFound].
	GetCall(ctx context.Context, operationID string) (CallRecord, error)
	// ClaimCall atomically inserts rec when its OperationID is absent. It returns
	// (rec, true, nil) to the one caller that acquired the right to place the
	// call, or (the existing record, false, nil) to every competing caller. A
	// GetCall-then-PutCall is not an acceptable implementation: two processes
	// could both observe absence and both place the call.
	ClaimCall(ctx context.Context, rec CallRecord) (current CallRecord, claimed bool, err error)
	// PutCall upserts the record by its OperationID. Implementations MUST keep the
	// call status monotonic, so a late webhook cannot regress a promoted record.
	PutCall(ctx context.Context, rec CallRecord) error
	// GetCallByProviderID returns the record whose ProviderCallID matches, or
	// [ErrNotFound]. It backs phone.get_call's ownership check: the API key is
	// account-wide, so a call id must be proven to belong to the calling task
	// before any vendor read.
	GetCallByProviderID(ctx context.Context, providerCallID string) (CallRecord, error)
}

// DispatchAuthorizer checks current destination permissions immediately before
// a newly claimed call is placed. Recorded calls replay without reauthorization.
type DispatchAuthorizer interface {
	AuthorizePhoneDispatch(context.Context, string, string) (bool, error)
}

// CallPolicy is how the workspace says its calls work, resolved for one
// placement: whether it may be placed now (calling hours in the callee's time
// zone), and the voice, recording setting and company name the agent uses.
type CallPolicy struct {
	// Open is false outside calling hours; OpensAt is the next time a call to
	// this number may be placed.
	Open    bool
	OpensAt time.Time
	// VoiceID overrides the agent's voice for this call. Empty keeps it.
	VoiceID string
	// RecordCalls tells the agent to ask to record; false means it never asks
	// and nothing is kept.
	RecordCalls bool
	// Company is who the agent says it is calling for.
	Company string
}

// CallPolicySource resolves the workspace's call policy immediately before a
// newly claimed call is placed. A store without it places every call, any
// time, in the agent's own voice.
type CallPolicySource interface {
	CallPolicy(ctx context.Context, taskID, toNumber string, now time.Time) (CallPolicy, error)
}
