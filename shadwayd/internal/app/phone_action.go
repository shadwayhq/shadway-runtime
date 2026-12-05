package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/phonebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/release"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// maxActionBodyBytes bounds the action function request before parsing.
const maxActionBodyBytes = 1 << 20

// actionBudget is how long the handler waits for an invocation to settle before it
// answers the agent to keep talking. It is a UX budget, not a Retell constraint:
// Retell's function timeout is minutes, but a voice agent must not go silent, so an
// action that has not settled in this window returns a pending ack and the result is
// delivered later through the live path.
const actionBudget = 4 * time.Second

// actionGate is the phone binding's action surface, narrowed for the handler: verify
// a Retell delivery and correlate an action request to its owning operation.
type actionGate interface {
	VerifyAction(ctx context.Context, hdr http.Header, body []byte, now time.Time) error
	ResolveActionOperation(ctx context.Context, call phone.ActionRequest) (storage.Operation, error)
}

// actionInvoker claims an invocation and reads its authoritative row. *storage.Store
// satisfies it; the narrow interface keeps the handler's decision logic testable
// without a database.
type actionInvoker interface {
	ClaimOperationInvocation(ctx context.Context, n storage.NewInvocation) (storage.OperationInvocation, bool, error)
	GetOperationInvocation(ctx context.Context, id string) (storage.OperationInvocation, error)
	ClaimInvocationDelivery(ctx context.Context, id string, at time.Time) (storage.OperationInvocation, bool, error)
}

// actionWaiter kicks the invocation runner and waits for one invocation to settle.
// *operation.InvocationRunner satisfies it.
type actionWaiter interface {
	Kick()
	Await(ctx context.Context, id string) (<-chan struct{}, func())
}

// phoneActionHandler serves Retell's synchronous shadway_action custom function at
// POST /ingress/phone/action. A managed voice agent calls it to run an ordinary
// Shadway action mid-call; the handler verifies the delivery, correlates the call to
// its operation, records the action as a durable invocation, kicks the runner, and
// waits a short budget for the outcome. It authorizes nothing itself: the runner
// runs the action through the same authority pipeline the agent loop uses.
//
// It fails closed: a call it cannot verify, parse, or correlate is refused, and an
// action that does not settle within the budget returns a pending ack rather than
// holding the agent silent.
type phoneActionHandler struct {
	gate    actionGate
	store   actionInvoker
	runner  actionWaiter
	release actionReleaser
	clock   shadway.Clock
	log     *slog.Logger
	budget  time.Duration
}

// actionReleaser declassifies a completed invocation's result for the counterparty.
// *phonebind.LiveRelease satisfies it. allowDerivation is false here: the handler is
// latency-bounded, so a result needing an inference is deferred to the async path.
type actionReleaser interface {
	Resolve(ctx context.Context, inv storage.OperationInvocation, taskID string, allowDerivation bool) (release.Decision, error)
}

// newPhoneActionHandler builds the handler, or returns nil when the phone provider,
// the invocation runner, or the release gate is absent (the route is then simply not
// mounted). All three exist only in a process that runs the worker, the same process
// the phone provider needs, so an API-only process mounts neither this nor the
// operation runtime.
func newPhoneActionHandler(g *providerGraph, store actionInvoker, runner *operation.InvocationRunner, releaser *phonebind.LiveRelease, clock shadway.Clock, logger *slog.Logger) http.Handler {
	b := g.phoneBinding()
	if b == nil || runner == nil || store == nil || releaser == nil {
		return nil
	}
	return &phoneActionHandler{
		gate: b, store: store, runner: runner, release: releaser,
		clock: clock, log: logger, budget: actionBudget,
	}
}

