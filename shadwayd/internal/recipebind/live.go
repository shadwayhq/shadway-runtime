package recipebind

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// EffectKind is the kind every recipe write is recorded under in the effect
// ledger. The gateway judges each write by its own action name
// ("<capability>/<step>"), not by this kind.
const EffectKind = "recipe.write"

// liveIO performs a firing's side effects against its leased operation.
type liveIO struct {
	d       *Driver
	h       *operation.Handle
	led     *journalLedger
	firing  storage.RecipeFiring
	capName string
	// nest is where the firing sits in a tree of actions using actions.
	nest nesting
	// effects are the write effects already claimed, by journal seq, oldest
	// attempt first.
	effects map[int][]storage.OperationEffect
}

var _ sideIO = (*liveIO)(nil)

func (l *liveIO) now() time.Time { return l.d.clock.Now().UTC() }

func (l *liveIO) fence() storage.OpFence { return storage.OpFence{Token: l.h.LeaseToken()} }

// loadEffects indexes the operation's recipe effects by the journal seq they
// were claimed for, so a takeover finds the effect of a write it is replaying
// instead of claiming a second one.
func (l *liveIO) loadEffects(ctx context.Context) error {
	effs, err := l.d.store.ListRecentOperationEffects(ctx, l.h.Op().ID, 100000)
	if err != nil {
		return err
	}
	l.effects = map[int][]storage.OperationEffect{}
	for i := len(effs) - 1; i >= 0; i-- { // oldest first
		eff := effs[i]
		if eff.Kind != EffectKind {
			continue
		}
		var p struct {
			Seq int `json:"recipe_seq"`
		}
		if json.Unmarshal(eff.Params, &p) != nil || p.Seq == 0 {
			continue
		}
		l.effects[p.Seq] = append(l.effects[p.Seq], eff)
	}
	return nil
}

// checkRunnable stops a firing whose operation was canceled or whose mandate
// no longer authorizes work, before any call leaves the process.
func (l *liveIO) checkRunnable(ctx context.Context) *halt {
	if l.h.Stopped() {
		return &halt{stop: true}
	}
	auth, err := l.h.Authority(ctx)
	if err != nil {
		return ioHalt(err)
	}
	if !auth.Runnable {
		if auth.Revoked {
			return failf(recipe.CodeRejected, "The job this firing runs under was canceled or has expired.")
		}
		return &halt{stop: true}
	}
	return nil
}

// connector resolves a step's connector and opens its connection, after the
// caller has checked the firing may act.
func (l *liveIO) connector(ctx context.Context, spec *recipe.ConnectorSpec) (recipe.Connector, recipe.Connection, *halt) {
	if spec == nil || spec.Connector == "" {
		return nil, recipe.Connection{}, failf(recipe.CodeBadInput, "The step names no connected app.")
	}
	if l.d.connectors == nil || l.d.connections == nil {
		return nil, recipe.Connection{}, failf(recipe.CodeNotConfigured, "Connected apps are not set up on this deployment.")
	}
	c, ok := l.d.connectors.Get(spec.Connector)
	if !ok {
		return nil, recipe.Connection{}, failf(recipe.CodeNotConfigured, "%s is not available on this deployment.", spec.Connector)
	}
	conn, err := l.d.connections.Open(ctx, ConnectionRequest{
		OrgID: l.firing.OrgID, Mode: l.firing.Mode, ConnectorID: spec.Connector, Connection: spec.Connection,
	})
	if err != nil {
		return nil, recipe.Connection{}, &halt{code: codeOr(err, recipe.CodeUnavailable), message: fmt.Sprintf("The %s connection could not be opened: %v", spec.Connector, err)}
	}
	return c, conn, nil
}

