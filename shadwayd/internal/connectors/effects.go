package connectors

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
)

// EffectState is where a claimed write stands.
type EffectState string

// Effect states. Released means the attempt definitely did not dispatch
// (a rate limit, a refused credential before sending), so the same key may
// claim again.
const (
	EffectPending   EffectState = "pending"
	EffectSucceeded EffectState = "succeeded"
	EffectFailed    EffectState = "failed"
	EffectReleased  EffectState = "released"
)

// EffectKey identifies one claimed write.
type EffectKey struct {
	ConnectionID   string
	IdempotencyKey string
}

// Effect is the recorded outcome of a claimed write.
type Effect struct {
	State       EffectState
	Fingerprint []byte
	Output      map[string]any
	Code        Code
	Message     string
}

// Effects is the store-claimed idempotency floor: an atomic at-most-once
// claim per (connection, key), completed with the outcome.
type Effects interface {
	// Claim inserts a pending claim, or re-takes a released one. fresh is true
	// when the caller now owns the attempt; otherwise the existing record is
	// returned unchanged.
	Claim(ctx context.Context, key EffectKey, fingerprint []byte) (existing Effect, fresh bool, err error)
	// Complete records the outcome of an owned attempt.
	Complete(ctx context.Context, key EffectKey, outcome Effect) error
}

// Probe looks for the result of an earlier interrupted attempt. found with a
// nil error means the effect landed and output describes it. A probe that
// returns found false asserts the effect did not land, so it must only be
// supplied where the lookup is authoritative.
type Probe func(ctx context.Context) (output map[string]any, found bool, err error)

// Dispatch performs the write once.
type Dispatch func(ctx context.Context) (map[string]any, error)

// Fingerprint is the stable digest of a request's content. A key reused for
// a different request is refused rather than replayed.
func Fingerprint(req Request) []byte {
	canonical, err := json.Marshal(struct {
		Object    string         `json:"o"`
		Operation string         `json:"op"`
		Params    map[string]any `json:"p"`
	}{Object: req.Object, Operation: req.Operation, Params: req.Params})
	if err != nil {
		// Params come from JSON; a value that does not marshal still gets a
		// digest that cannot collide with a marshalable one.
		canonical = []byte("unmarshalable:" + err.Error())
	}
	sum := sha256.Sum256(canonical)
	return sum[:]
}

// Marker derives the short, stable marker written with a record for
// lookup-before-create. It is a digest of the connection and key, so it
// reveals neither and is the same on every replay.
func Marker(conn Connection, key string) string {
	sum := sha256.Sum256([]byte(conn.ID + "\x00" + key))
	return "sw-" + hex.EncodeToString(sum[:12])
}

// Once runs a write at most once per idempotency key. It is the one path
// every connector write takes:
//
//   - A replay of a completed key returns the recorded outcome.
//   - A replay of an interrupted key runs probe; a found effect is adopted, an
//     authoritative miss dispatches, and with no probe the outcome is
//     unknown_outcome and nothing is sent.
//   - A fresh claim dispatches; the outcome is recorded unless it is
//     unknown_outcome, which stays pending for the Verify node or a probe.
func Once(ctx context.Context, effects Effects, conn Connection, req Request, probe Probe, dispatch Dispatch) (Response, error) {
	if req.IdempotencyKey == "" {
		return Response{}, Errorf(CodeBadInput, "An idempotency key is required for a change.")
	}
	if effects == nil {
		return Response{}, Errorf(CodeUnavailable, "Changes are unavailable: no idempotency store is configured.")
	}
	key := EffectKey{ConnectionID: conn.ID, IdempotencyKey: req.IdempotencyKey}
	fingerprint := Fingerprint(req)
	existing, fresh, err := effects.Claim(ctx, key, fingerprint)
	if err != nil {
		return Response{}, Wrap(CodeUnavailable, err, "The change could not be recorded before sending.")
	}
	if !fresh {
		if !bytes.Equal(existing.Fingerprint, fingerprint) {
			return Response{}, Errorf(CodeBadInput, "This idempotency key was already used for a different change.")
		}
		switch existing.State {
		case EffectSucceeded:
			return Response{Output: existing.Output}, nil
		case EffectFailed:
			return Response{}, &Error{Code: existing.Code, Message: existing.Message}
		}
		if probe == nil {
			return indeterminate()
		}
		output, found, err := probe(ctx)
		if err != nil {
			return indeterminate()
		}
		if found {
			if err := effects.Complete(ctx, key, Effect{State: EffectSucceeded, Fingerprint: fingerprint, Output: output}); err != nil {
				return Response{}, Wrap(CodeUnavailable, err, "The change landed but could not be recorded.")
			}
			return Response{Output: output}, nil
		}
	}
	output, err := dispatch(ctx)
	if err == nil {
		if err := effects.Complete(ctx, key, Effect{State: EffectSucceeded, Fingerprint: fingerprint, Output: output}); err != nil {
			// The effect landed. Leaving the claim pending routes a replay to the
			// probe, which adopts it.
			return Response{Output: output}, nil
		}
		return Response{Output: output}, nil
	}
	var cerr *Error
	if !errors.As(err, &cerr) {
		cerr = Wrap(CodeUnknownOutcome, err, "The app did not confirm whether the change was made.")
	}
	switch {
	case cerr.Code == CodeUnknownOutcome:
		return Response{Indeterminate: true}, cerr
	case cerr.Retryable:
		_ = effects.Complete(ctx, key, Effect{State: EffectReleased, Fingerprint: fingerprint})
	default:
		_ = effects.Complete(ctx, key, Effect{State: EffectFailed, Fingerprint: fingerprint, Code: cerr.Code, Message: cerr.Message})
	}
	return Response{}, cerr
}

func indeterminate() (Response, error) {
	return Response{Indeterminate: true}, Errorf(CodeUnknownOutcome, "An earlier attempt was interrupted and its result could not be confirmed.")
}

// Digest is a short stable digest for event keys and markers.
func Digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:10])
}
