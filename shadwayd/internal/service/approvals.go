package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/approvalview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

const (
	maxApprovalInputs       = 20
	maxApprovalInputRunes   = 10_000
	maxApprovalInputPayload = 200_000
	approvalInputLifetime   = time.Hour
)

// ApprovalWaker durably delivers a human decision to the exact waiting run.
// Implementations must deduplicate by idempotencyKey with first-payload-wins
// semantics; the worker adapter delegates that property to DBOS.
type ApprovalWaker interface {
	WakeApproval(
		ctx context.Context,
		workflowID string,
		topic string,
		signal agent.Signal,
		idempotencyKey string,
	) error
}

// Approvals owns the human authorization lifecycle. Secret input is encrypted
// before storage and only an opaque reference enters the durable workflow;
// protected PII is vaulted and only a masked alias enters it.
type Approvals struct {
	store       *storage.Store
	cipher      *secrets.Cipher
	clock       shadway.Clock
	waker       ApprovalWaker
	protected   *Protected
	disclosures ProtectedDisclosureApprover
}

// ProtectedDisclosureApprover is the approval service's narrow port onto the
// isolated broker. Intents contain only references and policy routing metadata.
type ProtectedDisclosureApprover interface {
	ApproveDisclosure(context.Context, protecteddata.DisclosureIntent, string, string, bool) (protecteddata.Authorization, error)
	DenyDisclosure(context.Context, protecteddata.DisclosureIntent, string, string) (protecteddata.Authorization, error)
}

// NewApprovals builds the approval use-cases. protected may be nil where no
// protected-data plane is configured; a protected input field then fails closed.
func NewApprovals(
	store *storage.Store,
	cipher *secrets.Cipher,
	clock shadway.Clock,
	waker ApprovalWaker,
	protected *Protected,
	disclosures ProtectedDisclosureApprover,
) *Approvals {
	return &Approvals{store: store, cipher: cipher, clock: clock, waker: waker, protected: protected, disclosures: disclosures}
}

// Approval reads one approval within the authenticated tenant and mode.
func (s *Approvals) Approval(ctx context.Context, orgID, mode, id string) (storage.Approval, error) {
	return s.store.GetApproval(ctx, id, orgID, mode)
}

// ApprovalQuery narrows a workspace approval listing.
type ApprovalQuery struct {
	Statuses []string
	Kinds    []string
	Mandate  string
}

// ApprovalPage is one cursor page of approvals.
type ApprovalPage struct {
	Approvals  []storage.Approval
	HasMore    bool
	NextCursor string
}

// ListApprovals returns approvals newest first within the tenant and mode.
func (s *Approvals) ListApprovals(
	ctx context.Context,
	orgID string,
	mode string,
	query ApprovalQuery,
	limit int,
	after string,
) (ApprovalPage, error) {
	afterRequested, afterID, err := decodeAfter(after)
	if err != nil {
		return ApprovalPage{}, err
	}
	rows, err := s.store.ListApprovals(
		ctx,
		orgID,
		mode,
		storage.ApprovalFilter{Statuses: query.Statuses, Kinds: query.Kinds, Mandate: query.Mandate},
		int32(limit+1),
		afterRequested,
		afterID,
	)
	if err != nil {
		return ApprovalPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(approval storage.Approval) (time.Time, string) {
		return approval.RequestedAt, approval.ID
	})
	return ApprovalPage{Approvals: page, HasMore: hasMore, NextCursor: next}, nil
}

