package phone

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retell"
)

// channel is the execute half: it places phone.call onto Retell under a strict
// no-redial discipline and reads call state for phone.get_call, proving
// ownership first. Shape validation happened in the proxy; authorization in the
// gateway; what remains here is faithful execution.
//
// Unlike a provider with a native idempotency key, Retell offers none, so the
// store's two-phase claim is the ONLY thing standing between a crash-replay and
// a duplicate call. The rule is therefore strict: claim, POST exactly once, and
// on any ambiguity settle indeterminate and NEVER POST again for that operation.
type channel struct {
	client            *retell.Client
	store             CallStore
	clock             shadway.Clock
	voiceAgentID      string
	voiceAgentVersion int
	sipHeaders        map[string]string
}

var _ shadway.Channel = (*channel)(nil)

func (c *channel) Execute(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	switch ex.Action.Name {
	case ActionCall:
		return c.executeCall(ctx, ex)
	case ActionGetCall:
		return c.executeGetCall(ctx, ex)
	default:
		// Unreachable behind the bound vocabulary; kept for direct callers.
		return shadway.Result{}, fmt.Errorf("phone: unknown action %q", ex.Action.Name)
	}
}

// executeCall places an outbound call under the two-phase, no-redial discipline.
func (c *channel) executeCall(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	if ex.IdempotencyKey == "" {
		return shadway.Result{}, fmt.Errorf("phone: %s requires an idempotency key", ex.Action.Name)
	}
	// An empty ref is a task with no number assigned yet — a recorded rejection,
	// not a wiring bug. A non-empty but malformed ref IS a wiring bug (a grant
	// this provider never issued), surfaced as a Go error so it fails loudly.
	if ex.Credentials.Ref == "" {
		return shadway.Result{OK: false, Err: ErrCodeNumberUnassigned}, nil
	}
	number, err := parseNumber(ex.Credentials.Ref)
	if err != nil {
		return shadway.Result{}, err
	}
	candidate := c.newRecord(number, ex)

	rec, err := c.store.GetCall(ctx, ex.IdempotencyKey)
	switch {
	case err == nil:
		return c.resume(rec, candidate)
	case !errors.Is(err, ErrNotFound):
		return shadway.Result{}, err
	default:
		current, claimed, claimErr := c.store.ClaimCall(ctx, candidate)
		if claimErr != nil {
			return shadway.Result{}, claimErr
		}
		if !claimed {
			return c.resume(current, candidate)
		}
		return c.dispatch(ctx, number, ex, current)
	}
}

// resume handles an operation id already present in the store. Because Retell
// has no idempotency key, an attempting record is NEVER re-dispatched: its
// outcome is unknown and the reconciler probes it. A promoted record replays its
// recorded outcome.
func (c *channel) resume(rec, candidate CallRecord) (shadway.Result, error) {
	// A replay MUST reproduce the original payload — the loop re-drives the same
	// logical action. A different payload under one operation id is a wiring bug,
	// refused as a definitive integrity failure rather than a second call.
	if candidate.RequestHash != rec.RequestHash {
		return shadway.Result{OK: false, Err: ErrCodeCallRejected}, nil
	}
	switch rec.Status {
	case CallRegistered:
		return placedResult(rec), nil
	case CallRejected:
		return rejectedResult(rec), nil
	case CallAttempting:
		// Claimed but never confirmed placed. Re-dialing could duplicate, so this
		// is honest "maybe placed"; reconciliation probes from here.
		return indeterminateResult(), nil
	default:
		return shadway.Result{}, fmt.Errorf("phone: call record %q has invalid status %q", rec.OperationID, rec.Status)
	}
}

