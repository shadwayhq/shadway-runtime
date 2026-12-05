package browser

import "github.com/shadwayhq/shadway-runtime"

// Resource ceilings are part of the capability contract, not backend tuning:
// model-authored input must stay bounded before it becomes a run the platform
// pays for. The objective is the only free-text field the model authors; it is
// compiled into the browser reasoner's system prompt, so it is generously but
// firmly bounded.
const (
	maxObjectiveBytes   = 8 << 10
	maxURLLen           = 2048
	maxRunIDLen         = 64
	maxProtectedAliases = 20
)

// Action names — the capability vocabulary this provider executes.
const (
	// ActionRun durably places a browser run: an autonomous, bounded browser
	// sub-agent pursuing one objective from one starting page. It returns the
	// placement, not the outcome — completion arrives as a browser.* signal.
	ActionRun = "browser.run"
	// ActionGetRun reads a run's current status and normalized outcome.
	ActionGetRun = "browser.get_run"
	// ActionCancelRun requests a run stop. The stamp is durable: the runtime
	// observes it before its next computer action and settles the run canceled.
	ActionCancelRun = "browser.cancel_run"
)

// Channel-level failure codes — the closed Result.Err set this provider emits,
// joining the SDK's shape-rejection codes (unknown_action, invalid_params).
const (
	// ErrCodeInvalidURL: start_url is not an absolute http(s) URL. No run was
	// created.
	ErrCodeInvalidURL = "invalid_url"
	// ErrCodeRunRejected: a replay under this operation id carried a different
	// payload — a wiring bug refused as a definitive integrity failure, never a
	// second run.
	ErrCodeRunRejected = "run_rejected"
	// ErrCodeReadFailed: get_run/cancel_run named a run that does not exist or
	// that the calling task did not place.
	ErrCodeReadFailed = "read_failed"
)

// Run statuses — the lifecycle get_run reports. queued through running are
// live; the rest are terminal. waiting_input is terminal in v1: the run needs
// something only a human can provide, and a follow-up requires a new run.
const (
	RunQueued        = "queued"
	RunStarting      = "starting"
	RunRunning       = "running"
	RunWaitingInput  = "waiting_input"
	RunCompleted     = "completed"
	RunFailed        = "failed"
	RunCanceled      = "canceled"
	RunIndeterminate = "indeterminate"
)

// Run-level error codes — the closed set a settled run's error_code reports.
// Written by the runtime that drives the run; declared here because they are
// part of get_run's output contract.
const (
	// RunErrMaxSteps: the run consumed its step budget before finishing.
	RunErrMaxSteps = "max_steps_exceeded"
	// RunErrMaxMinutes: the run outlived its time budget.
	RunErrMaxMinutes = "max_minutes_exceeded"
	// RunErrNoProgress: the runtime stopped the run because its recent actions
	// changed nothing on the page. Decided by the runtime from measured page
	// state, never by the model, and well before the step budget runs out.
	RunErrNoProgress = "no_progress"
	// RunErrDomainBlocked: the browser reached a host outside the run's allowed
	// domains (the defense-in-depth check; the egress proxy is the enforcement).
	RunErrDomainBlocked = "domain_blocked"
	// RunErrSessionFailed: the vendor session died or could not be opened.
	RunErrSessionFailed = "session_failed"
	// RunErrSessionStartUnknown: session creation was ambiguous (timeout, 5xx)
	// and could not be adopted; a billable session may exist whose identity was
	// never learned, so the run settles indeterminate rather than re-creating.
	RunErrSessionStartUnknown = "session_start_unknown"
	// RunErrModelError: the reasoning model was unreachable or failed terminally.
	RunErrModelError = "model_error"
	// RunErrModelProtocol: the model repeatedly violated the one-action-per-turn
	// tool protocol.
	RunErrModelProtocol = "model_protocol"
	// RunErrAgentFailed: the reasoner concluded the objective cannot be met.
	RunErrAgentFailed = "agent_failed"
	// RunErrCanceled: a cancel request (model tool or human endpoint) ended the
	// run.
	RunErrCanceled = "canceled"
	// RunErrMandateRevoked: the owning mandate was canceled or expired while the
	// run was in flight.
	RunErrMandateRevoked = "mandate_revoked"
	// RunErrActionUnauthorized: the commit barrier classified an act as
	// consequential and the effect guard did not authorize it (a denial, or an act
	// that requires a human decision). The consequential act never reached the page.
	RunErrActionUnauthorized = "action_unauthorized"
	// RunErrResumeUnavailable: an operation that released its session while waiting
	// for input could not be resumed, because a fresh session would not open or the
	// checkpointed page could not be reached. The run settles honestly rather than
	// pretending the wait can continue.
	RunErrResumeUnavailable = "resume_unavailable"
)

