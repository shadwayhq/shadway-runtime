package runtimeadapt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// mailboxNamespace is the capability namespace of the Composio mailbox add-on;
// emailSendAction is the outbound send whose reply address the resolver pins to
// the mailbox so a reply reaches the connected inbox and wakes the mandate.
const (
	mailboxNamespace = "mailbox"
	emailSendAction  = "email.send"
)

// ActionResolver is the hosted proposal compiler and information-flow boundary.
// It resolves the tool a proposal named, validates the proposal's params against
// that tool's pinned schema, and replaces every model-authored security field
// with metadata from pinned capability revisions and durable provider results —
// all before an [shadway.Action] exists for the gateway to evaluate.
type ActionResolver struct {
	store *storage.Store
	// broker authorizes disclosing a protected value at an action's sink and is the
	// sole source of a protected param's reader set. Nil where no protected-data
	// plane is configured, in which case a protected param fails closed.
	broker ProtectedDisclosureBroker
	// judge answers the message questions recorded on outward actions (see
	// messagejudge.go). Nil records nothing.
	judge shadway.Judge
}

var _ agent.ProposalCompiler = (*ActionResolver)(nil)

func NewActionResolver(store *storage.Store, broker ProtectedDisclosureBroker) *ActionResolver {
	return &ActionResolver{store: store, broker: broker}
}

// Compile resolves a proposal the agent loop authored. Its params carry the
// baseline integrity the provenance pass assigns them: a value the model wrote
// that traces to no untrusted source is trusted, because the loop's own planner
// is trusted.
func (r *ActionResolver) Compile(ctx context.Context, task agent.Task, state agent.State, proposal shadway.ProposedAction) (shadway.Action, error) {
	return r.compile(ctx, task, state, proposal, shadway.IntegrityTrusted)
}

// CompileLive resolves a proposal that a live counterparty's dialogue produced
// (a phone caller asking the agent to look something up or send something). It is
// the same compiler with one difference that must never be lost: every param
// starts UNTRUSTED. Dialogue over a phone line is attacker-controlled input, so a
// recipient or amount lifted from what the caller said cannot be trusted the way
// the loop's own planner is. The baseline is runtime-supplied here, never a field
// the model can set, so a live action can never claim trusted provenance for
// itself. A verified counterparty's own channel value is still raised to trusted
// by the audience pass, exactly as in the loop path.
func (r *ActionResolver) CompileLive(ctx context.Context, task agent.Task, state agent.State, proposal shadway.ProposedAction) (shadway.Action, error) {
	return r.compile(ctx, task, state, proposal, shadway.IntegrityUntrusted)
}

