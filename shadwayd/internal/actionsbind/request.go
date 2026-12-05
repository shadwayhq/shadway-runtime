package actionsbind

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ActionRequest asks a person to widen the job's reach, and RequestKind is
// the operation it runs as.
const (
	ActionRequest = "actions.request"
	RequestKind   = "actions.request"
)

// ErrCodeAlreadyReached: everything asked for is already within the job's
// reach.
const ErrCodeAlreadyReached = "already_within_reach"

// requestBounds is what a request asks for, kept in its operation's bounds.
type requestBounds struct {
	Apps    []string `json:"apps,omitempty"`
	Effects []string `json:"effects,omitempty"`
	Reason  string   `json:"reason"`
}

var effectTypes = []string{"read", "create", "modify", "delete", "send", "commit_money", "change_access", "agree"}

// request places an authority request: an operation that asks a person once
// and, only if they approve, signs an amendment widening the job's reach in
// their name. The model can ask; it can never grant.
func (c *Channel) request(ctx context.Context, j job, ex shadway.Execution) (shadway.Result, error) {
	var b requestBounds
	b.Apps = stringList(ex.Action.Params["apps"])
	b.Effects = stringList(ex.Action.Params["effects"])
	b.Reason, _ = ex.Action.Params["reason"].(string)
	b.Reason = strings.TrimSpace(b.Reason)
	for _, e := range b.Effects {
		if !slices.Contains(effectTypes, e) {
			return refused(channel.ErrCodeInvalidParams), nil
		}
	}
	if b.Reason == "" || len(b.Apps)+len(b.Effects) == 0 {
		return refused(channel.ErrCodeInvalidParams), nil
	}
	if within(j.reach, b) {
		return refused(ErrCodeAlreadyReached), nil
	}
	tm, err := c.store.LoadMandateForTask(ctx, j.taskID)
	if err != nil {
		return shadway.Result{}, err
	}
	bounds, err := json.Marshal(b)
	if err != nil {
		return shadway.Result{}, fmt.Errorf("actionsbind: encode request: %w", err)
	}
	op, _, err := c.store.ClaimOperation(ctx, storage.NewOperation{
		ExecutionKey: ex.IdempotencyKey, OrgID: tm.OrgID, Mode: tm.Mode,
		TaskID: j.taskID, MandateID: tm.MandateID, AgentID: tm.AgentID,
		Kind: RequestKind, RunMode: storage.RunModeLoop, Objective: truncate(b.Reason, 2000),
		Bounds: bounds, RequestHash: hashOf(bounds),
		ParentOperationID: ex.ParentOperationID, OriginInvocationID: ex.OriginInvocationID,
	})
	if err != nil {
		return shadway.Result{}, err
	}
	return shadway.Result{
		OK:     true,
		Output: map[string]any{"operation": op.ID, "status": op.Status},
		OutputLabels: map[string]shadway.SecurityLabel{
			"operation": trusted(), "status": trusted(),
		},
		Operation: &shadway.OperationPlacement{ID: op.ID, Kind: ActionRequest, Status: op.Status},
	}, nil
}

// within reports whether a request asks for nothing the reach lacks.
func within(r *gen.Reach, b requestBounds) bool {
	if r == nil {
		return false
	}
	for _, a := range b.Apps {
		if !slices.Contains(r.Apps, a) {
			return false
		}
	}
	for _, e := range b.Effects {
		if !slices.Contains(r.Effects, gen.RecipeEffectType(e)) {
			return false
		}
	}
	return true
}

// Amender signs a mandate amendment in a person's name.
type Amender interface {
	CreateMandateAmendment(ctx context.Context, orgID, mode, actorID, mandateID string, n service.NewMandateAmendment) (storage.Amendment, error)
}

// RequestDriver runs authority requests: it asks a person once, and when
// they approve, widens the job's reach with an amendment they authorized.
// Apps not connected when the person answers are left out, since a job can
// reach only connected apps; connecting one is a workspace change the person
// makes where apps are connected.
type RequestDriver struct {
	store   *storage.Store
	amender Amender
}

