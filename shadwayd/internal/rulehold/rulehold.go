// Package rulehold applies the workspace's rules to Shadway's own messages
// and calls, the actions a job sends straight from its loop. A rule that asks
// first, or holds a call until an hour it allows, turns the action into an
// operation the job keeps working beside: it waits for the answer (or the
// hour), then sends the action exactly as the job's gateway authorized it,
// and wakes the job with the result. A rule that says never refuses it.
//
// App writes and website steps already run inside operations, whose effect
// guard applies the same rules to each change.
package rulehold

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/gateway"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rulecheck"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Kind is the operation a held action runs as.
const Kind = "rules.hold"

// ErrCodeRuleRefused is the result code of an action a never rule stops.
const ErrCodeRuleRefused = "rule_refused"

// Executor runs an authorized action against its channel.
type Executor interface {
	Execute(ctx context.Context, req channel.ExecuteRequest) (channel.ExecuteOutcome, error)
}

// Checker applies the workspace's rules to one change.
type Checker interface {
	Check(ctx context.Context, req rulecheck.Request) (rulecheck.Result, error)
	Remember(ctx context.Context, orgID, mode string, addresses []string) error
}

// Holding is the executor a job's loop runs actions through. It applies the
// rules to Shadway's own messages and calls and hands everything else, and
// every message or call no rule stops, to the executor it wraps.
type Holding struct {
	inner Executor
	store *storage.Store
	rules Checker
	clock shadway.Clock
}

var _ Executor = (*Holding)(nil)

// New wraps inner with the workspace's rules.
func New(inner Executor, store *storage.Store, rules Checker, clock shadway.Clock) *Holding {
	return &Holding{inner: inner, store: store, rules: rules, clock: clock}
}

// holdBounds is a held action, kept in its operation's bounds: the request
// exactly as the job's gateway authorized it. It carries no secret; the
// executor resolves credentials when the action is sent.
type holdBounds struct {
	Request channel.ExecuteRequest `json:"request"`
}

// holdable reports whether an action is one of Shadway's own messages or
// calls, which run outside any operation's effect guard.
func holdable(name string) bool {
	return name == rulecheck.CallAction || slices.Contains(rulecheck.MessageActions, name)
}

// Execute applies the rules to a message or call and runs, holds or refuses
// it.
func (h *Holding) Execute(ctx context.Context, req channel.ExecuteRequest) (channel.ExecuteOutcome, error) {
	a := req.Action
	if req.Decision.Verdict != shadway.Allow || !holdable(a.Name) {
		return h.inner.Execute(ctx, req)
	}
	taskID := recipebind.TaskIDFromKey(req.IdempotencyKey)
	if taskID == "" {
		return h.inner.Execute(ctx, req)
	}
	tm, err := h.store.LoadMandateForTask(ctx, taskID)
	if errors.Is(err, storage.ErrNotFound) {
		return h.inner.Execute(ctx, req)
	}
	if err != nil {
		return channel.ExecuteOutcome{}, err
	}
	res, err := h.rules.Check(ctx, rulecheck.Request{
		OrgID: tm.OrgID, Mode: tm.Mode, TaskID: taskID, Effect: *rulecheck.BuiltIn(a.Name, a.Audience),
		AmountMinor: gateway.ActionAmountMinor(a), At: h.clock.Now(),
	})
	if err != nil {
		return channel.ExecuteOutcome{}, fmt.Errorf("rulehold: check rules: %w", err)
	}
	ruling := res.Ruling
	switch {
	case ruling.Runs():
		if err := h.rules.Remember(ctx, tm.OrgID, tm.Mode, res.FirstContacts); err != nil {
			return channel.ExecuteOutcome{}, err
		}
		return h.inner.Execute(ctx, req)
	case ruling.Outcome == rules.Never && !ruling.Waits():
		if err := h.store.RecordRuleDecision(ctx, tm.OrgID, tm.Mode, storage.RuleDecision{
			RuleID: ruling.Rule.ID, TaskID: taskID, Outcome: storage.RuleRefused, Summary: a.Name,
		}); err != nil {
			return channel.ExecuteOutcome{}, err
		}
		return refused("A workspace rule says Shadway never does this. " + rules.InsteadText(*ruling.Rule)), nil
	}
	// An action carrying one-shot or protected values cannot wait: they are
	// materialized only for the call the loop makes now.
	if req.EphemeralInputRef != "" || len(a.ProtectedDisclosures) > 0 || len(a.PendingProtectedDisclosures) > 0 {
		return refused("A workspace rule asks someone before this, and it carries protected details that can't wait for the answer. Ask the person directly."), nil
	}
	return h.hold(ctx, tm, taskID, req, ruling)
}

// hold places the operation the action waits in. The loop's key makes a
// replayed placement find the same operation.
func (h *Holding) hold(ctx context.Context, tm storage.TaskMandate, taskID string, req channel.ExecuteRequest, ruling rules.Ruling) (channel.ExecuteOutcome, error) {
	bounds, err := json.Marshal(holdBounds{Request: req})
	if err != nil {
		return channel.ExecuteOutcome{}, fmt.Errorf("rulehold: encode bounds: %w", err)
	}
	sum := sha256.Sum256(bounds)
	waiting := "Waiting for an answer: a workspace rule asks someone before this."
	if ruling.Waits() {
		waiting = waitingText(req.Action, ruling.Until)
	}
	op, _, err := h.store.ClaimOperation(ctx, storage.NewOperation{
		ExecutionKey: req.IdempotencyKey, OrgID: tm.OrgID, Mode: tm.Mode,
		TaskID: taskID, MandateID: tm.MandateID, AgentID: tm.AgentID,
		Kind: Kind, RunMode: storage.RunModeLoop, Objective: req.Action.Name,
		Bounds: bounds, RequestHash: hex.EncodeToString(sum[:]),
	})
	if err != nil {
		return channel.ExecuteOutcome{}, err
	}
	trusted := shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic}
	return channel.ExecuteOutcome{Result: shadway.Result{
		OK:     true,
		Output: map[string]any{"operation": op.ID, "status": op.Status, "waiting": waiting},
		OutputLabels: map[string]shadway.SecurityLabel{
			"operation": trusted, "status": trusted, "waiting": trusted,
		},
		Operation: &shadway.OperationPlacement{ID: op.ID, Kind: Kind, Status: op.Status},
	}}, nil
}

// waitingText says when a held action will go ahead, in the time zone of the
// rule's window, so a call held overnight reads "Calling (312) 555-0147 at
// 8:00 AM CDT" instead of going quiet until then.
func waitingText(a shadway.Action, until time.Time) string {
	at := until.Format("3:04 PM MST")
	if a.Name == rulecheck.CallAction && len(a.Audience) > 0 {
		return "Calling " + shadway.ReadableAddress(a.Audience[0]) + " at " + at + ", when the workspace's calling hours allow it."
	}
	return "Waiting until " + at + ", when the workspace's rules allow it."
}

func refused(why string) channel.ExecuteOutcome {
	return channel.ExecuteOutcome{Result: shadway.Result{
		OK: false, Err: ErrCodeRuleRefused, Output: map[string]any{"reason": why},
		OutputLabels: map[string]shadway.SecurityLabel{
			"reason": {Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic},
		},
	}}
}
