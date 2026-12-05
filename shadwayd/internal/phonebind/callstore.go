package phonebind

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// callStore adapts the app's phone_calls persistence to the phone provider's
// CallStore port. It resolves the tenant scope from the record's task and keeps
// the call status monotonic, so the provider never sees a tenant id — only the
// call record it authored.
type callStore struct {
	store    *storage.Store
	manifest *toolManifest
}

var _ phone.CallStore = (*callStore)(nil)

// GetCall returns the call record for an operation id.
func (a *callStore) GetCall(ctx context.Context, operationID string) (phone.CallRecord, error) {
	rec, err := a.store.GetPhoneCall(ctx, operationID)
	if errors.Is(err, storage.ErrNotFound) {
		return phone.CallRecord{}, phone.ErrNotFound
	}
	if err != nil {
		return phone.CallRecord{}, err
	}
	return toRecord(rec), nil
}

// maxOpenOperationsPerMandate caps how many operations one mandate may hold open
// at once, phone calls included. It bounds fan-out so a single mandate cannot
// open an unbounded number of concurrent durable operations.
const maxOpenOperationsPerMandate = 16

// ClaimCall reserves the operation id before the single POST and opens the
// durable operation the call realizes, in one transaction. It resolves the tenant
// and mandate from the task, then dual-writes the phone_calls row and its
// operation row. The returned record carries the operation id so the placement
// result can hand the parent an operation to wait on. The bool is true only for
// the caller whose insert took the row.
func (a *callStore) ClaimCall(ctx context.Context, rec phone.CallRecord) (phone.CallRecord, bool, error) {
	orgID, mode, mandateID, err := a.scope(ctx, rec.TaskID)
	if err != nil {
		return phone.CallRecord{}, false, err
	}
	// The number and agent this call belongs to are historical snapshots. The
	// number is resolved from the assignment; a call recorded with neither is still
	// valid — the ownership check turns on the task and ref, not these.
	numberID, agentID := a.resourceSnapshot(ctx, orgID, mode, rec.Ref)
	// Compile the tools this call is offered from its grant, so the ceiling the
	// runner enforces and the manifest the agent sees are stamped from one source.
	tools := a.manifest.offer(rec.GrantedNamespaces, rec.Prohibitions)
	saved, _, inserted, err := a.store.ClaimPhoneCallWithOperation(ctx, storage.NewPhoneCall{
		OperationID: rec.OperationID, OrgID: orgID, Mode: mode, TaskID: rec.TaskID,
		AgentID: agentID, PhoneNumberID: numberID,
		Ref: rec.Ref, Action: phone.ActionCall, Direction: "outbound",
		FromNumber: rec.FromNumber, ToNumber: rec.ToNumber, RequestHash: rec.RequestHash,
		Objective: rec.Objective, Prohibitions: rec.Prohibitions, MaxSpendMinor: rec.MaxSpendMinor,
		ParentOperationID: rec.ParentOperationID, OriginInvocationID: rec.OriginInvocationID,
		Sensitive: rec.Protected,
	}, mandateID, claimBounds(tools), maxOpenOperationsPerMandate)
	if err != nil {
		return phone.CallRecord{}, false, err
	}
	out := toRecord(saved)
	// The rendered manifest rides back on the record so the channel injects it as a
	// dynamic variable in the same POST that places the call. It is transient, not a
	// stored column: only the fresh-claim dispatch path reads it.
	out.ToolManifest = a.manifest.render(tools)
	return out, inserted, nil
}

// PutCall applies a call outcome. Status advances monotonically in the store, so
// a late webhook cannot regress a promoted record. A definitive rejection also
// closes the operation the claim opened, releasing the mandate's fan-out slot the
// call will never use.
func (a *callStore) PutCall(ctx context.Context, rec phone.CallRecord) error {
	_, err := a.store.AdvancePhoneCall(ctx, rec.OperationID, storage.PhoneCallUpdate{
		Status: rec.Status, ErrorCode: rec.ErrorCode, ProviderCallID: rec.ProviderCallID,
	})
	if errors.Is(err, storage.ErrNotFound) {
		return phone.ErrNotFound
	}
	if err != nil {
		return err
	}
	if rec.Status == phone.CallRejected && rec.RootOperationID != "" {
		a.closeRejectedOperation(ctx, rec.RootOperationID, rec.ErrorCode)
	}
	return nil
}