// dispatch performs the single Retell create-call POST for an attempting record
// and promotes it. It runs exactly once per operation id, ever.
func (c *channel) dispatch(ctx context.Context, number Number, ex shadway.Execution, rec CallRecord) (shadway.Result, error) {
	if guard, ok := c.store.(DispatchAuthorizer); ok {
		allowed, err := guard.AuthorizePhoneDispatch(ctx, rec.TaskID, rec.ToNumber)
		if err != nil {
			return shadway.Result{}, err
		}
		if !allowed {
			return c.persistRejection(ctx, rec, "recipient_not_permitted")
		}
	}
	policy := CallPolicy{Open: true, RecordCalls: true}
	if src, ok := c.store.(CallPolicySource); ok {
		var err error
		if policy, err = src.CallPolicy(ctx, rec.TaskID, rec.ToNumber, c.clock.Now()); err != nil {
			return shadway.Result{}, err
		}
		if !policy.Open {
			res, err := c.persistRejection(ctx, rec, ErrCodeOutsideCallingHours)
			if err == nil && !policy.OpensAt.IsZero() {
				res.Output = map[string]any{"calls_open_at": policy.OpensAt.UTC().Format(time.RFC3339)}
				res.OutputLabels = map[string]shadway.SecurityLabel{"calls_open_at": trustedPublic()}
			}
			return res, err
		}
	}
	vars := c.callContext(ex, rec)
	vars.Text["record_calls"] = "no"
	if policy.RecordCalls {
		vars.Text["record_calls"] = "yes"
	}
	if policy.Company != "" {
		vars.Text["company_name"] = policy.Company
	}
	req := retell.CreateCallRequest{
		FromNumber:       number.E164,
		ToNumber:         rec.ToNumber,
		OverrideAgentID:  c.voiceAgentID,
		Metadata:         map[string]string{metadataOperationID: rec.OperationID},
		DynamicVariables: vars,
		CustomSIPHeaders: c.sipHeaders,
	}
	if policy.VoiceID != "" {
		req.AgentOverride = &retell.AgentOverride{Agent: retell.AgentSettings{VoiceID: policy.VoiceID}}
	}
	if c.voiceAgentVersion > 0 {
		v := c.voiceAgentVersion
		req.OverrideAgentVersion = &v
	}

	call, err := c.client.CreateCall(ctx, req)
	if err != nil {
		return c.classifyCallError(ctx, rec, err)
	}
	if call.CallID == "" {
		// A 2xx without a call id cannot satisfy the output, replay, proof, or
		// correlation contracts. The request reached Retell, so preserve the intent
		// and reconcile it as effect-unknown; never re-POST.
		return indeterminateResult(), nil
	}

	rec.Status = CallRegistered
	rec.ProviderCallID = call.CallID
	if err := c.store.PutCall(ctx, rec); err != nil {
		return shadway.Result{}, err
	}
	return placedResult(rec), nil
}

// classifyCallError maps a Retell create-call failure to the closed Result.Err
// set, persisting a definitive rejection so a replay returns the same outcome
// and leaving an ambiguous failure attempting so it is reconciled, never
// re-dialed.
func (c *channel) classifyCallError(ctx context.Context, rec CallRecord, err error) (shadway.Result, error) {
	if retell.IsIndeterminate(err) {
		// Effect unknown (timeout, 5xx). Record stays attempting: honest state for
		// "maybe placed", exactly what the reconciler and any replay probe.
		return indeterminateResult(), nil
	}
	// Definitive 4xx: the call did not happen. A 400/422 is most often an
	// unplaceable destination; anything else definitive is a plain rejection.
	code := ErrCodeCallRejected
	if s := retell.Status(err); s == 400 || s == 422 {
		code = ErrCodeInvalidNumber
	}
	return c.persistRejection(ctx, rec, code)
}

func (c *channel) persistRejection(ctx context.Context, rec CallRecord, code string) (shadway.Result, error) {
	rec.Status = CallRejected
	rec.ErrorCode = code
	if err := c.store.PutCall(ctx, rec); err != nil {
		return shadway.Result{}, err
	}
	return rejectedResult(rec), nil
}

// executeGetCall reads a call's live status. Ownership is proven first: the API
// key is account-wide, so a caller may only read a call its own task placed. An
// unknown or foreign id fails as a read error without any Retell call.
func (c *channel) executeGetCall(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	callID := stringParam(ex.Action.Params, "call_id")
	rec, err := c.store.GetCallByProviderID(ctx, callID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return shadway.Result{OK: false, Err: ErrCodeReadFailed}, nil
		}
		return shadway.Result{}, err
	}
	if !owns(rec, ex) {
		// A call the calling task did not place. Refuse without a provider call so
		// an account-wide key cannot probe another tenant's calls.
		return shadway.Result{OK: false, Err: ErrCodeReadFailed}, nil
	}

	call, err := c.client.GetCall(ctx, callID)
	if err != nil {
		return shadway.Result{OK: false, Err: ErrCodeProviderUnavailable, Indeterminate: retell.IsIndeterminate(err)}, nil
	}
	output := map[string]any{
		"call_id": callID,
		"status":  normalizeStatus(call.CallStatus),
	}
	labels := map[string]shadway.SecurityLabel{
		"call_id": trustedPublic(),
		"status":  trustedPublic(),
	}
	if summary := call.CallAnalysis.CallSummary; summary != "" {
		output["summary"] = summary
		// The summary is voice-agent-authored content over an untrusted channel.
		labels["summary"] = shadway.SecurityLabel{Integrity: shadway.IntegrityUntrusted, Confidentiality: shadway.ConfidentialityPublic}
	}
	return shadway.Result{OK: true, Output: output, OutputLabels: labels, Proof: "phone://call/" + callID}, nil
}