func (h *phoneActionHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	now := h.clock.Now()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxActionBodyBytes+1))
	if err != nil || len(body) > maxActionBodyBytes {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	if err := h.gate.VerifyAction(r.Context(), r.Header, body, now); err != nil {
		if errors.Is(err, provider.ErrIngressNotReady) {
			http.Error(w, "ingress not ready", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	call, err := phone.ParseActionCall(body)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	op, err := h.gate.ResolveActionOperation(r.Context(), call)
	if errors.Is(err, storage.ErrNotFound) {
		// An action on a call with no owning operation cannot be authorized. Decline it
		// with a clear answer rather than fail the request.
		h.respond(w, phone.ActionResponse{Result: phone.ActionDenied, Code: "unresolved", Say: actionUnresolvedSay})
		return
	}
	if err != nil {
		h.log.Error("phone: action correlation failed", "call", call.CallID, "err", err)
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}

	inv, inserted, err := h.store.ClaimOperationInvocation(r.Context(), storage.NewInvocation{
		OperationID: op.ID, OrgID: op.OrgID, Mode: op.Mode,
		ProviderToolCallID: call.ToolCallID, ActionName: call.ActionName,
		Params: call.Params, ParamsDigest: call.ParamsDigest, Use: call.Use,
	})
	if err != nil {
		h.log.Error("phone: claim invocation failed", "operation", op.ID, "err", err)
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}

	// A redelivery that reuses a tool-call id must carry the same params. The claim
	// preserves the first payload, so a digest that differs is a caller integrity
	// failure: answer from neither payload, refuse plainly.
	if !inserted && inv.ParamsDigest != call.ParamsDigest {
		h.respond(w, phone.ActionResponse{Result: phone.ActionDenied, Code: "params_mismatch", Say: actionMismatchSay})
		return
	}

	h.respond(w, h.awaitOutcome(r.Context(), inv, op.TaskID))
}

// awaitOutcome registers a completion waiter, kicks the runner, and waits up to the
// budget for the invocation to settle. It re-reads the authoritative row after the
// wake, since a wake is only a hint to look. An invocation that has not settled in
// the budget returns a pending ack, and the async delivery path pushes the result
// into the call when it settles.
func (h *phoneActionHandler) awaitOutcome(ctx context.Context, inv storage.OperationInvocation, taskID string) phone.ActionResponse {
	if !storage.InvocationTerminal(inv.Status) {
		done, deregister := h.runner.Await(ctx, inv.ID)
		defer deregister()
		h.runner.Kick()

		select {
		case <-done:
		case <-ctx.Done():
			return pendingResponse()
		case <-time.After(h.budget):
			return pendingResponse()
		}

		settled, err := h.store.GetOperationInvocation(ctx, inv.ID)
		if err != nil {
			h.log.Error("phone: read settled invocation failed", "invocation", inv.ID, "err", err)
			return pendingResponse()
		}
		inv = settled
	}
	return h.deliver(ctx, inv, taskID)
}

// deliver turns a terminal invocation into the agent's function result. A redelivery
// of an already-delivered tool call replays the recorded outcome, so a Retell retry
// gets the same answer. Otherwise this is the first delivery: it declassifies a
// completed result through the release gate and claims the delivery so the result is
// returned exactly once — losing the claim, or needing an inference this
// latency-bounded path will not run, yields a pending ack and hands off to the async
// delivery path.
func (h *phoneActionHandler) deliver(ctx context.Context, inv storage.OperationInvocation, taskID string) phone.ActionResponse {
	if inv.DeliveredAt != nil {
		return h.replayResponse(inv)
	}
	switch inv.Status {
	case storage.InvocationCompleted:
		dec, err := h.release.Resolve(ctx, inv, taskID, false)
		if err != nil {
			h.log.Error("phone: resolve release failed", "invocation", inv.ID, "err", err)
			return pendingResponse()
		}
		if dec.Outcome == release.OutcomeDeferred {
			// A restricted result needs a private inference to derive a safe fact; this
			// path cannot wait for it. Ack now; the async delivery path derives and pushes.
			return pendingResponse()
		}
		return h.claimAndRespond(ctx, inv, releaseResponse(dec))
	case storage.InvocationDenied:
		return h.claimAndRespond(ctx, inv, phone.ActionResponse{Result: phone.ActionDenied, Code: inv.ErrorCode, Say: actionDeniedSay})
	case storage.InvocationFailed, storage.InvocationIndeterminate:
		return h.claimAndRespond(ctx, inv, phone.ActionResponse{Result: phone.ActionError, Code: inv.ErrorCode, Say: actionErrorSay})
	default:
		return pendingResponse()
	}
}

// claimAndRespond claims the delivery so the outcome is returned exactly once. Losing
// the claim means the async path is already pushing this into the call, so answer
// pending rather than deliver it twice.
func (h *phoneActionHandler) claimAndRespond(ctx context.Context, inv storage.OperationInvocation, resp phone.ActionResponse) phone.ActionResponse {
	_, claimed, err := h.store.ClaimInvocationDelivery(ctx, inv.ID, h.clock.Now().UTC())
	if err != nil {
		h.log.Error("phone: claim invocation delivery failed", "invocation", inv.ID, "err", err)
		return pendingResponse()
	}
	if !claimed {
		return pendingResponse()
	}
	return resp
}

// replayResponse answers a redelivered tool call from the recorded outcome: the
// declassified fact if one was released, a can't-share line if the result was
// blocked, or the denial or error line. It never re-derives or re-claims.
func (h *phoneActionHandler) replayResponse(inv storage.OperationInvocation) phone.ActionResponse {
	switch inv.Status {
	case storage.InvocationCompleted:
		if len(inv.Released) == 0 {
			return phone.ActionResponse{Result: phone.ActionOK, Say: actionNoShareSay}
		}
		return phone.ActionResponse{Result: phone.ActionOK, Data: inv.Released}
	case storage.InvocationDenied:
		return phone.ActionResponse{Result: phone.ActionDenied, Code: inv.ErrorCode, Say: actionDeniedSay}
	case storage.InvocationFailed, storage.InvocationIndeterminate:
		return phone.ActionResponse{Result: phone.ActionError, Code: inv.ErrorCode, Say: actionErrorSay}
	default:
		return pendingResponse()
	}
}

// respond writes an action outcome as Retell's function-result body.
func (h *phoneActionHandler) respond(w http.ResponseWriter, resp phone.ActionResponse) {
	raw, err := phone.EncodeActionResponse(resp)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// releaseResponse turns a release decision into the agent's function result. A
// released fact is handed back as data the agent may voice; a block returns ok with a
// line that says the details cannot be shared, so the agent neither voices a secret
// nor invents an answer.
func releaseResponse(dec release.Decision) phone.ActionResponse {
	if dec.Outcome != release.OutcomeReleased || len(dec.Fact) == 0 {
		return phone.ActionResponse{Result: phone.ActionOK, Say: actionNoShareSay}
	}
	data, err := json.Marshal(dec.Fact)
	if err != nil {
		return phone.ActionResponse{Result: phone.ActionOK, Say: actionNoShareSay}
	}
	return phone.ActionResponse{Result: phone.ActionOK, Data: data}
}

// pendingResponse is the ack a voice agent speaks while an action it started keeps
// running. The result reaches the call later through the live delivery path.
func pendingResponse() phone.ActionResponse {
	return phone.ActionResponse{Result: phone.ActionPending, Say: actionPendingSay}
}

// The lines the agent speaks for each outcome the agent cannot voice from data. They
// are neutral and non-committal: the agent states what happened without inventing a
// reason the runtime did not give.
const (
	actionPendingSay    = "Let me look into that and I'll get right back to you."
	actionDeniedSay     = "I'm not able to do that on this call."
	actionErrorSay      = "I ran into a problem doing that just now."
	actionUnresolvedSay = "I'm not able to do that on this call."
	actionMismatchSay   = "I'm not able to do that on this call."
	// actionNoShareSay is spoken when the action succeeded but its result is not the
	// counterparty's to hear. The agent acknowledges the lookup without disclosing it.
	actionNoShareSay = "I found that, but it's not something I can share on this call."
)
