package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// maxCommitBodyBytes bounds the commit function request before parsing.
const maxCommitBodyBytes = 1 << 20

// commitGate is the phone binding's commit surface, narrowed for the handler: verify
// a Retell delivery and resolve a commit request to the operation that owns the call.
type commitGate interface {
	VerifyCommit(ctx context.Context, hdr http.Header, body []byte, now time.Time) error
	ResolveCommitOperation(ctx context.Context, call phone.CommitCall) (storage.Operation, error)
}

// phoneCommitHandler serves Retell's synchronous shadway_commit custom function at
// POST /ingress/phone/commit. A managed voice agent calls it before it states
// anything binding; the handler verifies the delivery, correlates the call to its
// operation, gates the commitment through the deterministic effect guard, and
// answers within Retell's function-call deadline. It never dispatches: an approval
// authorizes the agent to speak the commitment, it does not apply it. It fails
// closed: a call it cannot correlate or gate is declined.
type phoneCommitHandler struct {
	gate  commitGate
	ops   *operation.Service
	clock shadway.Clock
	log   *slog.Logger
}

// newPhoneCommitHandler builds the handler, or returns nil when the phone provider
// or the operation runtime is absent (the route is then simply not mounted).
func newPhoneCommitHandler(g *providerGraph, ops *operation.Service, clock shadway.Clock, logger *slog.Logger) http.Handler {
	b := g.phoneBinding()
	if b == nil || ops == nil {
		return nil
	}
	return &phoneCommitHandler{gate: b, ops: ops, clock: clock, log: logger}
}

func (h *phoneCommitHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	now := h.clock.Now()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxCommitBodyBytes+1))
	if err != nil || len(body) > maxCommitBodyBytes {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	if err := h.gate.VerifyCommit(r.Context(), r.Header, body, now); err != nil {
		if errors.Is(err, provider.ErrIngressNotReady) {
			http.Error(w, "ingress not ready", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	call, err := phone.ParseCommitCall(body)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	op, err := h.gate.ResolveCommitOperation(r.Context(), call)
	if errors.Is(err, storage.ErrNotFound) {
		// A commitment on a call with no owning operation cannot be authorized.
		// Decline it rather than fail the request, so the agent hears a clear answer.
		h.respond(w, phone.CommitResponse{Result: operation.CommitDeclined, Say: declinedSay})
		return
	}
	if err != nil {
		h.log.Error("phone: commit correlation failed", "call", call.CallID, "err", err)
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}

	verdict, err := h.ops.Commit(r.Context(), op.ID, commitRequestFor(call, op))
	if err != nil {
		h.log.Error("phone: commit gate failed", "operation", op.ID, "err", err)
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	h.respond(w, phone.CommitResponse{Result: verdict.Result, Say: verdict.Say})
}

// respond writes a commit verdict as Retell's function-result body.
func (h *phoneCommitHandler) respond(w http.ResponseWriter, resp phone.CommitResponse) {
	raw, err := phone.EncodeCommitResponse(resp)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// declinedSay is the line the agent speaks when a commitment cannot be correlated
// to an operation, matching the guard's own declined line.
const declinedSay = "I'm not able to agree to that on this call."

// commitRequestFor builds the guard request for a proposed commitment. The
// commitment is irreversible and made to the remote party, so its spec marks it
// external and spend-bearing when it carries an amount, which sets its consequence.
func commitRequestFor(call phone.CommitCall, op storage.Operation) operation.CommitRequest {
	return operation.CommitRequest{
		ToolCallID: call.ToolCallID, Kind: call.Kind, Summary: call.Summary,
		AmountMinor: call.AmountMinor,
		Spec: shadway.ActionSpec{
			Name: op.Kind + "/" + call.Kind, Effect: shadway.EffectIrreversible,
			SpendBearing: call.AmountMinor > 0, MaterialAmountMinor: 1,
		},
		Params:   map[string]any{"effective_date": call.EffectiveDate},
		Audience: []string{"counterparty"},
	}
}