// Signal kinds — the vendor-neutral event vocabulary the runtime emits when a
// run settles or needs a human. Declared here so the capability's public
// contract names them; the runtime routes them to the owning task.
const (
	KindRunCompleted  = "browser.run_completed"
	KindRunFailed     = "browser.run_failed"
	KindRunCanceled   = "browser.run_canceled"
	KindRunUnknown    = "browser.run_indeterminate"
	KindInputRequired = "browser.input_required"
)

// runStatusEnum is the declared enum for every status-bearing output.
var runStatusEnum = []string{
	RunQueued, RunStarting, RunRunning, RunWaitingInput,
	RunCompleted, RunFailed, RunCanceled, RunIndeterminate,
}

// Actions is the declared vocabulary the proxy validates every proposal
// against (bound via the provider's Descriptor). There is deliberately no
// bounds parameter of any kind: step budgets, time budgets, domains, and the
// viewport are runtime-owned snapshots — the model cannot widen its own leash.
var Actions = shadway.MustVocabulary(
	shadway.ActionSpec{
		Name: ActionRun,
		Description: "Start an autonomous browser run toward one objective. Returns the queued run's id; " +
			"completion arrives later as a browser signal, and a follow-up needs a new run.",
		// Placement is a write, not the irreversible act: it only records a run
		// claim, and each consequential act inside the run is gated per step by
		// the operation guard as browser.run/<class>. Rating placement itself
		// irreversible would demand a corroborated basis before the agent may
		// gather evidence at all — a fresh "go look this up" mandate could never
		// browse.
		Effect:    shadway.EffectWrite,
		Execution: shadway.ExecutionOperation,
		Params: []shadway.ParamSpec{
			{Key: "objective", Type: shadway.ParamString, Role: shadway.RoleFreeText, Required: true, MaxLen: maxObjectiveBytes,
				Description: "What the browser run should accomplish and what to report back, in the person's terms. " +
					"Describe the outcome, not how to operate the page: the browser already waits for pages to settle " +
					"and acts on elements by name, and it cannot measure positions or timings. Compiled into the browser reasoner's instructions."},
			{Key: "start_url", Type: shadway.ParamString, Role: shadway.RoleRecord, Required: true, MaxLen: maxURLLen,
				Description: "Absolute http(s) URL the run starts from."},
			{Key: "protected_aliases", Type: shadway.ParamStringList, Role: shadway.RoleSensitive, MaxLen: maxProtectedAliases,
				Description: "Task-scoped protected aliases this run may propose filling or uploading. Values are never included."},
		},
		Output: []shadway.ParamSpec{
			{Key: "run_id", Type: shadway.ParamString, Required: true,
				Description: "The durable run handle, readable via browser.get_run."},
			{Key: "run_status", Type: shadway.ParamString, Required: true, Enum: runStatusEnum,
				Description: "Always \"queued\" at placement."},
		},
	},
	shadway.ActionSpec{
		Name:        ActionGetRun,
		Description: "Read the current status and outcome of a browser run this task started.",
		Effect:      shadway.EffectRead,
		Idempotent:  true,
		Params: []shadway.ParamSpec{
			{Key: "run_id", Type: shadway.ParamString, Role: shadway.RoleRecord, Required: true, MaxLen: maxRunIDLen,
				Description: "The run handle browser.run returned."},
		},
		Output: []shadway.ParamSpec{
			{Key: "run_id", Type: shadway.ParamString, Required: true},
			{Key: "run_status", Type: shadway.ParamString, Required: true, Enum: runStatusEnum},
			{Key: "steps_taken", Type: shadway.ParamInteger,
				Description: "Computer actions claimed so far."},
			{Key: "current_url", Type: shadway.ParamString,
				Description: "Sanitized URL of the page the run last observed."},
			{Key: "result_summary", Type: shadway.ParamString,
				Description: "The reasoner's outcome summary, or the input it needs when waiting_input."},
			{Key: "error_code", Type: shadway.ParamString,
				Description: "Closed failure code when the run did not complete."},
			{Key: "replay_available", Type: shadway.ParamBoolean,
				Description: "Whether a session replay exists (accessed through the platform, never a raw URL)."},
		},
	},
	shadway.ActionSpec{
		Name: ActionCancelRun,
		Description: "Request that a browser run stop. Idempotent; a finished run returns its terminal status " +
			"unchanged.",
		Effect:     shadway.EffectWrite,
		Idempotent: true,
		Params: []shadway.ParamSpec{
			{Key: "run_id", Type: shadway.ParamString, Role: shadway.RoleRecord, Required: true, MaxLen: maxRunIDLen,
				Description: "The run handle browser.run returned."},
		},
		Output: []shadway.ParamSpec{
			{Key: "run_id", Type: shadway.ParamString, Required: true},
			{Key: "run_status", Type: shadway.ParamString, Required: true, Enum: runStatusEnum,
				Description: "The run's status when the cancel request landed."},
		},
	},
)
