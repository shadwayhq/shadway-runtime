package phone

import "time"

// Call is the vendor-neutral view of a call the get_call read returns: its id,
// normalized transport status, and — once ended — the voice agent's summary.
type Call struct {
	ID             string
	Status         string
	Summary        string
	StartTimestamp *int64
	EndTimestamp   *int64
	DurationMs     *int64
	// ProviderCostCents is Retell's combined call cost in exact decimal cents.
	// Nil means the final cost is not yet available.
	ProviderCostCents *string
	// EvidenceRef is the durable proof pointer for the call (a recording or
	// transcript handle behind Proof), never the transcript bytes themselves.
	EvidenceRef string
}

// CallRecord is the provider's durable intent-and-outcome row for one outbound
// call, keyed by the loop's operation id. It carries only what the strict
// no-redial discipline needs: the two-phase status, the vendor call id once
// known, and the fields the get_call ownership check reads. It deliberately
// holds no transcript or recording — bulky evidence lives behind a Proof
// pointer, never in a record or an event.
type CallRecord struct {
	// OperationID is the loop's idempotency key, verbatim ("exec:{task}:{wake}:{idx}"),
	// also written into the vendor call's metadata so an ambiguous placement can
	// be adopted from a webhook that echoes it.
	OperationID string
	// TaskID is derived from the operation id so the app can query records per
	// task and the get_call ownership check can confirm the caller placed the call.
	TaskID string
	// Ref is the packed calling identity the attempt used (see [PackNumber]).
	// Identity only — never the API key.
	Ref string
	// Status is CallAttempting, CallRegistered, or CallRejected.
	Status string
	// ErrorCode is the stable Result.Err captured with CallRejected, so a replay
	// returns the original outcome instead of turning one attempt into a second call.
	ErrorCode string
	// ProviderCallID is the vendor's call id, set on promotion to CallRegistered.
	ProviderCallID string
	// RootOperationID is the durable operation this placement opened, minted by
	// the app's CallStore when it claims the record and carried back so the result
	// can hand the parent an operation to wait on. Empty means the app did not run
	// the operation runtime (a legacy or test store), and no operation is reported.
	RootOperationID string
	// ParentOperationID and OriginInvocationID are backend-owned origin context set
	// only when a live operation places this call as a child mid-flight. The channel
	// reads them off the Execution and the store writes them onto the child operation
	// row, so the child's terminal wake routes back to the parent operation. Both are
	// empty for a top-level call.
	ParentOperationID  string
	OriginInvocationID string
	// FromNumber and ToNumber are the canonical placement, retained so a replay
	// reproduces the same call and so recovery can match a landed call.
	FromNumber string
	ToNumber   string
	// RequestHash is the SHA-256 of the canonical request; a replay whose payload
	// hashes differently is a wiring bug, not a re-dial.
	RequestHash string
	// AttemptedAt anchors the record for reconciliation.
	AttemptedAt time.Time
	// Objective, Prohibitions, and MaxSpendMinor are the authority snapshot the
	// placement carried, kept so the app can seed the operation it opens with the
	// same objective and bounds the call context was compiled from.
	Objective     string
	Prohibitions  []string
	MaxSpendMinor int64
	// GrantedNamespaces are the capability namespaces the placing mandate granted
	// (from the forwarded delegation), the scope the app compiles the call's tool
	// manifest against. It is backend-derived origin context, never model-authored,
	// and travels only from the channel into the claim; it is not stored.
	GrantedNamespaces []string
	// Protected says the call carries a protected value (a disclosure in its
	// context), so the app keeps neither its recording nor its transcript.
	Protected bool
	// ToolManifest is the compact rendering of the tools this call may invoke,
	// compiled by the app's CallStore at claim and carried back so the channel
	// injects it as a dynamic variable in the same POST that places the call. Empty
	// when the placement could not be scoped (no delegation) or offered no tools.
	ToolManifest string
}