// metadataOperationID is the Retell call-metadata key Shadway's operation id is
// written under, so an ambiguous placement can be adopted from a webhook.
const metadataOperationID = "shadway_operation_id"

// callContext compiles the bounded projection handed to the voice agent as
// dynamic variables: the objective, the mandate's forwarded guardrails, the tool
// manifest the app compiled for this call, and any protected projections the broker
// authorized. It is deliberately small: the agent gets a bounded projection, never
// the mandate or transcript.
//
// A protected value stays []byte the whole way, so it never becomes a Go string,
// and it lands under a "protected_" key so it can never overwrite a context
// variable the runtime owns.
func (c *channel) callContext(ex shadway.Execution, rec CallRecord) *retell.CallVariables {
	vars := retell.CallVariables{
		Text: map[string]string{
			"objective": stringParam(ex.Action.Params, "objective"),
		},
	}
	if prohibitions := ex.Authority.Prohibitions; len(prohibitions) > 0 {
		vars.Text["prohibitions"] = strings.Join(prohibitions, "; ")
	}
	if ex.Authority.MaxSpendMinor > 0 {
		vars.Text["max_spend_minor"] = strconv.FormatInt(ex.Authority.MaxSpendMinor, 10)
	}
	// The tool manifest tells the agent which actions it may invoke mid-call and
	// with what params. It is compiled at claim and carried on the record; the same
	// list is the runner's enforced ceiling, so the agent is never offered a tool the
	// runner would refuse.
	if rec.ToolManifest != "" {
		vars.Text["shadway_tool_manifest"] = rec.ToolManifest
	}
	for _, disclosure := range ex.Action.ProtectedDisclosures {
		value, ok := ex.ProtectedAlias(disclosure.Alias)
		if !ok {
			// The proxy materializes every disclosure it carries, so a gap here is a
			// wiring bug. Dropping the variable is the fail-closed answer: the call goes
			// out without a value the agent will then not claim to have.
			continue
		}
		if vars.Protected == nil {
			vars.Protected = make(map[string][]byte, len(ex.Action.ProtectedDisclosures))
		}
		vars.Protected[protectedVariable(disclosure.Alias)] = value
	}
	return &vars
}

// protectedVariable is the dynamic-variable name a disclosed value takes. The
// prefix keeps the protected namespace disjoint from the runtime's own context
// variables and tells the voice agent's prompt author which values are governed.
func protectedVariable(alias string) string { return "protected_" + alias }

// owns reports whether the calling execution placed the record's call. Both the
// task derived from the operation id and the calling number ref must match, so
// neither a foreign task nor a foreign number under the same key can read it.
func owns(rec CallRecord, ex shadway.Execution) bool {
	task := taskIDFromKey(ex.IdempotencyKey)
	if task != "" && rec.TaskID != "" && task != rec.TaskID {
		return false
	}
	return rec.Ref == ex.Credentials.Ref
}

// newRecord captures the intent row for a fresh attempt, including the canonical
// request and its hash.
func (c *channel) newRecord(number Number, ex shadway.Execution) CallRecord {
	rec := CallRecord{
		OperationID:        ex.IdempotencyKey,
		TaskID:             taskIDFromKey(ex.IdempotencyKey),
		ParentOperationID:  ex.ParentOperationID,
		OriginInvocationID: ex.OriginInvocationID,
		Ref:                ex.Credentials.Ref,
		Status:             CallAttempting,
		FromNumber:         number.E164,
		ToNumber:           stringParam(ex.Action.Params, "phone_number"),
		AttemptedAt:        c.clock.Now().UTC(),
		Objective:          stringParam(ex.Action.Params, "objective"),
		Prohibitions:       ex.Authority.Prohibitions,
		MaxSpendMinor:      ex.Authority.MaxSpendMinor,
		GrantedNamespaces:  delegationCapabilities(ex.Authority.Delegation),
		Protected:          len(protectedAliases(ex)) > 0,
	}
	rec.RequestHash = requestHash(rec, stringParam(ex.Action.Params, "objective"), protectedAliases(ex))
	return rec
}