// closeRejectedOperation cancels the operation a rejected placement opened. It is
// best-effort: the call never happened, so the operation has no lifecycle to
// drive, and canceling it releases the fan-out slot. A queued or running
// operation may move to canceled; anything terminal is left alone.
func (a *callStore) closeRejectedOperation(ctx context.Context, operationID, code string) {
	op, err := a.store.GetOperation(ctx, operationID)
	if err != nil || storage.OperationTerminal(op.Status) {
		return
	}
	now := time.Now().UTC()
	version := op.StateVersion
	if _, err := a.store.AdvanceOperation(ctx, operationID, storage.OpFence{Version: &version}, storage.OpAdvance{
		Status: storage.OpCanceled, ErrorCode: &code, FinishedAt: &now, ReleaseLease: true,
	}); err != nil {
		slog.Default().Error("phonebind: close rejected operation", "operation", operationID, "error", err)
	}
}

// GetCallByProviderID resolves a Retell call id to its record — the ownership
// check behind phone.get_call reads it before any provider call.
func (a *callStore) GetCallByProviderID(ctx context.Context, providerCallID string) (phone.CallRecord, error) {
	rec, err := a.store.GetPhoneCallByProviderID(ctx, providerCallID)
	if errors.Is(err, storage.ErrNotFound) {
		return phone.CallRecord{}, phone.ErrNotFound
	}
	if err != nil {
		return phone.CallRecord{}, err
	}
	return toRecord(rec), nil
}

// resourceSnapshot best-effort resolves the number the ref points at, so the
// call row carries the pool row and agent it belongs to. A miss is not fatal —
// the call is still recorded and owned by its task and ref.
func (a *callStore) resourceSnapshot(ctx context.Context, orgID, mode, ref string) (numberID, agentID string) {
	e164, err := phone.ParseNumberE164(ref)
	if err != nil || e164 == "" {
		return "", ""
	}
	pn, err := a.store.GetPhoneNumberByE164(ctx, e164)
	if err != nil {
		return "", ""
	}
	return pn.ID, pn.AssignedAgentID
}

// scope resolves the tenant and mandate for a task. A call whose task cannot be
// scoped is a wiring fault, not a partial placement: it fails before any provider
// call.
func (a *callStore) scope(ctx context.Context, taskID string) (orgID, mode, mandateID string, err error) {
	tm, err := a.store.LoadMandateForTask(ctx, taskID)
	if err != nil {
		return "", "", "", fmt.Errorf("phonebind: resolve tenant for task %s: %w", taskID, err)
	}
	return tm.OrgID, tm.Mode, tm.MandateID, nil
}

// toRecord projects a stored phone_calls row into the provider's CallRecord.
func toRecord(rec storage.PhoneCall) phone.CallRecord {
	return phone.CallRecord{
		OperationID: rec.OperationID, TaskID: rec.TaskID, Ref: rec.Ref,
		Status: providerStatus(rec.Status), ErrorCode: rec.ErrorCode,
		ProviderCallID: rec.ProviderCallID, RootOperationID: rec.RootOperationID,
		FromNumber: rec.FromNumber, ToNumber: rec.ToNumber,
		RequestHash: rec.RequestHash, AttemptedAt: rec.AttemptedAt,
	}
}

// providerStatus collapses the storage row's richer transport lifecycle onto the
// provider's two-phase status: the provider only distinguishes attempting from
// placed (any lifecycle state past registered) from rejected.
func providerStatus(storageStatus string) string {
	switch storageStatus {
	case storage.CallAttempting:
		return phone.CallAttempting
	case storage.CallRejected, storage.CallError, storage.CallNotConnected:
		// error/not_connected only reach the row via webhooks after a placement; the
		// provider still treats the placement as real (it has a call id), so these do
		// not map to CallRejected. Only a channel-recorded rejection is CallRejected.
		if storageStatus == storage.CallRejected {
			return phone.CallRejected
		}
		return phone.CallRegistered
	default: // registered, ongoing, ended
		return phone.CallRegistered
	}
}