// ResolveApproval approves or rejects the exact action captured by a pending
// request, then wakes its durable run. Repeating the same outcome returns the
// original decision and safely retries an ambiguous wake; a different outcome
// can never overwrite it. A routed request may be decided only by the people
// its route names (see mayDecide); anyone else gets ErrNotAssignee.
func (s *Approvals) ResolveApproval(
	ctx context.Context,
	orgID string,
	mode string,
	decider Decider,
	id string,
	approved bool,
	reason string,
	inputs map[string]string,
	remember bool,
) (storage.Approval, error) {
	reason = strings.TrimSpace(reason)
	if utf8.RuneCountInString(reason) > 2000 {
		return storage.Approval{}, &ontology.Error{
			Code: ontology.CodeInvalidParameter, Param: "reason", Msg: "reason must contain at most 2000 characters",
		}
	}
	if !approved && len(inputs) > 0 {
		return storage.Approval{}, &ontology.Error{
			Code: ontology.CodeInvalidParameter, Param: "inputs", Msg: "inputs are accepted only with approval",
		}
	}
	if err := validateApprovalInputs(inputs); err != nil {
		return storage.Approval{}, err
	}
	actorID := decider.ActorID
	current, err := s.store.GetApproval(ctx, id, orgID, mode)
	if err != nil {
		return storage.Approval{}, err
	}
	if current.Kind == storage.ApprovalKindDecision {
		return storage.Approval{}, &ontology.Error{
			Code: ontology.CodeInvalidState, Msg: "a decision is settled by an answer, not approved or rejected",
		}
	}
	if err := mayDecide(ctx, s.store, orgID, mode, decider, current.Route); err != nil {
		return storage.Approval{}, err
	}

	now := s.clock.Now().UTC()
	status := "rejected"
	outcome := gen.ApprovalDecisionOutcomeRejected
	if approved {
		status = "approved"
		outcome = gen.ApprovalDecisionOutcomeApproved
	}
	decision := gen.ApprovalDecision{
		Outcome: outcome, DecidedBy: actorID, DecidedAt: now,
	}
	if reason != "" {
		decision.Reason = &reason
	}
	decisionJSON, err := json.Marshal(decision)
	if err != nil {
		return storage.Approval{}, fmt.Errorf("service: marshal approval decision %s: %w", id, err)
	}

	// Split the answers by field kind before anything is stored. A protected kind
	// (an SSN, a member id) is durable PII bound for the vault; it must never enter
	// the one-shot secret ciphertext. Only the remaining answers ride that path.
	// Classification reads the approval's own field descriptors, set at request time.
	plainInputs := inputs
	var protectedFields []protectedInputField
	if approved && len(inputs) > 0 {
		plainInputs, protectedFields, err = s.partitionInputs(current.Metadata, inputs)
		if err != nil {
			return storage.Approval{}, err
		}
	}

	var ciphertext []byte
	if len(plainInputs) > 0 {
		plaintext, err := json.Marshal(plainInputs)
		if err != nil {
			return storage.Approval{}, fmt.Errorf("service: marshal approval input %s: %w", id, err)
		}
		defer clear(plaintext)
		ciphertext, err = s.cipher.SealFor(secrets.ApprovalInputPurpose(orgID, mode, id), plaintext)
		if err != nil {
			return storage.Approval{}, fmt.Errorf("service: encrypt approval input %s: %w", id, err)
		}
	}

	write, err := s.store.ResolveApproval(
		ctx,
		id,
		orgID,
		mode,
		storage.ApprovalResolution{
			Status:          status,
			Decision:        decisionJSON,
			InputCiphertext: ciphertext,
			InputExpiresAt:  now.Add(approvalInputLifetime),
			At:              now,
		},
		approvalResolvedEvent,
	)
	if errors.Is(err, storage.ErrApprovalNotPending) {
		return storage.Approval{}, approvalStateError("already resolved")
	}
	if err != nil {
		return storage.Approval{}, err
	}
	if write.Approval.Status != status {
		return storage.Approval{}, approvalStateError(write.Approval.Status)
	}
	if write.Approval.WakeDeliveredAt != nil {
		return write.Approval, nil
	}

	pendingDisclosures, err := pendingProtectedDisclosures(write.Approval.Metadata)
	if err != nil {
		return storage.Approval{}, err
	}
	var authorized []shadway.ProtectedDisclosure
	if len(pendingDisclosures) > 0 {
		if s.disclosures == nil {
			return storage.Approval{}, errors.New("service: protected disclosure approver is not configured")
		}
		for _, pending := range pendingDisclosures {
			if approved {
				auth, err := s.disclosures.ApproveDisclosure(ctx, pending.Intent, actorID, id, remember)
				if err != nil {
					return storage.Approval{}, fmt.Errorf("service: approve protected disclosure %q: %w", pending.ParamKey, err)
				}
				authorized = append(authorized, shadway.ProtectedDisclosure{
					ParamKey: pending.ParamKey, Alias: pending.Alias, AuthorizationID: auth.ID,
				})
				continue
			}
			if _, err := s.disclosures.DenyDisclosure(ctx, pending.Intent, id, reason); err != nil {
				return storage.Approval{}, fmt.Errorf("service: deny protected disclosure %q: %w", pending.ParamKey, err)
			}
		}
	}

	hasInput, err := s.store.HasApprovalInput(ctx, id)
	if err != nil {
		return storage.Approval{}, err
	}
	inputRef := ""
	if hasInput {
		inputRef = id
	}
	storedDecision, err := approvalview.Project(write.Approval)
	if err != nil {
		return storage.Approval{}, err
	}
	note := ""
	if storedDecision.Decision != nil && storedDecision.Decision.Reason != nil {
		note = *storedDecision.Decision.Reason
	}
	if s.waker == nil {
		return storage.Approval{}, errors.New("service: approval waker is not configured")
	}
	// Vault each protected answer under the principal's subject now that the
	// resolve has committed. Only a masked alias reaches the Signal; the value
	// itself never leaves the vault. This runs after the wake-delivered guard, so a
	// replay of an already-woken resolve does not vault a second version.
	var protectedData map[string]any
	if len(protectedFields) > 0 {
		protectedData = make(map[string]any, len(protectedFields))
		for _, f := range protectedFields {
			// WorkflowID is the task id (the notifier enforces workflow == task), and
			// the alias must be minted for that task so it matches the inventory step.
			vaulted, err := s.protected.VaultInput(
				ctx, orgID, mode, actorID, write.Approval.WorkflowID, f.slot, f.kind, []byte(f.value),
			)
			if err != nil {
				return storage.Approval{}, fmt.Errorf("service: vault protected input %q: %w", f.name, err)
			}
			protectedData[f.name] = map[string]string{
				"alias": vaulted.Alias, "masked": vaulted.Masked, "slot": vaulted.Slot,
			}
		}
	}
	// A value the person supplied for a non-secret field is theirs to state back
	// out (a phone number to share, a spelling): carry it in the durable Signal so
	// the resumed plan can record it as a backed principal fact and use it. A
	// password stays only in the encrypted one-shot store keyed by InputRef and
	// never rides a DBOS-persisted Signal. A protected value rides only as a masked
	// alias. The InputRef path is unchanged.
	var data map[string]any
	if kept := stateableInputs(write.Approval.Metadata, plainInputs); len(kept) > 0 {
		data = map[string]any{"inputs": kept}
	}
	if len(protectedData) > 0 {
		if data == nil {
			data = make(map[string]any, 1)
		}
		data["protected"] = protectedData
	}
	if err := s.waker.WakeApproval(
		ctx,
		write.Approval.WorkflowID,
		write.Approval.ResumeTopic,
		agent.Signal{
			Approved: approved, Note: note, InputRef: inputRef, Data: data,
			ActionDigest:         write.Approval.ActionDigest,
			ProtectedDisclosures: authorized,
		},
		"approval.resolved:"+id,
	); err != nil {
		return storage.Approval{}, fmt.Errorf("service: wake approval %s: %w", id, err)
	}
	if err := s.store.MarkApprovalWakeDelivered(ctx, id, now); err != nil {
		return storage.Approval{}, err
	}
	wakeAt := now
	write.Approval.WakeDeliveredAt = &wakeAt
	return write.Approval, nil
}