// compile is the shared body of Compile and CompileLive. baseline is the floor
// integrity every param label starts at before provenance and the audience pass
// run, so the only difference between a loop action and a live in-call action is
// how much the runtime trusts the params by default.
func (r *ActionResolver) compile(ctx context.Context, task agent.Task, state agent.State, proposal shadway.ProposedAction, baseline shadway.Integrity) (shadway.Action, error) {
	tools, err := r.store.TaskCapabilityTools(ctx, task.ID)
	if err != nil {
		return shadway.Action{}, err
	}
	var spec *storage.CapabilityTool
	for i := range tools {
		if tools[i].Name == proposal.Name {
			spec = &tools[i]
			break
		}
	}
	if spec == nil {
		// Not a tool this task holds. A rejection, not an infrastructure error:
		// the proposal never becomes an action, and the planner sees why.
		return shadway.Action{}, &agent.ProposalError{Proposal: proposal, Reason: agent.RejectUnknownTool}
	}

	// Validate the proposed params against the tool's pinned schema before any
	// Action exists. A read tool handed a send body, a missing required field, a
	// wrong type — all are refused here, the earliest point that knows the schema,
	// so a doomed call never reaches the gateway or the channel and the wrong
	// audience is never inferred from a stray recipient key.
	if fields := schemaViolations(spec.InputSchema, proposal.Params); len(fields) > 0 {
		return shadway.Action{}, &agent.ProposalError{
			Proposal: proposal, Reason: agent.RejectSchemaMismatch, Fields: fields,
		}
	}

	// The proposal is well-formed for this tool: construct the action it compiles
	// to, carrying only what the model may supply. Everything below is
	// runtime-owned metadata the model never authors.
	action := shadway.Action{
		Name:              proposal.Name,
		Params:            proposal.Params,
		Basis:             proposal.Basis,
		IssueID:           proposal.IssueID,
		Cites:             proposal.Cites,
		InferenceSecurity: proposal.InferenceSecurity,
	}

	// Override the reply address from the task's pinned mailbox before the gateway
	// sees the action, so the model can never redirect where a reply lands. Done
	// before the label pass below so the injected value carries a proper label.
	if action.Name == emailSendAction {
		if err := r.injectReplyTo(ctx, task.ID, &action); err != nil {
			return shadway.Action{}, err
		}
	}

	// These fields are control-plane metadata, never model input.
	action.Effect = spec.Effect
	action.Execution = spec.Execution
	action.RepeatIdentity = repeatIdentity[action.Name]
	action.ParamLabels = make(map[string]shadway.SecurityLabel, len(action.Params))
	roles := toolRoles(spec.InputSchema)
	action.Audience = inferAudience(action.Params, roles)
	// A conversation reply names no recipient; its conversation does. Resolve
	// the contact here so the reply counts as reaching an outside party, and
	// the information-flow check and inference taint apply to it exactly as
	// they do to sms.send. Without this a job could read restricted context
	// and text it out through a conversation unchecked.
	if action.Name == smsReplyAction {
		audience, err := r.conversationAudience(ctx, task.ID, action.Params)
		if err != nil {
			return shadway.Action{}, err
		}
		action.Audience = audience
	}

	// Assess the action's consequence from effect facts alone — its effect, whether
	// it reaches an outside party, how much money it moves — floored by what the
	// pinned capability revision declared. The requirements layer and the verifier
	// read this to decide how much grounding and checking the action needs; the
	// model never authors it. Effect and Audience are final above, so the
	// assessment sees the resolved action, not the model's proposal.
	consequence := shadway.AssessConsequence(action, shadway.ActionSpec{
		Name:                spec.Name,
		Effect:              spec.Effect,
		Consequence:         spec.Consequence,
		Impacts:             spec.Impacts,
		MaterialAmountMinor: spec.MaterialAmountMinor,
	})
	action.Consequence = &consequence

	// Inference taint: the join of everything the model was shown bounds where
	// this action's output may flow, regardless of what the model wrote in its
	// prose or left out of its basis. Apply it only to an action that reaches an
	// outside party — an internal action is not a leak vector, and tainting it
	// would deny it for merely having read restricted context. On an external
	// action, restricted context turns every param restricted, so the existing
	// information-flow check denies the send.
	inference := inferenceSecurityLabel(action.InferenceSecurity)
	external := len(action.Audience) > 0

	keys := make([]string, 0, len(action.Params))
	for key := range action.Params {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		// Seed the baseline before the audience pass so a verified counterparty's own
		// channel value can still be raised back to trusted, but a value the caller
		// merely spoke stays untrusted and taints any external send.
		label := applyBaseline(provenanceFor(action.Params[key], state.History), baseline)
		if isAudienceParam(action.Params[key], roles[key]) && isVerifiedAudience(action.Params[key], state.Counterparties) {
			label.Integrity = shadway.IntegrityTrusted
		}
		if external {
			label = label.Join(inference)
		}
		action.ParamLabels[key] = label.Normalized()
	}

	// Judge outward prose now, inside the compile step, so the answer is recorded
	// with the action and the workflow body only ever reads it.
	if err := r.judgeMessage(ctx, task, state, &action, roles); err != nil {
		return shadway.Action{}, err
	}

	// Authorize any protected params last, so a protected param's label is stamped
	// from policy alone and overrides the provenance pass above. This is the only
	// place a protected value's reader set is set, and it is set from the broker's
	// canonical destination, never from the model's proposed audience.
	if err := r.resolveProtected(ctx, task, &action, proposal, spec); err != nil {
		return shadway.Action{}, err
	}
	if spec.Via != "" {
		viaFound(&action, spec.Via)
	}
	return action, nil
}

