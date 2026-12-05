package admission

import "time"

// RateOutcome is the result of evaluating a rate rule against its stored arrival
// time. It is what the storage layer needs to finish a rate decision: whether to
// admit, the arrival time to store back on an admit, and when to retry on a
// defer.
type RateOutcome struct {
	Admitted bool
	// NewTAT is the arrival time to persist, valid only when Admitted.
	NewTAT time.Time
	// RetryAt is when the same arrival would conform, valid only when not
	// Admitted. The stored arrival time is left unchanged, so a defer costs
	// nothing.
	RetryAt time.Time
}

// EvaluateRate is the pure rate decision the storage layer calls while it holds
// the (rule, scope) row lock. It keeps the GCRA arithmetic in this package, where
// burst has one rigorous meaning, and leaves only the lock-read-write orchestration
// to storage. tat is the stored theoretical arrival time; a zero tat is an empty
// bucket. rate.Rate must be positive: a rate of zero is "allow none", a Deny the
// caller forms before ever consulting the rate state.
func EvaluateRate(rate CompiledRate, cost int64, now, tat time.Time) RateOutcome {
	res := newGCRA(rate).admit(cost, now, tat)
	return RateOutcome{Admitted: res.ok, NewTAT: res.newTAT, RetryAt: res.retryAt}
}

// LeaseClass is how long a capacity lease is held, which tracks actual occupancy
// of the scarce resource rather than effect bookkeeping.
type LeaseClass int

const (
	// LeaseRequest is held only across a single provider transport call: acquired
	// immediately before the call, released immediately after it returns, so a
	// bookkeeping tail (a failed usage record leaving an intent executed) never
	// pins a provider slot.
	LeaseRequest LeaseClass = iota + 1

	// LeaseSession spans a durable session: a browser session, a phone call. It is
	// released when the session genuinely settles.
	LeaseSession

	// LeaseWorkflow follows an operation or workflow lifecycle.
	LeaseWorkflow
)

// String renders a lease class as the value stored in the class column.
func (c LeaseClass) String() string {
	switch c {
	case LeaseRequest:
		return "request"
	case LeaseSession:
		return "session"
	case LeaseWorkflow:
		return "workflow"
	default:
		return "unset"
	}
}

// ParseLeaseClass maps a stored class string back to its class, returning zero
// (an invalid class) for an unknown value. It is the inverse of String.
func ParseLeaseClass(s string) LeaseClass {
	switch s {
	case "request":
		return LeaseRequest
	case "session":
		return LeaseSession
	case "workflow":
		return LeaseWorkflow
	default:
		return 0
	}
}

// Lease is a granted capacity slot. The id releases it; expiry is the TTL the
// reaper backstops a dead holder with.
type Lease struct {
	ID        string
	Rule      string
	Scope     Scope
	Holder    string
	Class     LeaseClass
	ExpiresAt time.Time
}

// Wait is the parked state of a deferred operation. It stores no verdict, only
// what is needed to wake and re-admit the same operation, because a Defer must
// stay re-evaluable and only Allow and Deny are durable.
type Wait struct {
	OperationID string
	WorkflowID  string
	OrgID       string
	Mode        string
	Rule        string
	Scope       Scope
	Resource    string
	RetryAt     time.Time
}

// Waiter names one parked operation and the workflow to wake. A freed resource
// looks up the waiters on its scope and signals each; the timeout is the durable
// fallback.
type Waiter struct {
	OperationID string
	WorkflowID  string
}
