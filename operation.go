package shadway

// ExecutionMode declares how a channel realizes an action: inline, as a single
// call that returns the final [Result], or as a durable operation that the
// runtime drives to completion after the call returns. An empty mode is the
// legacy inline default, so existing vocabularies keep their meaning unchanged.
type ExecutionMode string

const (
	// ExecutionInline is the default: Execute returns the action's final
	// outcome. Every atomic effect (email.send, calendar.create) is inline.
	ExecutionInline ExecutionMode = ""
	// ExecutionOperation marks an action whose Execute merely places a durable
	// operation and returns immediately. The [Result] carries an
	// [OperationPlacement], not a terminal outcome; the runtime leases the
	// operation, drives its effects under live authority, and wakes the parent
	// only when the operation reaches a state the parent can act on.
	ExecutionOperation ExecutionMode = "operation"
)

// OperationPlacement is a channel's receipt for a durable operation it just
// started. It says "authorized and running", never "done": OK on the enclosing
// [Result] means the placement itself succeeded, and the operation's real
// outcome arrives later as a wake carrying a terminal status. The parent planner
// treats a placement as an open commitment to wait on, not a completed action.
type OperationPlacement struct {
	// ID is the operation's public identifier ("op_..."), stable for the life of
	// the operation and the key the parent waits and reports on.
	ID string `json:"id"`
	// Kind names the operation's driver ("browser.run", "phone.call"). It tells
	// the parent what kind of process it opened without leaking runtime mechanism.
	Kind string `json:"kind"`
	// Status is the operation's status at placement time. It is usually "queued"
	// or "running". It is a snapshot, not a promise. The real status lives with
	// the runtime and reaches the parent through wakes.
	Status string `json:"status"`
}