// viaFound turns a call to an action the job found into the call it runs as:
// actions.run with the action's name and its inputs. The job's one grant for
// found actions covers it, and the effect guard holds each change inside it
// to the job's reach. Everything above ran on the action's own inputs, so
// their labels are joined into the one inputs param: an input the model
// merely read taints the whole call exactly as it would have tainted itself.
func viaFound(action *shadway.Action, via string) {
	name, inputs := action.Name, action.Params
	joined := shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic}
	for _, label := range action.ParamLabels {
		joined = joined.Join(label)
	}
	action.Name = via
	action.Params = map[string]any{"action": name, "inputs": inputs}
	action.ParamLabels = map[string]shadway.SecurityLabel{
		"action": {Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic},
		"inputs": joined.Normalized(),
	}
}

// protectedParam is a param's protected sidecar recovered from the tool schema.
type protectedParam struct {
	kind       protecteddata.Kind
	projection protecteddata.Projection
}

// protectedSchema is everything the tool schema says about protected disclosure:
// the params that carry one alias each, and the params that carry a list of
// aliases bound to one sink.
type protectedSchema struct {
	params map[string]protectedParam
	lists  map[string]protecteddata.Sink
}

// resolveProtected authorizes every protected disclosure the proposal asked for
// and stamps its label from policy. For each, it resolves the model's alias to
// the value it names, asks the broker to authorize disclosing that value to the
// action's single canonical destination, and only on a live authorization stamps
// the param Restricted with the canonical destination as its sole reader and
// records the disclosure for the executor to materialize. Anything short of a
// live authorization, meaning no plane, no such alias, a kind mismatch, more
// than one destination, or a denial, fails closed as a rejection. A
// needs-approval decision is retained as a reference-only pending disclosure so
// the agent can pause without materializing the value.
//
// A param declared as an alias list takes the same path per alias, except that
// the sink rather than the schema fixes the projection. An alias the sink cannot
// project at all is recorded as blocked and never resolved further, which pauses
// the action to a person instead of asking anyone to approve a disclosure the
// sink could not protect.
func (r *ActionResolver) resolveProtected(
	ctx context.Context,
	task agent.Task,
	action *shadway.Action,
	proposal shadway.ProposedAction,
	spec *storage.CapabilityTool,
) error {
	schema, err := protectedFromSchema(spec.InputSchema)
	if err != nil {
		return err
	}
	keys := presentKeys(action.Params, schema.params)
	listKeys := presentKeys(action.Params, schema.lists)
	if len(keys) == 0 && len(listKeys) == 0 {
		return nil
	}

	reject := func(fields ...string) error {
		return &agent.ProposalError{Proposal: proposal, Reason: agent.RejectProtectedDisclosure, Fields: fields}
	}
	all := append(append([]string(nil), keys...), listKeys...)
	if r.broker == nil {
		return reject(all...)
	}
	// A protected disclosure must resolve to exactly one canonical destination: the
	// lattice check that follows requires the audience to be a subset of the single
	// reader policy authorized, so a fan-out to several recipients is not auto-safe.
	if len(action.Audience) != 1 {
		return reject(all...)
	}
	operationID := disclosureOperationID(task.ID, proposal)
	for _, key := range keys {
		alias, ok := action.Params[key].(string)
		if !ok || alias == "" {
			return reject(key)
		}
		pp := schema.params[key]
		resolved, ok, err := r.broker.ResolveAlias(ctx, task.ID, alias)
		if err != nil {
			return err
		}
		if !ok || resolved.Kind != pp.kind {
			return reject(key)
		}
		intent := protecteddata.DisclosureIntent{
			ValueID:           resolved.ValueID,
			MandateID:         task.Mandate.ID,
			TaskID:            task.ID,
			ParentOperationID: operationID,
			ChildOperationID:  operationID,
			Capability:        proposal.Name,
			Sink:              protecteddata.SinkAPIField,
			Destination:       action.Audience[0],
			Field:             key,
			Projection:        pp.projection,
		}
		destination, err := r.authorizeDisclosure(ctx, task, action, key, alias, intent)
		if err != nil {
			return err
		}
		if destination == "" {
			return reject(key)
		}
		// Readers come only from the broker's canonical destination. The existing
		// information-flow check (Audience is a subset of Readers) then independently
		// denies a send whose audience policy did not canonicalize, even if the broker
		// were bypassed.
		action.ParamLabels[key] = protectedParamLabel([]string{destination}, []string{alias})
	}
	for _, key := range listKeys {
		aliases, ok := stringList(action.Params[key])
		if !ok {
			return reject(key)
		}
		sink := schema.lists[key]
		var destinations, disclosed []string
		for _, alias := range aliases {
			resolved, ok, err := r.broker.ResolveAlias(ctx, task.ID, alias)
			if err != nil {
				return err
			}
			if !ok {
				return reject(key)
			}
			projection, ok := protecteddata.SinkProjection(sink, resolved.Kind)
			if !ok {
				// The sink cannot carry this kind in any projection, so there is nothing
				// to authorize and no approval that would help. Record the limit and move
				// on; the pause it forces is decided in the requirements layer.
				action.BlockedProtectedDisclosures = append(action.BlockedProtectedDisclosures, shadway.BlockedProtectedDisclosure{
					ParamKey: key,
					Alias:    alias,
					Sink:     sink,
					Reason:   "sink_cannot_project_kind",
				})
				continue
			}
			intent := protecteddata.DisclosureIntent{
				ValueID:           resolved.ValueID,
				MandateID:         task.Mandate.ID,
				TaskID:            task.ID,
				ParentOperationID: operationID,
				ChildOperationID:  operationID,
				Capability:        proposal.Name,
				Sink:              sink,
				Destination:       action.Audience[0],
				// The attempt key already separates two aliases by value id, so one child
				// operation covers the whole list. The field still names each alias so the
				// audit trail says which slot at the destination each disclosure filled.
				Field:      key + "." + alias,
				Projection: projection,
			}
			destination, err := r.authorizeDisclosure(ctx, task, action, key, alias, intent)
			if err != nil {
				return err
			}
			if destination == "" {
				return reject(key)
			}
			destinations = append(destinations, destination)
			disclosed = append(disclosed, alias)
		}
		if len(disclosed) > 0 {
			action.ParamLabels[key] = protectedParamLabel(destinations, disclosed)
		}
	}
	return nil
}