func (l *liveIO) read(ctx context.Context, n recipe.Node, req recipe.Request) (recipe.Response, *halt) {
	if h := l.checkRunnable(ctx); h != nil {
		return recipe.Response{}, h
	}
	c, conn, h := l.connector(ctx, n.Connector)
	if h != nil {
		if h.code == recipe.CodeNeedsReconnect {
			return recipe.Response{}, l.awaitReconnect(ctx, n.Connector.Connector)
		}
		return recipe.Response{}, h
	}
	resp, err := c.Do(ctx, conn, req)
	if err != nil {
		code := codeOr(err, recipe.CodeUnavailable)
		if l.signedOut(ctx, code, n.Connector) {
			return recipe.Response{}, l.awaitReconnect(ctx, n.Connector.Connector)
		}
		return recipe.Response{}, &halt{code: code, message: fmt.Sprintf("Step %q could not read from %s: %v", n.ID, n.Connector.Connector, err)}
	}
	return resp, nil
}

// signedOut reports whether a step's refusal came from the app's sign-in
// having stopped working. The connection is marked when the app refuses its
// credentials, so asking for it again tells the two apart.
func (l *liveIO) signedOut(ctx context.Context, code recipe.Code, spec *recipe.ConnectorSpec) bool {
	if code != recipe.CodeRejected || spec == nil || l.d.connections == nil {
		return false
	}
	_, err := l.d.connections.Open(ctx, ConnectionRequest{
		OrgID: l.firing.OrgID, Mode: l.firing.Mode, ConnectorID: spec.Connector, Connection: spec.Connection,
	})
	return codeOr(err, "") == recipe.CodeNeedsReconnect
}

// awaitReconnect pauses the firing until someone reconnects the app. The
// operation waits on the app; reconnecting it resumes the operation, and the
// firing replays its journal and goes on from the step that stopped. A write
// that stopped here was recorded as not sent, so it is tried again, once.
func (l *liveIO) awaitReconnect(ctx context.Context, connector string) *halt {
	if err := l.led.flush(ctx); err != nil {
		return ioHalt(err)
	}
	op := l.h.Op()
	if err := l.d.store.WaitForApp(ctx, op.ID, op.OrgID, op.Mode, connector, storage.AppWaitReconnect); err != nil {
		return ioHalt(err)
	}
	summary := fmt.Sprintf("Paused: %s needs reconnecting. Nothing was sent twice; this picks up where it left off once someone reconnects it.", connector)
	if err := l.h.Park(ctx, storage.OpPaused, summary); err != nil {
		return ioHalt(err)
	}
	return parked()
}

// write takes one write through the effect ledger: propose (the gateway
// judges this step's own effect), dispatch once, settle. A write found
// mid-dispatch after a crash is verified, never sent again; one that
// verifiably did not land, or whose target was unavailable, is tried again
// under the same idempotency key, up to the attempt limit.
func (l *liveIO) write(ctx context.Context, c writeCall) (stepDoc, *halt) {
	for {
		attempts := l.effects[c.seq]
		var eff storage.OperationEffect
		have := len(attempts) > 0
		if have {
			eff = attempts[len(attempts)-1]
		}
		if !have || (eff.Status == storage.EffectResolved && eff.Resolution == storage.ResolutionNotApplied) {
			if have {
				code, msg := splitEffectError(eff.Error)
				// A write stopped because the app needed reconnecting is
				// tried again once the firing resumes.
				if !retryable(code) && code != recipe.CodeNeedsReconnect {
					return stepDoc{}, failf(code, "Step %q did not go through: %s", c.node.ID, msg)
				}
				if len(attempts) >= l.d.limits.MaxWriteAttempts {
					return stepDoc{}, failf(code, "Step %q did not go through after %d tries: %s", c.node.ID, len(attempts), msg)
				}
			}
			next, h := l.propose(ctx, c)
			if h != nil {
				return stepDoc{}, h
			}
			l.effects[c.seq] = append(attempts, next)
			eff = next
		}
		switch eff.Status {
		case storage.EffectClaimed:
			// Waiting on a decision. The need parked the operation; if it is
			// driven anyway, look again shortly rather than spin.
			return stepDoc{}, l.deferUntil(ctx, l.now().Add(time.Minute))
		case storage.EffectDenied:
			return stepDoc{}, failf(recipe.CodeRejected, "%s", deniedMessage(c.node.ID, eff.GuardReason))
		case storage.EffectAuthorized:
			doc, h, retry := l.dispatch(ctx, c, eff, len(l.effects[c.seq]))
			if !retry {
				return doc, h
			}
		case storage.EffectDispatching, storage.EffectExecuted, storage.EffectIndeterminate:
			doc, h, retry := l.reconcile(ctx, c, eff)
			if !retry {
				return doc, h
			}
		case storage.EffectResolved:
			switch eff.Resolution {
			case storage.ResolutionApplied:
				return l.appliedDoc(c, eff.Detail), nil
			case storage.ResolutionUnknown:
				return stepDoc{}, failf(recipe.CodeUnknownOutcome, "Shadway could not tell whether step %q went through.", c.node.ID)
			}
		default:
			return stepDoc{}, failf(recipe.CodeUnavailable, "Step %q is in an unexpected state %q.", c.node.ID, eff.Status)
		}
	}
}

