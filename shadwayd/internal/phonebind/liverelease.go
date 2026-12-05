package phonebind

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/release"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// CounterpartyAudience is the audience a live phone result is released to: the remote
// party on the call. It matches the audience the commit gate stamps on a commitment,
// so a value is judged the same way whether it is spoken or acted.
const CounterpartyAudience = "counterparty"

// LiveRelease is the phone plane's binding to the controlled-declassification gate.
// It turns a completed invocation into a release request against the call
// counterparty, runs the gate, and persists the outcome so a redelivery answers the
// same way instead of deriving again. Both delivery paths — the synchronous ingress
// handler and the asynchronous command driver — resolve through it, so a result is
// declassified by one definition wherever it leaves for the call.
type LiveRelease struct {
	gate  *release.Gate
	store *storage.Store
}

// NewLiveRelease binds the gate to the store.
func NewLiveRelease(gate *release.Gate, store *storage.Store) *LiveRelease {
	return &LiveRelease{gate: gate, store: store}
}

// Resolve declassifies a completed invocation's result for the counterparty. It
// returns the decision the caller delivers: the released fact to speak, or a block.
// allowDerivation is false for a latency-bounded caller (the ingress handler), which
// then gets a deferral for anything needing an inference and hands off to the
// asynchronous path that sets it true.
//
// It is idempotent: once a delivery path has resolved an invocation, a later call
// returns the persisted outcome rather than deriving a second, possibly different
// answer.
func (l *LiveRelease) Resolve(ctx context.Context, inv storage.OperationInvocation, taskID string, allowDerivation bool) (release.Decision, error) {
	if resolved(inv) {
		return storedDecision(inv), nil
	}

	dec, err := l.gate.Release(ctx, l.requestFor(inv, taskID), release.Options{AllowDerivation: allowDerivation})
	if err != nil {
		return release.Decision{}, err
	}
	if dec.Outcome == release.OutcomeDeferred {
		// Not a settled outcome: leave it unpersisted so the async path derives it.
		return dec, nil
	}

	var fact []byte
	if len(dec.Fact) > 0 {
		fact, err = json.Marshal(dec.Fact)
		if err != nil {
			return release.Decision{}, err
		}
	}
	if err := l.store.SetInvocationReleased(ctx, inv.ID, fact, releaseReason(dec)); err != nil {
		return release.Decision{}, err
	}
	return dec, nil
}

// requestFor builds the counterparty release request from a completed invocation:
// the raw result and its labels as the restricted source, the declared purpose, and
// the phone counterparty as the sink and audience.
func (l *LiveRelease) requestFor(inv storage.OperationInvocation, taskID string) release.Request {
	var source map[string]any
	if len(inv.Result) > 0 {
		_ = json.Unmarshal(inv.Result, &source)
	}
	var labels map[string]shadway.SecurityLabel
	if len(inv.ResultLabels) > 0 {
		_ = json.Unmarshal(inv.ResultLabels, &labels)
	}
	var purpose release.Purpose
	if len(inv.Use) > 0 {
		_ = json.Unmarshal(inv.Use, &purpose)
	}
	return release.Request{
		Capability:   capabilityOf(inv.ActionName),
		Source:       source,
		SourceLabels: labels,
		Audience:     []string{CounterpartyAudience},
		Sink:         protecteddata.SinkPhoneCounterparty,
		Purpose:      purpose,
		OrgID:        inv.OrgID,
		Mode:         inv.Mode,
		TaskID:       taskID,
		OperationID:  inv.OperationID,
		InvocationID: inv.ID,
	}
}

// resolved reports whether a delivery path already declassified this invocation, so a
// redelivery returns the stored outcome instead of deriving again.
func resolved(inv storage.OperationInvocation) bool {
	return len(inv.Released) > 0 || inv.ReleaseReason != ""
}

// storedDecision reconstructs a prior decision from the persisted columns: a released
// fact if one was stored, otherwise a block carrying its reason.
func storedDecision(inv storage.OperationInvocation) release.Decision {
	if len(inv.Released) > 0 {
		var fact map[string]any
		if err := json.Unmarshal(inv.Released, &fact); err == nil {
			return release.Decision{Outcome: release.OutcomeReleased, Fact: fact, Reason: inv.ReleaseReason}
		}
	}
	return release.Decision{Outcome: release.OutcomeBlocked, Reason: inv.ReleaseReason}
}

// releaseReason is what to persist as the invocation's release_reason: the block
// reason for a block, or the tier for a release, so the audit column reads usefully
// either way.
func releaseReason(d release.Decision) string {
	if d.Outcome == release.OutcomeReleased {
		return string(d.Tier)
	}
	return d.Reason
}

// capabilityOf is the capability an action belongs to, the segment before the first
// dot ("email.search" -> "email"). It keys the deterministic projection registry.
func capabilityOf(action string) string {
	if i := strings.IndexByte(action, '.'); i > 0 {
		return action[:i]
	}
	return action
}

// releaseRecorder is the storage-backed audit sink for declassification decisions. It
// satisfies release.Recorder, mapping each decision onto a durable release_decisions
// row so every fact that crossed a confidentiality boundary — and every block — is
// auditable.
type releaseRecorder struct {
	store *storage.Store
}

// NewReleaseRecorder builds the audit recorder over the store.
func NewReleaseRecorder(store *storage.Store) release.Recorder {
	return &releaseRecorder{store: store}
}

func (r *releaseRecorder) Record(ctx context.Context, req release.Request, d release.Decision) error {
	var sourceLabels, fact []byte
	if len(req.SourceLabels) > 0 {
		sourceLabels, _ = json.Marshal(req.SourceLabels)
	}
	if len(d.Fact) > 0 {
		fact, _ = json.Marshal(d.Fact)
	}
	return r.store.RecordReleaseDecision(ctx, storage.ReleaseDecisionRecord{
		OrgID: req.OrgID, TaskID: req.TaskID, OperationID: req.OperationID, InvocationID: req.InvocationID,
		Capability: req.Capability, Sink: string(req.Sink), Destination: req.Destination,
		Purpose: req.Purpose.Purpose, Question: req.Purpose.Question, Expect: string(req.Purpose.Expect),
		SourceLabels: sourceLabels, Outcome: string(d.Outcome), Tier: string(d.Tier), Reason: d.Reason,
		Fact: fact,
	})
}