// authorizeDisclosure asks the broker to decide one intent and records the
// outcome on the action. It returns the canonical destination the broker set, or
// an empty string when the disclosure was denied and the caller must reject the
// proposal. A needs-approval decision returns the destination and leaves a
// reference-only pending disclosure behind, so the agent pauses rather than
// materializing anything.
func (r *ActionResolver) authorizeDisclosure(
	ctx context.Context,
	task agent.Task,
	action *shadway.Action,
	paramKey, alias string,
	intent protecteddata.DisclosureIntent,
) (string, error) {
	decision, err := r.broker.Authorize(ctx, intent, task.Mandate.Principal)
	if err != nil {
		return "", err
	}
	if decision.Outcome == DisclosureDenied || decision.Destination == "" {
		return "", nil
	}
	if decision.Outcome == DisclosureNeedsApproval {
		intent.Destination = decision.Destination
		action.PendingProtectedDisclosures = append(action.PendingProtectedDisclosures, shadway.PendingProtectedDisclosure{
			ParamKey: paramKey, Alias: alias, Intent: intent,
		})
		return decision.Destination, nil
	}
	action.ProtectedDisclosures = append(action.ProtectedDisclosures, shadway.ProtectedDisclosure{
		ParamKey: paramKey, Alias: alias, AuthorizationID: decision.AuthorizationID,
	})
	return decision.Destination, nil
}

// protectedParamLabel builds the label a param carrying disclosed values takes.
// Readers are the broker's canonical destinations and nothing else; sources name
// the aliases, so the provenance points at the protected plane rather than at any
// value.
func protectedParamLabel(destinations, aliases []string) shadway.SecurityLabel {
	sources := make([]shadway.ProvenanceRef, 0, len(aliases))
	for _, alias := range aliases {
		sources = append(sources, shadway.ProvenanceRef{Kind: shadway.ProvenanceProfile, Ref: alias})
	}
	return shadway.SecurityLabel{
		Integrity:       shadway.IntegrityTrusted,
		Confidentiality: shadway.ConfidentialityRestricted,
		Readers:         destinations,
		Sources:         sources,
	}.Normalized()
}