// propose claims one attempt at a write through the deterministic guard. The
// firing's reads are journaled first, so the values a person approves are the
// values a takeover dispatches.
func (l *liveIO) propose(ctx context.Context, c writeCall) (storage.OperationEffect, *halt) {
	if h := l.checkRunnable(ctx); h != nil {
		return storage.OperationEffect{}, h
	}
	if !l.h.GuardEnabled() {
		return storage.OperationEffect{}, failf(recipe.CodeNotConfigured, "The effect gate is not set up on this deployment, so step %q cannot write.", c.node.ID)
	}
	if err := l.led.flush(ctx); err != nil {
		return storage.OperationEffect{}, ioHalt(err)
	}
	eff, dec, err := l.h.ProposeEffect(ctx, l.proposal(c))
	if err != nil {
		return storage.OperationEffect{}, ioHalt(err)
	}
	if !dec.DeferUntil.IsZero() {
		return storage.OperationEffect{}, l.deferUntil(ctx, dec.DeferUntil)
	}
	switch dec.Verdict {
	case shadway.Deny:
		if dec.Explanation != "" {
			return storage.OperationEffect{}, failf(recipe.CodeRejected, "Step %q: %s", c.node.ID, dec.Explanation)
		}
		return storage.OperationEffect{}, failf(recipe.CodeRejected, "%s", deniedMessage(c.node.ID, dec.Reason))
	case shadway.Pause:
		return storage.OperationEffect{}, parked()
	}
	return eff, nil
}

// proposal is the effect a write step asks for. The gateway sees the step's
// own action name, effect class, effect type, parameters, and amount, and the
// action the job was granted as the grant that covers it. Whether an allowed
// write still asks first is the workspace rules' decision, never the
// action's.
func (l *liveIO) proposal(c writeCall) operation.EffectProposal {
	n := c.node
	connector, object := "", c.req.Object
	if n.Connector != nil {
		connector = n.Connector.Connector
	}
	effectType := n.Effect()
	params := map[string]any{"connector": connector, "object": object, "operation": c.req.Operation, "effect_type": string(effectType)}
	var fields []string
	for key, group := range c.req.Params {
		if m, ok := group.(map[string]any); ok {
			for field, v := range m {
				params[field] = v
				fields = append(fields, key+"."+field)
			}
			continue
		}
		params[key] = group
	}
	audit, _ := json.Marshal(map[string]any{
		"node": n.ID, "recipe_seq": c.seq, "scope": c.scope, "connector": connector, "object": object,
		"operation": c.req.Operation, "effect_type": effectType, "fields": sortedStrings(fields), "compensates": c.compensates,
	})
	verb := c.req.Operation
	if c.compensates != "" {
		verb = "undo " + c.compensates + " with " + verb
	}
	reason := fmt.Sprintf("%s %s in %s (step %q of %s)", verb, object, connector, n.ID, l.capName)
	card, _ := json.Marshal(map[string]any{
		"capability": l.capName, "node": n.ID, "connector": connector, "object": object,
		"operation": c.req.Operation, "effect_type": effectType, "values": c.req.Params, "compensates": c.compensates,
	})
	return operation.EffectProposal{
		Kind: EffectKind, Params: audit, AmountMinor: c.amountMinor,
		Spec: shadway.ActionSpec{
			Name: l.effectName(n), Description: reason,
			Effect: shadway.ActionEffect(effectOf(n)),
		},
		ActionParams: params, Reason: reason, GrantedBy: l.nest.grant(l.capName),
		NeedFields: card, Progress: fmt.Sprintf("Step %q: %s", n.ID, reason),
		Rules: l.ruleEffect(connector, object, c.req, params, effectType),
	}
}