func pendingProtectedDisclosures(metadata []byte) ([]shadway.PendingProtectedDisclosure, error) {
	if len(metadata) == 0 {
		return nil, nil
	}
	var envelope map[string]string
	if err := json.Unmarshal(metadata, &envelope); err != nil {
		return nil, fmt.Errorf("service: decode approval metadata: %w", err)
	}
	raw := envelope["protected_disclosures"]
	if raw == "" {
		return nil, nil
	}
	var pending []shadway.PendingProtectedDisclosure
	if err := json.Unmarshal([]byte(raw), &pending); err != nil {
		return nil, fmt.Errorf("service: decode pending protected disclosures: %w", err)
	}
	for _, disclosure := range pending {
		if disclosure.ParamKey == "" || disclosure.Alias == "" {
			return nil, errors.New("service: pending protected disclosure is incomplete")
		}
	}
	return pending, nil
}

func approvalResolvedEvent(approval storage.Approval) (outbox.Event, error) {
	view, err := approvalview.Project(approval)
	if err != nil {
		return outbox.Event{}, err
	}
	payload, err := json.Marshal(gen.ApprovalEventData{Approval: view})
	if err != nil {
		return outbox.Event{}, fmt.Errorf("service: marshal approval event %s: %w", approval.ID, err)
	}
	return outbox.Event{
		Type: outbox.TypeApprovalResolved, Data: payload, OccurredAt: approval.UpdatedAt,
	}, nil
}