var _ operation.LoopDriver = (*RequestDriver)(nil)

// NewRequestDriver builds the authority request driver.
func NewRequestDriver(store *storage.Store, amender Amender) *RequestDriver {
	return &RequestDriver{store: store, amender: amender}
}

// Kind names the operations this driver runs.
func (d *RequestDriver) Kind() string { return RequestKind }

// Mode is ModeLoop.
func (d *RequestDriver) Mode() operation.Mode { return operation.ModeLoop }

// Drive asks, waits, and acts on the answer.
func (d *RequestDriver) Drive(ctx context.Context, h *operation.Handle) error {
	op := h.Op()
	if op.Status == storage.OpQueued {
		if err := h.Transition(ctx, storage.OpRunning, "asking"); err != nil {
			return err
		}
	}
	var b requestBounds
	if err := json.Unmarshal(op.Bounds, &b); err != nil {
		return h.Settle(ctx, storage.OpFailed, string(recipe.CodeBadInput), "The request could not be read.", nil)
	}
	needs, err := d.store.ListOperationNeeds(ctx, op.ID, 10, nil, nil)
	if err != nil {
		return err
	}
	connected, err := d.connected(ctx, op.OrgID, op.Mode)
	if err != nil {
		return err
	}
	missing := slices.DeleteFunc(slices.Clone(b.Apps), func(a string) bool { return slices.Contains(connected, a) })
	if len(needs) == 0 {
		fields, err := json.Marshal(map[string]any{"kind": "authority", "apps": b.Apps, "effects": b.Effects, "reason": b.Reason, "connect": missing})
		if err != nil {
			return err
		}
		_, err = h.RequestInput(ctx, operation.NeedRequest{Kind: storage.NeedApproval, Question: question(b, missing), Fields: fields})
		return err
	}
	need := needs[0]
	switch need.Status {
	case storage.NeedPending:
		return nil
	case storage.NeedAnswered:
	default:
		return h.Settle(ctx, storage.OpFailed, string(recipe.CodeRejected), "No one answered the request, so the job's reach is unchanged.", nil)
	}
	var decision struct {
		Approved  bool   `json:"approved"`
		DecidedBy string `json:"decided_by"`
	}
	_ = json.Unmarshal(need.Decision, &decision)
	if !decision.Approved || decision.DecidedBy == "" {
		return h.Settle(ctx, storage.OpFailed, string(recipe.CodeRejected), "The request was declined, so the job's reach is unchanged.", nil)
	}
	// An app nobody has connected waits for someone to connect it; connecting
	// it resumes this request, which grants it then.
	if len(missing) > 0 {
		if err := d.store.WaitForApp(ctx, op.ID, op.OrgID, op.Mode, missing[0], storage.AppWaitConnect); err != nil {
			return err
		}
		return h.Park(ctx, storage.OpPaused, fmt.Sprintf("Approved. Waiting for someone to connect %s; the job can use it once it is connected.", missing[0]))
	}
	granted, err := d.widen(ctx, op, b, decision.DecidedBy)
	if err != nil {
		var conflict *service.AmendmentConflictError
		if errors.As(err, &conflict) {
			// The authority moved while this ran; the next drive reads it again.
			return err
		}
		return h.Settle(ctx, storage.OpFailed, string(recipe.CodeUnavailable), "The job's reach could not be changed: "+err.Error(), nil)
	}
	outcome, _ := json.Marshal(granted)
	return h.Settle(ctx, storage.OpCompleted, "", summary(granted), outcome)
}