// ruleEffect describes a write for the workspace's rules from the app's
// manifest: which parameters reach people, and for an event, when it starts
// and whose calendar it is on. A write the manifest does not describe still
// names its app and kind of change.
func (l *liveIO) ruleEffect(connector, object string, req recipe.Request, params map[string]any, effectType recipe.EffectType) *rules.Effect {
	var facts recipe.OperationFacts
	if l.d.facts != nil {
		operation, _ := params["operation"].(string)
		facts, _ = l.d.facts(connector, object, req.Operation, operation)
	}
	out := &rules.Effect{App: connector, Activities: rules.ActivitiesOf(string(effectType), facts.EventStart != "")}
	for _, key := range sortedKeys(facts.Recipients) {
		out.Addresses = append(out.Addresses, rules.AddressesIn(params[key])...)
	}
	if facts.Calendar != "" {
		calendar, _ := params[facts.Calendar].(string)
		out.Calendars = []string{calendar}
	}
	if facts.EventStart != "" {
		zone, _ := params[facts.EventZone].(string)
		if start, ok := rules.StartIn(params[facts.EventStart], zone); ok {
			out.Start = &start
		}
	}
	return out
}

// effectName is the action name the gateway judges a write step as. A firing
// covered by its own grant names it under the action ("billing.refund/pay").
// One covered by another grant (actions.run, for an action a job found or an
// app's own tool) names it under that grant, so the gateway looks for the
// grant the mandate holds: "actions.run/drive.upload/step". The step and the
// action stay in the name for the record.
func (l *liveIO) effectName(n recipe.Node) string {
	grant := l.nest.grant(l.capName)
	if grant == l.capName {
		return l.capName + "/" + n.ID
	}
	return grant + "/" + l.capName + "/" + n.ID
}

func effectOf(n recipe.Node) recipe.Effect {
	if n.Type == recipe.NodeUndo {
		if n.Write != nil && n.Write.Effect == recipe.EffectIrreversible {
			return recipe.EffectIrreversible
		}
		return recipe.EffectWrite
	}
	return n.WriteEffect()
}

// dispatch sends an authorized write exactly once. retry reports that the
// attempt verifiably did not land and another may be proposed now.
func (l *liveIO) dispatch(ctx context.Context, c writeCall, eff storage.OperationEffect, attempt int) (stepDoc, *halt, bool) {
	connSpec := c.node.Connector
	conn, cn, h := l.connector(ctx, connSpec)
	if h != nil {
		if h.err != nil {
			return stepDoc{}, h, false
		}
		// Nothing was sent: record the attempt as not applied so the ledger
		// holds no authorized effect that never went out.
		if _, err := l.d.store.MarkRecipeWriteDispatching(ctx, l.h.Op().ID, l.fence(), eff.EffectIndex, l.now(), l.led.take()); err != nil {
			return stepDoc{}, ioHalt(err), false
		}
		if err := l.complete(ctx, c, eff.EffectIndex, false, storage.ResolutionNotApplied, nil, effectError(h.code, h.message)); err != nil {
			return stepDoc{}, ioHalt(err), false
		}
		l.markNotApplied(c.seq, effectError(h.code, h.message))
		if h.code == recipe.CodeNeedsReconnect {
			return stepDoc{}, l.awaitReconnect(ctx, connSpec.Connector), false
		}
		if retryable(h.code) && attempt < l.d.limits.MaxWriteAttempts {
			return stepDoc{}, l.deferUntil(ctx, l.now().Add(backoff(attempt))), false
		}
		return stepDoc{}, h, false
	}
	if _, err := l.d.store.MarkRecipeWriteDispatching(ctx, l.h.Op().ID, l.fence(), eff.EffectIndex, l.now(), l.led.take()); err != nil {
		return stepDoc{}, ioHalt(err), false
	}
	req := c.req
	req.IdempotencyKey = l.writeKey(c)
	resp, err := conn.Do(ctx, cn, req)
	if ctx.Err() != nil {
		// The drive is ending (a lost lease, a shutdown) with the write in
		// flight. Its outcome is unknown and the effect stays dispatching, so
		// whoever drives next verifies it instead of sending it again.
		return stepDoc{}, ioHalt(ctx.Err()), false
	}
	// Only a coded refusal proves a write did not land; any other error (a
	// dropped connection, a timeout) leaves the outcome unknown.
	code := codeOr(err, recipe.CodeUnknownOutcome)
	switch {
	case err == nil && !resp.Indeterminate:
		doc := l.appliedDoc(c, mustMarshal(resp.Output))
		if err := l.complete(ctx, c, eff.EffectIndex, false, storage.ResolutionApplied, resp.Output, ""); err != nil {
			return stepDoc{}, ioHalt(err), false
		}
		return doc, nil, false
	case err == nil || code == recipe.CodeUnknownOutcome:
		return l.verifyOutcome(ctx, c, eff, conn, cn, resp)
	default:
		if l.signedOut(ctx, code, connSpec) {
			code = recipe.CodeNeedsReconnect
		}
		if cerr := l.complete(ctx, c, eff.EffectIndex, false, storage.ResolutionNotApplied, nil, effectError(code, err.Error())); cerr != nil {
			return stepDoc{}, ioHalt(cerr), false
		}
		l.markNotApplied(c.seq, effectError(code, err.Error()))
		if code == recipe.CodeNeedsReconnect {
			return stepDoc{}, l.awaitReconnect(ctx, connSpec.Connector), false
		}
		if retryable(code) && attempt < l.d.limits.MaxWriteAttempts {
			return stepDoc{}, l.deferUntil(ctx, l.now().Add(backoff(attempt))), false
		}
		return stepDoc{}, failf(code, "Step %q did not go through: %v", c.node.ID, err), false
	}
}