// delegationCapabilities reads the granted capability namespaces off the forwarded
// delegation chain. The most-attenuated link (the last) carries the effective
// scope; an empty chain (a legacy or test placement) yields nil, which tells the
// CallStore it cannot scope a tool manifest and must leave the ceiling open.
func delegationCapabilities(chain shadway.DelegationChain) []string {
	if len(chain) == 0 {
		return nil
	}
	return chain[len(chain)-1].Capabilities
}

// protectedAliases reads the aliases the proposal named, sorted and deduplicated
// so the request hash does not depend on the order the model wrote them in.
func protectedAliases(ex shadway.Execution) []string {
	var aliases []string
	switch raw := ex.Action.Params["protected_aliases"].(type) {
	case []string:
		aliases = append(aliases, raw...)
	case []any:
		for _, item := range raw {
			if alias, ok := item.(string); ok {
				aliases = append(aliases, alias)
			}
		}
	}
	slices.Sort(aliases)
	return slices.Compact(aliases)
}

// requestHash is the SHA-256 over the canonical request fields. It proves a
// replay reproduces the same logical call before anything is compared. The
// protected aliases are part of it: the same call with a different set of
// disclosed values is a different logical call, not a replay of this one.
func requestHash(rec CallRecord, objective string, protectedAliases []string) string {
	var b strings.Builder
	b.WriteString(rec.FromNumber)
	b.WriteByte(0)
	b.WriteString(rec.ToNumber)
	b.WriteByte(0)
	b.WriteString(objective)
	for _, alias := range protectedAliases {
		b.WriteByte(0)
		b.WriteString(alias)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// --- result constructors ------------------------------------------------------

// placedResult renders a promoted record as phone.call's result. The reported
// status is always "registered" — the vendor's placement status — so a replay
// returns an identical result regardless of any later lifecycle the call reaches
// (that is what phone.get_call is for).
func placedResult(rec CallRecord) shadway.Result {
	res := shadway.Result{
		OK: true,
		Output: map[string]any{
			"call_id": rec.ProviderCallID,
			"status":  StatusRegistered,
		},
		OutputLabels: map[string]shadway.SecurityLabel{
			"call_id": trustedPublic(),
			"status":  trustedPublic(),
		},
		Proof: "phone://call/" + rec.ProviderCallID,
	}
	// A placed call is a durable operation the runtime now drives through the
	// call's webhooks, not a finished action. Report it so the parent waits on the
	// operation rather than reading the placement as a completed call.
	if rec.RootOperationID != "" {
		res.Operation = &shadway.OperationPlacement{
			ID: rec.RootOperationID, Kind: ActionCall, Status: StatusRegistered,
		}
	}
	return res
}

func rejectedResult(rec CallRecord) shadway.Result {
	code := rec.ErrorCode
	if code == "" {
		code = ErrCodeCallRejected
	}
	return shadway.Result{OK: false, Err: code}
}

func indeterminateResult() shadway.Result {
	return shadway.Result{OK: false, Err: ErrCodeCallIndeterminate, Indeterminate: true}
}

func trustedPublic() shadway.SecurityLabel {
	return shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic}
}

// normalizeStatus maps Retell's call_status onto the exhaustive transport set.
// An unrecognized status is reported as registered rather than invented, keeping
// the output inside its declared enum.
func normalizeStatus(callStatus string) string {
	switch callStatus {
	case "ongoing", "in_progress":
		return StatusOngoing
	case "ended", "completed":
		return StatusEnded
	case "not_connected", "no_answer", "busy", "failed":
		return StatusNotConnected
	case "error":
		return StatusError
	default: // registered, queued, "" — accepted, unresolved
		return StatusRegistered
	}
}

// taskIDFromKey derives the owning task from the loop's key shape
// "exec:{task}:{wake}:{idx}" ("" when the key is foreign).
func taskIDFromKey(key string) string {
	parts := strings.Split(key, ":")
	if len(parts) != 4 || parts[0] != "exec" {
		return ""
	}
	return parts[1]
}

// --- param extraction ---------------------------------------------------------
// The proxy validated shape already; this is a nil-safe reader, not policy.

func stringParam(params map[string]any, key string) string {
	s, _ := params[key].(string)
	return s
}
