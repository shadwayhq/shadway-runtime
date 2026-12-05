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

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// The bounds on how long a mid-call input hold waits before it lapses. The agent
// supplies a requested window, but it is attacker-influenced dialogue, so the
// runtime clamps it: a hold shorter than the floor cannot be answered in time, and
// one longer than the ceiling leaves the caller waiting on a value that will never
// come. Zero means the agent asked for the default.
const (
	inputHoldDefault = 5 * time.Minute
	inputHoldMin     = 30 * time.Second
	inputHoldMax     = 15 * time.Minute
)

// requestInputGate is the phone binding's input surface, narrowed for the handler:
// verify a Retell delivery and correlate the request to its owning operation.
type requestInputGate interface {
	VerifyRequestInput(ctx context.Context, hdr http.Header, body []byte, now time.Time) error
	ResolveRequestInputOperation(ctx context.Context, call phone.RequestInputRequest) (storage.Operation, error)
}

// inputNeedOpener opens the non-parking input need a live request asks for.
// *storage.Store satisfies it.
type inputNeedOpener interface {
	RaiseInvocationNeed(ctx context.Context, n storage.InvocationNeed) (storage.OperationNeed, error)
}

// phoneRequestInputHandler serves Retell's shadway_request_input custom function at
// POST /ingress/phone/request_input. A live agent calls it when it needs a value only
// the principal can supply mid-call. The handler verifies the delivery, correlates
// the call to its operation, and opens a non-parking input need the app answers: the
// call stays live and the agent acknowledges, and the answer is delivered back into
// the call later through the live path. It authorizes nothing and runs no action.
type phoneRequestInputHandler struct {
	gate  requestInputGate
	store inputNeedOpener
	clock shadway.Clock
	log   *slog.Logger
}

// newPhoneRequestInputHandler builds the handler, or returns nil when the phone
// provider is absent (the route is then not mounted).
func newPhoneRequestInputHandler(g *providerGraph, store inputNeedOpener, clock shadway.Clock, logger *slog.Logger) http.Handler {
	b := g.phoneBinding()
	if b == nil || store == nil {
		return nil
	}
	return &phoneRequestInputHandler{gate: b, store: store, clock: clock, log: logger}
}

func (h *phoneRequestInputHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	now := h.clock.Now()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxActionBodyBytes+1))
	if err != nil || len(body) > maxActionBodyBytes {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	if err := h.gate.VerifyRequestInput(r.Context(), r.Header, body, now); err != nil {
		if errors.Is(err, provider.ErrIngressNotReady) {
			http.Error(w, "ingress not ready", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	call, err := phone.ParseRequestInputCall(body)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	op, err := h.gate.ResolveRequestInputOperation(r.Context(), call)
	if errors.Is(err, storage.ErrNotFound) {
		h.respond(w, phone.ActionResponse{Result: phone.ActionDenied, Code: "unresolved", Say: actionUnresolvedSay})
		return
	}
	if err != nil {
		h.log.Error("phone: request_input correlation failed", "call", call.CallID, "err", err)
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}

	fields, err := phone.EncodeInputFields(call.Field)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	expires := now.UTC().Add(inputHold(call.ExpiresInSeconds))
	_, err = h.store.RaiseInvocationNeed(r.Context(), storage.InvocationNeed{
		OperationID: op.ID, Kind: storage.NeedInput,
		Question: call.Question, Fields: fields, ExpiresAt: &expires,
	})
	if errors.Is(err, storage.ErrNeedPending) {
		// The call already has an open ask. Only one is answered at a time, so the agent
		// waits its turn rather than opening a second.
		h.respond(w, phone.ActionResponse{Result: phone.ActionPending, Say: inputBusySay})
		return
	}
	if err != nil {
		h.log.Error("phone: open input need failed", "operation", op.ID, "err", err)
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}

	h.respond(w, phone.ActionResponse{Result: phone.ActionPending, Say: inputAckSay})
}

// respond writes an input outcome as Retell's function-result body.
func (h *phoneRequestInputHandler) respond(w http.ResponseWriter, resp phone.ActionResponse) {
	raw, err := phone.EncodeActionResponse(resp)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(raw)
}

// inputHold clamps the agent's requested hold window into the answerable range.
func inputHold(seconds int) time.Duration {
	if seconds <= 0 {
		return inputHoldDefault
	}
	d := time.Duration(seconds) * time.Second
	if d < inputHoldMin {
		return inputHoldMin
	}
	if d > inputHoldMax {
		return inputHoldMax
	}
	return d
}

// The lines the agent speaks after opening an input request. Neutral and
// non-committal: the agent acknowledges the ask without promising a timeline.
const (
	inputAckSay  = "Let me get that for you. One moment."
	inputBusySay = "Let me finish what I'm checking first, then I'll get to that."
)