// reconcile settles a write left mid-dispatch by a crash: its outcome is
// unknown, so it is verified against the target and never sent blind.
func (l *liveIO) reconcile(ctx context.Context, c writeCall, eff storage.OperationEffect) (stepDoc, *halt, bool) {
	conn, cn, h := l.connector(ctx, c.node.Connector)
	if h != nil {
		if h.err != nil {
			return stepDoc{}, h, false
		}
		if h.code == recipe.CodeNeedsReconnect {
			return stepDoc{}, l.awaitReconnect(ctx, c.node.Connector.Connector), false
		}
		return stepDoc{}, l.deferUntil(ctx, l.now().Add(backoff(1))), false
	}
	return l.verifyOutcome(ctx, c, eff, conn, cn, recipe.Response{})
}

// verifyOutcome resolves an unknown outcome by reading the target. A read
// that fails leaves the effect unresolved and looks again later.
func (l *liveIO) verifyOutcome(ctx context.Context, c writeCall, eff storage.OperationEffect, conn recipe.Connector, cn recipe.Connection, prior recipe.Response) (stepDoc, *halt, bool) {
	req := c.req
	req.IdempotencyKey = l.writeKey(c)
	obs, err := conn.Verify(ctx, cn, req, prior)
	if err != nil {
		return stepDoc{}, l.deferUntil(ctx, l.now().Add(backoff(1))), false
	}
	if obs.Applied {
		doc := l.appliedDoc(c, mustMarshal(obs.Fields))
		if err := l.complete(ctx, c, eff.EffectIndex, true, storage.ResolutionApplied, obs.Fields, ""); err != nil {
			return stepDoc{}, ioHalt(err), false
		}
		return doc, nil, false
	}
	if err := l.complete(ctx, c, eff.EffectIndex, true, storage.ResolutionNotApplied, nil,
		effectError(recipe.CodeUnknownOutcome, "verified not applied")); err != nil {
		return stepDoc{}, ioHalt(err), false
	}
	l.markNotApplied(c.seq, effectError(recipe.CodeUnknownOutcome, "verified not applied"))
	return stepDoc{}, nil, true
}

// markNotApplied mirrors a resolved, not-applied attempt into the in-memory
// index, so the write loop decides the next attempt from what was recorded.
func (l *liveIO) markNotApplied(seq int, errText string) {
	attempts := l.effects[seq]
	if len(attempts) == 0 {
		return
	}
	last := &attempts[len(attempts)-1]
	last.Status, last.Resolution, last.Error = storage.EffectResolved, storage.ResolutionNotApplied, errText
}