// widen signs an amendment adding what was approved to the job's reach, in
// the approver's name.
func (d *RequestDriver) widen(ctx context.Context, op storage.Operation, b requestBounds, actorID string) (requestBounds, error) {
	head, err := d.store.GetMandate(ctx, op.MandateID, op.OrgID, op.Mode)
	if err != nil {
		return requestBounds{}, err
	}
	var authority gen.Authority
	if err := json.Unmarshal(head.Authority, &authority); err != nil {
		return requestBounds{}, fmt.Errorf("actionsbind: decode authority: %w", err)
	}
	connected, err := d.connected(ctx, op.OrgID, op.Mode)
	if err != nil {
		return requestBounds{}, err
	}
	reach := gen.Reach{Apps: []string{}, Effects: []gen.RecipeEffectType{}}
	if authority.Reach != nil {
		reach = *authority.Reach
	}
	granted := requestBounds{Reason: b.Reason}
	for _, a := range b.Apps {
		if slices.Contains(connected, a) && !slices.Contains(reach.Apps, a) {
			reach.Apps = append(reach.Apps, a)
			granted.Apps = append(granted.Apps, a)
		}
	}
	for _, e := range b.Effects {
		if !slices.Contains(reach.Effects, gen.RecipeEffectType(e)) {
			reach.Effects = append(reach.Effects, gen.RecipeEffectType(e))
			granted.Effects = append(granted.Effects, e)
		}
	}
	if len(granted.Apps)+len(granted.Effects) == 0 {
		return granted, nil
	}
	authority.Reach = &reach
	// A job that could change no app gains the actions capabilities with its
	// first app; its agent was created able to hold them.
	if len(reach.Apps) > 0 {
		caps := derefStrings(authority.Capabilities)
		for _, name := range Granted {
			if !slices.Contains(caps, name) {
				caps = append(caps, name)
			}
		}
		authority.Capabilities = &caps
	}
	_, err = d.amender.CreateMandateAmendment(ctx, op.OrgID, op.Mode, actorID, op.MandateID, service.NewMandateAmendment{
		Authority: authority, Reason: "The job asked: " + b.Reason, ExpectedVersion: int(head.AuthorityVersion),
	})
	return granted, err
}

func (d *RequestDriver) connected(ctx context.Context, orgID, mode string) ([]string, error) {
	conns, err := d.store.ListConnections(ctx, orgID, mode, "", nil, "", 200)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, c := range conns {
		if c.Status == "active" && !slices.Contains(out, c.ConnectorID) {
			out = append(out, c.ConnectorID)
		}
	}
	return out, nil
}

// question is what the person is asked, in plain words. Apps nobody has
// connected yet are named, since approving means someone connects them.
func question(b requestBounds, missing []string) string {
	var parts []string
	if len(b.Apps) > 0 {
		parts = append(parts, "use "+strings.Join(b.Apps, ", "))
	}
	if len(b.Effects) > 0 {
		parts = append(parts, "make these kinds of change: "+strings.Join(b.Effects, ", "))
	}
	q := fmt.Sprintf("Let this job %s? It says: %s", strings.Join(parts, " and "), b.Reason)
	if len(missing) > 0 {
		q += fmt.Sprintf(" Nobody has connected %s yet; if you approve, connect it and the job gets it then.", strings.Join(missing, ", "))
	}
	return q
}

func summary(g requestBounds) string {
	if len(g.Apps)+len(g.Effects) == 0 {
		return "Approved, but nothing new was added: the apps asked for are not connected."
	}
	var parts []string
	if len(g.Apps) > 0 {
		parts = append(parts, "can now use "+strings.Join(g.Apps, ", "))
	}
	if len(g.Effects) > 0 {
		parts = append(parts, "can now make these kinds of change: "+strings.Join(g.Effects, ", "))
	}
	return "Approved. The job " + strings.Join(parts, " and ") + "."
}

func stringList(v any) []string {
	var out []string
	switch v := v.(type) {
	case []any:
		for _, s := range v {
			if s, ok := s.(string); ok && strings.TrimSpace(s) != "" && !slices.Contains(out, s) {
				out = append(out, strings.TrimSpace(s))
			}
		}
	case []string:
		for _, s := range v {
			if strings.TrimSpace(s) != "" && !slices.Contains(out, s) {
				out = append(out, strings.TrimSpace(s))
			}
		}
	}
	return out
}

func derefStrings(p *[]string) []string {
	if p == nil {
		return nil
	}
	return slices.Clone(*p)
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func hashOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