// presentKeys returns the sorted declared keys the proposal actually filled.
func presentKeys[T any](params map[string]any, declared map[string]T) []string {
	var keys []string
	for key := range declared {
		if _, ok := params[key]; ok {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// stringList reads a param the schema declared as a list of aliases. Both shapes
// a decoded proposal can produce are accepted; anything else is a shape the proxy
// would have rejected and is refused here too.
func stringList(value any) ([]string, bool) {
	switch value := value.(type) {
	case []string:
		return value, true
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			text, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, text)
		}
		return out, true
	default:
		return nil, false
	}
}

// protectedFromSchema recovers the protected sidecars the schema carries as the
// x-protected and x-protected-list extension keywords. It is the inverse of the
// emission in the managed-capability schema builder, and the only way the
// resolver learns which params are protected and how they must be disclosed.
func protectedFromSchema(inputSchema []byte) (protectedSchema, error) {
	if len(inputSchema) == 0 {
		return protectedSchema{}, nil
	}
	var schema struct {
		Properties map[string]struct {
			Protected *struct {
				Kind       string `json:"kind"`
				Projection string `json:"projection"`
			} `json:"x-protected"`
			ProtectedList *struct {
				Sink string `json:"sink"`
			} `json:"x-protected-list"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(inputSchema, &schema); err != nil {
		return protectedSchema{}, fmt.Errorf("runtimeadapt: decode tool schema: %w", err)
	}
	var out protectedSchema
	for key, prop := range schema.Properties {
		if prop.Protected != nil {
			if out.params == nil {
				out.params = make(map[string]protectedParam)
			}
			out.params[key] = protectedParam{
				kind:       protecteddata.Kind(prop.Protected.Kind),
				projection: protecteddata.Projection(prop.Protected.Projection),
			}
		}
		if prop.ProtectedList != nil {
			sink := protecteddata.Sink(prop.ProtectedList.Sink)
			if !sink.Valid() {
				return protectedSchema{}, fmt.Errorf("runtimeadapt: tool schema declares unknown protected sink %q", prop.ProtectedList.Sink)
			}
			if out.lists == nil {
				out.lists = make(map[string]protecteddata.Sink)
			}
			out.lists[key] = sink
		}
	}
	return out, nil
}

// disclosureOperationID derives the operation id an action's disclosures bind to.
// It is deterministic in the action's content so the compile step replays to the
// same authorizations, and distinct across different actions so each is its own
// disclosure. Parent and child are the same operation: the disclosure is a
// property of executing this action, not a separate downstream call.
func disclosureOperationID(taskID string, proposal shadway.ProposedAction) string {
	params, _ := json.Marshal(proposal.Params)
	sum := sha256.Sum256(append([]byte(proposal.Name+"\x00"), params...))
	return "disclose:" + taskID + ":" + hex.EncodeToString(sum[:8])
}

// inferenceSecurityLabel maps an inference's confidentiality boundary onto a
// security label. Only genuinely restricted context taints: restricted content
// the model saw makes the send restricted, so the information-flow check denies
// it unless the recipient is an allowed reader. Public, internal, confidential,
// and the unstamped case all yield a public label — a no-op join — because
// tainting an ordinary external reply for merely seeing private case context
// would deny normal operation, which is not what the boundary is for. It sets
// confidentiality only; integrity taint comes from the specific provider outputs
// a param derived from (see provenanceFor).
func inferenceSecurityLabel(sec shadway.InferenceSecurity) shadway.SecurityLabel {
	label := shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic}
	if sec.Classification == artifact.ClassificationRestricted {
		label.Confidentiality = shadway.ConfidentialityRestricted
		label.Readers = sec.Audience
	}
	return label.Normalized()
}

// injectReplyTo sets reply_to on an outbound send to the address of the task's
// pinned mailbox, so a reply lands in the connected inbox and its ingress event
// wakes this mandate. A task with no mailbox pin, or a pinned mailbox with no
// connected address yet, sends outbound-only with whatever reply_to was proposed.
// The address is trusted metadata a provisioner wrote, never model input.
// smsReplyAction answers a conversation whose recipient is runtime state.
const smsReplyAction = "sms.reply"

// conversationAudience returns the contact a conversation reply reaches. A
// conversation outside the task's tenant, or none at all, still yields a
// non-empty audience so the reply is treated as external; the channel then
// refuses it.
func (r *ActionResolver) conversationAudience(ctx context.Context, taskID string, params map[string]any) ([]string, error) {
	convID, _ := params["conversation_id"].(string)
	tm, err := r.store.LoadMandateForTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	conv, err := r.store.GetConversation(ctx, convID, tm.OrgID, tm.Mode)
	if errors.Is(err, storage.ErrNotFound) {
		return []string{"sms:conversation:" + convID}, nil
	}
	if err != nil {
		return nil, err
	}
	return []string{conv.ContactAddress}, nil
}

func (r *ActionResolver) injectReplyTo(ctx context.Context, taskID string, action *shadway.Action) error {
	pin, err := r.store.GetTaskResourcePin(ctx, taskID, mailboxNamespace)
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	tm, err := r.store.LoadMandateForTask(ctx, taskID)
	if err != nil {
		return err
	}
	res, err := r.store.GetManagedResource(ctx, pin.ResourceID, tm.OrgID, tm.Mode)
	if err != nil {
		return err
	}
	var attrs struct {
		Address string `json:"address"`
	}
	if err := json.Unmarshal(res.Attributes, &attrs); err != nil {
		return fmt.Errorf("runtimeadapt: decode mailbox attributes for task %s: %w", taskID, err)
	}
	if attrs.Address == "" {
		return nil
	}
	if action.Params == nil {
		action.Params = make(map[string]any, 1)
	}
	action.Params["reply_to"] = attrs.Address
	return nil
}

func isVerifiedAudience(value any, counterparties []agent.Counterparty) bool {
	var values []string
	switch value := value.(type) {
	case string:
		values = []string{value}
	case []string:
		values = value
	case []any:
		for _, item := range value {
			if s, ok := item.(string); ok {
				values = append(values, s)
			}
		}
	}
	if len(values) == 0 {
		return false
	}
	for _, want := range values {
		found := false
		for _, counterparty := range counterparties {
			for _, channel := range counterparty.Channels {
				if channel.Value == want && !channel.VerifiedAt.IsZero() {
					found = true
					break
				}
			}
			if found {
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// applyBaseline floors a param's integrity at the compile baseline. The loop path
// passes trusted, a no-op that leaves provenance to decide. The live in-call path
// passes untrusted: a value a phone caller spoke is attacker-controlled input, so
// it can never claim the trust the loop's own planner has, regardless of what the
// provenance pass found. Applied before the audience override, so a verified
// counterparty's own channel value is still raised back to trusted.
func applyBaseline(label shadway.SecurityLabel, baseline shadway.Integrity) shadway.SecurityLabel {
	if baseline == shadway.IntegrityUntrusted {
		label.Integrity = shadway.IntegrityUntrusted
	}
	return label
}

func provenanceFor(value any, history []agent.Event) shadway.SecurityLabel {
	label := shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic}
	for _, ev := range history {
		if ev.Result == nil {
			continue
		}
		for key, output := range ev.Result.Output {
			if !derivedFrom(value, output) {
				continue
			}
			source := ev.Result.OutputLabels[key]
			if source.Integrity == "" && source.Confidentiality == "" {
				source = shadway.SecurityLabel{Integrity: shadway.IntegrityUntrusted, Confidentiality: shadway.ConfidentialityPublic}
			}
			source.Sources = append(source.Sources, shadway.ProvenanceRef{Kind: "event", Ref: ev.ID})
			label = label.Join(source)
		}
	}
	return label.Normalized()
}

// derivedFrom deliberately catches both structured copying and strings lifted
// from a larger untrusted message (the common injected-recipient case).
func derivedFrom(value, source any) bool {
	if reflect.DeepEqual(value, source) {
		return true
	}
	needle, ok := value.(string)
	if ok && needle != "" {
		if haystack, ok := source.(string); ok && strings.Contains(haystack, needle) {
			return true
		}
	}
	switch source := source.(type) {
	case map[string]any:
		for _, child := range source {
			if derivedFrom(value, child) {
				return true
			}
		}
	case []any:
		for _, child := range source {
			if derivedFrom(value, child) {
				return true
			}
		}
	}
	return false
}

func compactStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := in[:1]
	for _, value := range in[1:] {
		if value != out[len(out)-1] {
			out = append(out, value)
		}
	}
	return out
}

// repeatIdentity mirrors the built-in providers' [shadway.RepeatPolicy]: the
// params that make two proposals the same logical attempt. Capability revisions
// do not persist the policy yet, so the runtime carries it for the capabilities
// it ships; an action not listed here fingerprints on its full params, which
// never merges two distinct attempts.
var repeatIdentity = map[string][]string{
	"mailbox.send":  {"to"},
	"mailbox.reply": {"thread_id"},
	emailSendAction: {"to"},
	"phone.call":    {"phone_number"},
	"sms.send":      {"to"},
}