// complete resolves the write and, when it landed, journals its step in the
// same transaction.
func (l *liveIO) complete(ctx context.Context, c writeCall, effectIndex int, indeterminate bool, resolution string, output map[string]any, errText string) error {
	out := storage.RecipeWriteOutcome{
		EffectIndex: effectIndex, Indeterminate: indeterminate, Resolution: resolution,
		Detail: mustMarshal(output), Error: errText, Steps: l.led.take(),
	}
	if resolution == storage.ResolutionApplied {
		doc := l.appliedDoc(c, out.Detail)
		raw := mustMarshal(doc)
		idx := effectIndex
		out.Steps = append(out.Steps, storage.RecipeStep{
			Seq: c.seq, NodeID: c.node.ID, Scope: c.scope, Kind: storage.RecipeStepWrite, Output: raw, EffectIndex: &idx,
		})
		if id, ok := output["id"]; ok && c.node.Connector != nil {
			out.Written = mustMarshal(map[string]any{
				"connector": c.node.Connector.Connector, "object": c.req.Object, "id": id,
			})
		}
	}
	if _, err := l.d.store.CompleteRecipeWrite(ctx, l.h.Op().ID, l.fence(), out); err != nil {
		return err
	}
	for _, st := range out.Steps {
		l.led.steps[st.Seq] = st
	}
	if resolution == storage.ResolutionApplied {
		attempts := l.effects[c.seq]
		if len(attempts) > 0 {
			attempts[len(attempts)-1].Status = storage.EffectResolved
			attempts[len(attempts)-1].Resolution = storage.ResolutionApplied
			attempts[len(attempts)-1].Detail = out.Detail
		}
	}
	return nil
}

func (l *liveIO) appliedDoc(c writeCall, detail []byte) stepDoc {
	out := map[string]any{}
	if len(detail) > 0 {
		_ = json.Unmarshal(detail, &out)
	}
	// The recorded request keeps the write's idempotency key: a Verify step
	// reads the record back by it (a lookup-before-create marker is derived
	// from the key), and it is not a secret.
	req := c.req
	req.IdempotencyKey = l.writeKey(c)
	return stepDoc{Output: out, Request: &req, Applied: true}
}

func (l *liveIO) verify(ctx context.Context, n recipe.Node, target recipe.Node, doc stepDoc) (recipe.Observation, *halt) {
	if target.Type == recipe.NodeUseWebsite || doc.Request == nil {
		// A child job reports what it did; its own steps were judged and
		// verified by its driver.
		return recipe.Observation{Applied: true, Fields: doc.Output}, nil
	}
	if h := l.checkRunnable(ctx); h != nil {
		return recipe.Observation{}, h
	}
	c, conn, h := l.connector(ctx, target.Connector)
	if h != nil {
		return recipe.Observation{}, h
	}
	obs, err := c.Verify(ctx, conn, *doc.Request, recipe.Response{Output: doc.Output})
	if err != nil {
		return recipe.Observation{}, &halt{code: codeOr(err, recipe.CodeUnavailable), message: fmt.Sprintf("Step %q could not read back the write: %v", n.ID, err)}
	}
	return obs, nil
}

func (l *liveIO) wait(ctx context.Context, _ int, n recipe.Node, until time.Time) *halt {
	if !l.now().Before(until) {
		return nil
	}
	if err := l.led.flush(ctx); err != nil {
		return ioHalt(err)
	}
	if err := l.h.Progress(ctx, fmt.Sprintf("Step %q is waiting until %s.", n.ID, until.Format(time.RFC3339))); err != nil {
		return ioHalt(err)
	}
	return l.deferUntil(ctx, until)
}

