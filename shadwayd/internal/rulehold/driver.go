package rulehold

import (
	"context"
	"encoding/json"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rulecheck"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Error codes a held action settles with.
const (
	codeDeclined = "declined"
	codeBadInput = "bad_input"
	codeFailed   = "failed"
)

// Driver runs held actions. It proposes the action to the effect guard,
// which applies the rules again: an ask opens a question for the rule's
// answerer and parks, a hold re-drives at the time the rule allows. Once the
// guard authorizes it, the driver sends the action through the executor
// under the loop's own idempotency key, so a re-drive after a crash cannot
// send it twice.
type Driver struct {
	store *storage.Store
	exec  Executor
}

var _ operation.LoopDriver = (*Driver)(nil)

// NewDriver builds the held action driver over the executor that sends the
// action (the one Holding wraps, never Holding itself).
func NewDriver(store *storage.Store, exec Executor) *Driver {
	return &Driver{store: store, exec: exec}
}

// Kind names the operations this driver runs.
func (d *Driver) Kind() string { return Kind }

// Mode is ModeLoop.
func (d *Driver) Mode() operation.Mode { return operation.ModeLoop }

// Drive waits for the rules, then sends the action.
func (d *Driver) Drive(ctx context.Context, h *operation.Handle) error {
	op := h.Op()
	if op.Status == storage.OpQueued {
		if err := h.Transition(ctx, storage.OpRunning, "checking the workspace's rules"); err != nil {
			return err
		}
	}
	var b holdBounds
	if err := json.Unmarshal(op.Bounds, &b); err != nil || b.Request.Action.Name == "" {
		return h.Settle(ctx, storage.OpFailed, codeBadInput, "The held action could not be read.", nil)
	}
	effs, err := d.store.ListRecentOperationEffects(ctx, op.ID, 1)
	if err != nil {
		return err
	}
	if len(effs) == 0 {
		eff, dec, err := h.ProposeEffect(ctx, proposal(b.Request.Action))
		if err != nil {
			return err
		}
		if !dec.DeferUntil.IsZero() {
			return h.DeferReDrive(ctx, dec.DeferUntil)
		}
		switch dec.Verdict {
		case shadway.Deny:
			why := dec.Explanation
			if why == "" {
				why = "It was not allowed (" + dec.Reason + ")."
			}
			return h.Settle(ctx, storage.OpFailed, codeDeclined, why, nil)
		case shadway.Pause:
			return nil
		}
		effs = []storage.OperationEffect{eff}
	}
	eff := effs[0]
	switch eff.Status {
	case storage.EffectClaimed:
		// Still waiting on the answer.
		return nil
	case storage.EffectDenied:
		return h.Settle(ctx, storage.OpFailed, codeDeclined,
			"Not sent: the person the workspace rule asked declined, or no one answered in time.", nil)
	case storage.EffectResolved:
		if eff.Resolution == storage.ResolutionApplied {
			return h.Settle(ctx, storage.OpCompleted, "", "Sent.", eff.Detail)
		}
		return h.Settle(ctx, storage.OpFailed, codeFailed, "It could not be sent: "+eff.Error, nil)
	}
	return d.send(ctx, h, eff.EffectIndex, b.Request)
}

// send runs the authorized action. A re-drive of an effect already marked
// dispatching sends again under the same key, which the channel dedupes.
func (d *Driver) send(ctx context.Context, h *operation.Handle, idx int, req channel.ExecuteRequest) error {
	if err := h.MarkDispatching(ctx, idx); err != nil {
		return err
	}
	out, err := d.exec.Execute(ctx, req)
	if err != nil {
		return err
	}
	if !out.DeferUntil.IsZero() {
		return h.DeferReDrive(ctx, out.DeferUntil)
	}
	res := out.Result
	if res.Indeterminate {
		return h.SettleEffect(ctx, storage.EffectSettle{EffectIndex: idx, Status: storage.EffectIndeterminate, Error: res.Err})
	}
	resolution, summary, status := storage.ResolutionApplied, "Sent.", storage.OpCompleted
	if res.Operation != nil {
		// An approved email waits in its own operation before it leaves, so
		// a person can still stop it; that operation reports the send.
		summary = "Approved; scheduled to send."
	}
	if !res.OK {
		resolution, summary, status = storage.ResolutionNotApplied, "It could not be sent: "+res.Err, storage.OpFailed
	}
	detail, _ := json.Marshal(res.Output)
	if err := h.SettleEffect(ctx, storage.EffectSettle{EffectIndex: idx, Status: storage.EffectExecuted, MarkExecuted: true, Error: res.Err}); err != nil {
		return err
	}
	if err := h.SettleEffect(ctx, storage.EffectSettle{EffectIndex: idx, Status: storage.EffectResolved, Resolution: resolution, Detail: detail}); err != nil {
		return err
	}
	code := ""
	if status == storage.OpFailed {
		code = codeFailed
	}
	return h.Settle(ctx, status, code, summary, detail)
}

// proposal is the held action as the effect guard judges it: under its own
// name, so the job's grant for it covers it, and described for the rules.
// Spend was charged when the loop authorized it, so the effect reserves
// none.
func proposal(a shadway.Action) operation.EffectProposal {
	progress := "Send " + a.Name
	if a.Name == rulecheck.CallAction {
		progress = "Place a call"
	}
	reason := shadway.ActionQuestion(a)
	if reason == "" {
		reason = progress
	}
	params, _ := json.Marshal(map[string]any{"action": a.Name, "audience": a.Audience})
	return operation.EffectProposal{
		Kind: "send", Params: params,
		Spec:         shadway.ActionSpec{Name: a.Name, Effect: a.Effect},
		ActionParams: a.Params, ParamLabels: a.ParamLabels, Audience: a.Audience,
		Reason: reason, Rules: rulecheck.BuiltIn(a.Name, a.Audience),
		NeedFields: fieldsOf(a), Progress: progress,
	}
}

// fieldsOf is what the person deciding sees: the action and its parameters.
func fieldsOf(a shadway.Action) []byte {
	raw, _ := json.Marshal(map[string]any{"action": a.Name, "params": a.Params, "audience": a.Audience})
	return raw
}
