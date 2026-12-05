package phone

import (
	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/protecteddata"
)

// Resource ceilings are part of the capability contract, not backend tuning:
// model-authored input must stay bounded before it becomes a call the platform
// pays for. The objective is the only free-text field the model authors; it is
// compiled into the voice agent's call context, so it is generously but firmly
// bounded.
const (
	maxObjectiveBytes = 8 << 10
	maxNumberLen      = 32
	maxCallIDLen      = 256
	// maxProtectedAliases bounds how many protected values one call may carry. A
	// call that needs more than a handful of identity checks is a call a person
	// should be making.
	maxProtectedAliases = 4
)

// Action names — the capability vocabulary this provider executes.
const (
	// ActionCall places an outbound voice call toward a destination number, run
	// by the deployment's voice agent under the call's compiled context.
	ActionCall = "phone.call"
	// ActionGetCall reads the status and normalized outcome of a prior call.
	ActionGetCall = "phone.get_call"
)

// Channel-level failure codes — the closed Result.Err set this provider emits,
// joining the SDK's shape-rejection codes (unknown_action, invalid_params).
// Stable and classifiable; never a raw vendor error string.
const (
	// ErrCodeInvalidNumber: the destination is not a placeable number (a
	// definitive 4xx from the vendor). No call was placed.
	ErrCodeInvalidNumber = "invalid_number"
	// ErrCodeNumberUnassigned: the task's from-number is missing or not usable
	// (empty credential ref). No call was placed.
	ErrCodeNumberUnassigned = "number_unassigned"
	// ErrCodeCallRejected: the vendor definitively refused the call (a 4xx other
	// than an invalid number). No effect; the planner may revise and retry.
	ErrCodeCallRejected = "call_rejected"
	// ErrCodeCallIndeterminate: the call MAY have been placed (a timeout, an
	// upstream 5xx, or a replay of an attempt whose outcome was never confirmed).
	// Carried with Indeterminate=true so the binding's reconciler goes and looks
	// instead of anyone re-dialing — Retell has no idempotency key, so a blind
	// retry would risk a duplicate call.
	ErrCodeCallIndeterminate = "call_indeterminate"
	// ErrCodeProviderUnavailable: the vendor was unreachable or throttled on a
	// read. Reads are idempotent, so it is always safe to retry.
	ErrCodeProviderUnavailable = "provider_unavailable"
	// ErrCodeOutsideCallingHours: the workspace does not allow calls to this
	// number right now (its calling hours, in the callee's time zone). No call
	// was placed; the result's calls_open_at says when one may be.
	ErrCodeOutsideCallingHours = "outside_calling_hours"
	// ErrCodeReadFailed: a get_call read failed, or the caller does not own the
	// call it named. An ownership failure keeps failing until the id is one the
	// caller actually placed.
	ErrCodeReadFailed = "read_failed"
)

// Call statuses — the normalized transport lifecycle get_call reports. Retell's
// per-call states collapse onto this exhaustive set; a call that connects
// reaches ongoing, one that never connects settles not_connected, and the rest
// are terminal.
const (
	StatusRegistered   = "registered"    // accepted by the vendor, not yet connected
	StatusOngoing      = "ongoing"       // connected and in progress
	StatusEnded        = "ended"         // completed normally
	StatusNotConnected = "not_connected" // never connected (no answer, busy, failed dial)
	StatusError        = "error"         // the vendor reported a call-level error
)

// Actions is the declared vocabulary the proxy validates every proposal
// against (bound via the provider's Descriptor). There is deliberately no
// "from" parameter: the calling number comes from the task's credential (the
// packed [Number]), never from model-authored input — the model cannot choose
// which number a call appears to come from.
var Actions = shadway.MustVocabulary(
	shadway.ActionSpec{
		Name:        ActionCall,
		Description: "Place an outbound voice call. The calling number is fixed by the task's grant, not chosen here.",
		Repeat:      &shadway.RepeatPolicy{IdentityFields: []string{"phone_number"}},
		// Placement is a write, not the irreversible act: it records a call claim
		// and starts a conversation, and each consequential commitment made inside
		// the call is gated by the in-call commit barrier (see commit.go) — the
		// same shape as browser.run. Classifying the placement itself irreversible
		// would demand a corroborated basis no fresh mandate can have, so no call
		// could ever be placed (the browser.run precedent).
		Effect: shadway.EffectWrite,
		// A call is a durable operation: Execute places it and returns immediately;
		// the runtime drives the call's lifecycle through its webhooks and wakes the
		// parent on the outcome.
		Execution: shadway.ExecutionOperation,
		Params: []shadway.ParamSpec{
			{Key: "phone_number", Type: shadway.ParamString, Role: shadway.RoleRecipient, Required: true, MaxLen: maxNumberLen,
				Description: "Destination number in E.164 format (+country code, digits only)."},
			{Key: "objective", Type: shadway.ParamString, Role: shadway.RoleFreeText, Required: true, MaxLen: maxObjectiveBytes,
				Description: "What the call should accomplish. Compiled into the voice agent's call context."},
			{Key: "protected_aliases", Type: shadway.ParamStringList, Role: shadway.RoleSensitive, MaxLen: maxProtectedAliases,
				ProtectedList: &protecteddata.ProtectedAliasList{Sink: protecteddata.SinkPhoneCounterparty},
				Description: "Task-scoped protected aliases the voice agent may use to identify the caller on this call. " +
					"Only a masked projection reaches the call, and a value the call cannot carry safely stops the call for a person to decide."},
		},
		Output: []shadway.ParamSpec{
			{Key: "call_id", Type: shadway.ParamString, Required: true,
				Description: "The vendor's call id — the handle phone.get_call takes and inbound events carry."},
			{Key: "status", Type: shadway.ParamString, Required: true,
				Description: "The call's status at placement: always registered on a successful placement."},
		},
	},
	shadway.ActionSpec{
		Name:        ActionGetCall,
		Description: "Read the current status and normalized outcome of a call this task placed.",
		Effect:      shadway.EffectRead,
		Params: []shadway.ParamSpec{
			{Key: "call_id", Type: shadway.ParamString, Role: shadway.RoleRecord, Required: true, MaxLen: maxCallIDLen,
				Description: "The call id from a prior phone.call output. Must be one this task placed."},
		},
		Output: []shadway.ParamSpec{
			{Key: "call_id", Type: shadway.ParamString, Required: true, Description: "The call id read."},
			{Key: "status", Type: shadway.ParamString, Required: true,
				Enum:        []string{StatusRegistered, StatusOngoing, StatusEnded, StatusNotConnected, StatusError},
				Description: "Transport status: registered, ongoing, ended, not_connected, or error."},
			{Key: "summary", Type: shadway.ParamString,
				Description: "The voice agent's post-call summary, when the call has ended and one is available."},
		},
		Idempotent: true,
	},
)