func (l *liveIO) child(ctx context.Context, seq int, n recipe.Node, req ChildRequest) (map[string]any, *halt) {
	if l.d.children == nil {
		return nil, failf(recipe.CodeNotConfigured, "Step %q uses a website, which is not set up on this deployment.", n.ID)
	}
	if h := l.checkRunnable(ctx); h != nil {
		return nil, h
	}
	req.Key = idempotencyKey(l.h.Op().ID, seq)
	ref, err := l.d.children.Launch(ctx, req)
	if err != nil {
		return nil, &halt{code: codeOr(err, recipe.CodeUnavailable), message: fmt.Sprintf("Step %q could not start: %v", n.ID, err)}
	}
	st, err := l.d.children.Status(ctx, ref)
	if err != nil {
		return nil, ioHalt(err)
	}
	if !st.Done {
		if err := l.led.flush(ctx); err != nil {
			return nil, ioHalt(err)
		}
		return nil, l.deferUntil(ctx, l.now().Add(30*time.Second))
	}
	if st.Code != "" {
		return nil, failf(st.Code, "Step %q did not finish: %s", n.ID, st.Summary)
	}
	out := copyMap(st.Outputs)
	if _, ok := out["summary"]; !ok {
		out["summary"] = st.Summary
	}
	return out, nil
}

// defer_ parks the firing until at without changing its status, releasing
// the runner slot: the lease simply expires then and the runner re-leases it.
func (l *liveIO) deferUntil(ctx context.Context, at time.Time) *halt {
	if err := l.led.flush(ctx); err != nil {
		return ioHalt(err)
	}
	if err := l.h.DeferReDrive(ctx, at); err != nil {
		return ioHalt(err)
	}
	return parked()
}

// writeKey is the idempotency key a write sends its connector. With a
// business key it is the same for every firing of the action that writes that
// record, so a job that runs the action again for the same contract repeats
// the first write instead of making a second; the connector's own strategy
// (a marker, an external id, the claim ledger) does the deduplication.
// Without one it is stable only for this step of this firing, across
// attempts and takeovers.
func (l *liveIO) writeKey(c writeCall) string {
	if c.repeatKey == "" {
		return idempotencyKey(l.h.Op().ID, c.seq)
	}
	node := c.node.ID
	if c.compensates != "" {
		node = "undo:" + c.compensates
	}
	return "act:" + l.firing.CapabilityID + ":" + node + ":" + digest(c.repeatKey)
}

// idempotencyKey is the key a write sends its connector: stable for the step
// across attempts and takeovers, so the target deduplicates a repeat.
func idempotencyKey(operationID string, seq int) string {
	return fmt.Sprintf("%s:%d", operationID, seq)
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:12])
}

// backoff is how long to wait before the next attempt after attempt n.
func backoff(attempt int) time.Duration {
	switch {
	case attempt <= 1:
		return time.Minute
	case attempt == 2:
		return 5 * time.Minute
	default:
		return 15 * time.Minute
	}
}

// retryable reports whether a failed attempt may be tried again: the target
// was unavailable, or a verified read showed the write did not land.
func retryable(code recipe.Code) bool {
	return code == recipe.CodeUnavailable || code == recipe.CodeUnknownOutcome
}

func effectError(code recipe.Code, msg string) string { return string(code) + ": " + msg }

func splitEffectError(s string) (recipe.Code, string) {
	code, msg, ok := strings.Cut(s, ": ")
	if !ok {
		return recipe.CodeUnavailable, s
	}
	return recipe.Code(code), msg
}

func codeOr(err error, fallback recipe.Code) recipe.Code {
	var e *recipe.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return fallback
}

func deniedMessage(node, reason string) string {
	switch {
	case reason == "":
		return fmt.Sprintf("Step %q was not allowed.", node)
	case strings.HasPrefix(reason, "spend_denied") || reason == storage.SpendDeniedMandate || reason == storage.SpendDeniedWorkspace:
		return fmt.Sprintf("Step %q would spend more than the job or workspace allows.", node)
	case reason == "approval_required" || reason == "human_approval_required":
		return fmt.Sprintf("Step %q was declined.", node)
	case strings.HasPrefix(reason, "rule:"):
		return fmt.Sprintf("A workspace rule stopped step %q, or the person it asked declined.", node)
	default:
		return fmt.Sprintf("Step %q was not allowed (%s).", node, reason)
	}
}

func mustMarshal(v any) []byte {
	if v == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return raw
}

func sortedStrings(s []string) []string {
	out := append([]string(nil), s...)
	slices.Sort(out)
	return out
}