func validateApprovalInputs(inputs map[string]string) error {
	if len(inputs) > maxApprovalInputs {
		return &ontology.Error{
			Code: ontology.CodeInvalidParameter, Param: "inputs", Msg: "inputs may contain at most 20 values",
		}
	}
	total := 0
	for key, value := range inputs {
		if strings.TrimSpace(key) == "" {
			return &ontology.Error{
				Code: ontology.CodeInvalidParameter, Param: "inputs", Msg: "input names cannot be empty",
			}
		}
		if utf8.RuneCountInString(key) > 256 {
			return &ontology.Error{
				Code: ontology.CodeInvalidParameter, Param: "inputs", Msg: "input names must contain at most 256 characters",
			}
		}
		if utf8.RuneCountInString(value) > maxApprovalInputRunes {
			return &ontology.Error{
				Code: ontology.CodeInvalidParameter, Param: "inputs." + key, Msg: "input must contain at most 10000 characters",
			}
		}
		total += len(key) + len(value)
		if total > maxApprovalInputPayload {
			return &ontology.Error{
				Code: ontology.CodeInvalidParameter, Param: "inputs", Msg: "inputs are too large",
			}
		}
	}
	return nil
}

// stateableInputs returns the provided inputs that are facts the principal may
// state back out — the plain-text kind only. A value the person supplied for a
// text field becomes a backed principal fact the resumed plan may see and use (a
// phone number to share). A code, a link, or a password is a secret for the
// agent's own channel use; it must never ride a durable Signal or become
// model-visible state, and reaches execution only through the encrypted one-shot
// InputRef. Allowlist by kind, and fail closed: an unreadable field list or an
// unknown kind carries nothing, so a value can leak into durable state only when
// it is positively identified as a plain-text detail.
func stateableInputs(metadata []byte, inputs map[string]string) map[string]any {
	if len(inputs) == 0 {
		return nil
	}
	metas, ok := inputFieldMetas(metadata)
	if !ok {
		return nil
	}
	kept := make(map[string]any, len(inputs))
	for name, value := range inputs {
		// Allowlist by kind: only a field the agent positively declared "text" is a
		// fact the principal may state back out. An undeclared field (empty kind) or
		// any other kind is a secret for the agent's own channel use and stays on the
		// encrypted one-shot InputRef path, never on the durable Signal.
		if metas[name].kind != "text" {
			continue
		}
		kept[name] = value
	}
	return kept
}

// protectedInputField is one answer bound for the vault: the field the human
// answered, the slot it files under, its protected kind, and the value.
type protectedInputField struct {
	name  string
	slot  protecteddata.SlotKey
	kind  protecteddata.Kind
	value string
}

// partitionInputs splits the supplied answers into the plain ones (bound for the
// one-shot secret store) and the protected ones (bound for the vault), by each
// field's declared kind. A protected field with no slot, or any protected field
// when no protected-data plane is configured, fails closed: the answer is not
// stored anywhere and the resolve is refused, so a value is never routed to the
// wrong place. An unreadable field list is treated as all-plain, unchanged from
// before protected inputs existed.
func (s *Approvals) partitionInputs(metadata []byte, inputs map[string]string) (map[string]string, []protectedInputField, error) {
	metas, ok := inputFieldMetas(metadata)
	if !ok {
		return inputs, nil, nil
	}
	plain := make(map[string]string, len(inputs))
	var protectedFields []protectedInputField
	for name, value := range inputs {
		meta := metas[name]
		if !agent.InputKind(meta.kind).IsProtected() {
			plain[name] = value
			continue
		}
		if s.protected == nil {
			return nil, nil, &ontology.Error{
				Code: ontology.CodeInvalidParameter, Param: "inputs." + name,
				Msg: "this deployment cannot accept a protected input",
			}
		}
		slot, err := protecteddata.ParseSlotKey(meta.slot)
		if err != nil {
			return nil, nil, &ontology.Error{
				Code: ontology.CodeInvalidParameter, Param: "inputs." + name,
				Msg: "a protected input field is missing a valid slot",
			}
		}
		protectedFields = append(protectedFields, protectedInputField{
			name: name, slot: slot, kind: protecteddata.Kind(meta.kind), value: value,
		})
	}
	return plain, protectedFields, nil
}

// inputFieldMeta is one input field's descriptor: its kind and, for a protected
// kind, the slot its answer files under.
type inputFieldMeta struct {
	kind string
	slot string
}

// inputFieldMetas maps each input field's name to its descriptor, read from the
// approval metadata's input_fields (a JSON array the agent wrote at request
// time). ok is false when the metadata or the field list cannot be decoded.
func inputFieldMetas(metadata []byte) (map[string]inputFieldMeta, bool) {
	var meta map[string]string
	if err := json.Unmarshal(metadata, &meta); err != nil {
		return nil, false
	}
	raw := meta["input_fields"]
	if raw == "" {
		return map[string]inputFieldMeta{}, true
	}
	var fields []struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
		Slot string `json:"slot"`
	}
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		return nil, false
	}
	metas := make(map[string]inputFieldMeta, len(fields))
	for _, f := range fields {
		metas[f.Name] = inputFieldMeta{kind: f.Kind, slot: f.Slot}
	}
	return metas, true
}

func approvalStateError(status string) error {
	return &ontology.Error{
		Code: ontology.CodeInvalidState, Msg: "approval cannot be resolved while it is " + status,
	}
}

// Batch outcomes, one per approval in an approve-all.
const (
	BatchApproved       = "approved"
	BatchAlreadyDecided = "already_decided"
	BatchNotPermitted   = "not_permitted"
	BatchNeedsInput     = "needs_input"
	BatchNotFound       = "not_found"
	BatchFailed         = "failed"
)

const maxBatchApprovals = 50

// BatchItem is one approval's outcome in an approve-all.
type BatchItem struct {
	ApprovalID string
	Outcome    string
	// Approval is the approval as it now stands, when it exists.
	Approval *storage.Approval
	Message  string
}

// ApproveAll approves each listed approval exactly as ResolveApproval would on
// its own, so every item gets its own route check, its own exact-action
// binding and its own idempotent replay. One item failing never stops the
// rest. An approval that asks for input is left for a person to answer on its
// own: a batch cannot supply per-approval answers.
func (s *Approvals) ApproveAll(ctx context.Context, orgID, mode string, decider Decider, approvalIDs []string, reason string) ([]BatchItem, error) {
	if len(approvalIDs) == 0 || len(approvalIDs) > maxBatchApprovals {
		return nil, &ontology.Error{
			Code: ontology.CodeInvalidParameter, Param: "approvals", Msg: "list 1 to 50 approvals",
		}
	}
	seen := make(map[string]struct{}, len(approvalIDs))
	items := make([]BatchItem, 0, len(approvalIDs))
	for _, id := range approvalIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		items = append(items, s.approveOne(ctx, orgID, mode, decider, id, reason))
	}
	return items, nil
}

func (s *Approvals) approveOne(ctx context.Context, orgID, mode string, decider Decider, id, reason string) BatchItem {
	item := BatchItem{ApprovalID: id}
	current, err := s.store.GetApproval(ctx, id, orgID, mode)
	if errors.Is(err, storage.ErrNotFound) {
		item.Outcome, item.Message = BatchNotFound, "No such approval."
		return item
	}
	if err != nil {
		item.Outcome, item.Message = BatchFailed, "Could not read this approval. Retry the batch."
		return item
	}
	item.Approval = &current
	if current.Status == "pending" && current.Kind == storage.ApprovalKindDecision {
		item.Outcome, item.Message = BatchNeedsInput, "This is a question. Answer it on its own."
		return item
	}
	if current.Status == "pending" && asksForInput(current.Metadata) {
		item.Outcome, item.Message = BatchNeedsInput, "This approval asks for input. Answer it on its own."
		return item
	}
	resolved, err := s.ResolveApproval(ctx, orgID, mode, decider, id, true, reason, nil, false)
	var domainErr *ontology.Error
	switch {
	case err == nil && resolved.Status == "approved":
		item.Outcome, item.Approval = BatchApproved, &resolved
	case err == nil:
		item.Outcome, item.Approval = BatchAlreadyDecided, &resolved
		item.Message = "This approval was already " + resolved.Status + "."
	case errors.Is(err, ErrNotAssignee):
		item.Outcome, item.Message = BatchNotPermitted, "This approval is routed to someone else."
	case errors.As(err, &domainErr) && domainErr.Code == ontology.CodeInvalidState:
		item.Outcome, item.Message = BatchAlreadyDecided, domainErr.Msg
		if latest, err := s.store.GetApproval(ctx, id, orgID, mode); err == nil {
			item.Approval = &latest
		}
	default:
		item.Outcome, item.Message = BatchFailed, "Could not approve this one. Retry the batch."
	}
	return item
}

// asksForInput reports whether an approval collects answers from the person,
// which a batch cannot give.
func asksForInput(metadata []byte) bool {
	var meta map[string]string
	if err := json.Unmarshal(metadata, &meta); err != nil {
		return true
	}
	if meta["kind"] == "input_request" {
		return true
	}
	raw := meta["input_fields"]
	return raw != "" && raw != "[]" && raw != "null"
}
