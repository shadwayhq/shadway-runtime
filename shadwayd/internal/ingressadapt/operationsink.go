package ingressadapt

import (
	"context"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// OperationSink is the ingress hook that folds a correlated provider event into
// the open durable operation that owns it. Event-mode operations (phone) advance
// this way; an event that no operation owns falls through to the normal task wake,
// so a legacy or inbound call still reaches its task.
type OperationSink struct {
	store      *storage.Store
	operations *operation.Service
	phone      phone.LiveControl
}

// NewOperationSink builds the sink over the store and the operation service.
func NewOperationSink(store *storage.Store, operations *operation.Service, control phone.LiveControl) *OperationSink {
	return &OperationSink{store: store, operations: operations, phone: control}
}

var _ ingress.OperationSink = (*OperationSink)(nil)

// Deliver resolves the operation an event belongs to and folds the event into it.
// It returns true when an operation consumed the event, so the router leaves
// waking the parent to the operation's own wake policy. A false return leaves the
// event to the normal task wake; an error means the lookup itself failed and the
// delivery should be retried.
func (s *OperationSink) Deliver(ctx context.Context, ev shadway.ExternalEvent) (bool, error) {
	// Phone is the only event-mode capability today: its events carry the vendor
	// call id, and the call's record links the operation the runtime drives. Other
	// capabilities have no event-mode operation, so they fall through untouched.
	if ev.Capability != "phone" {
		return false, nil
	}
	callID, _ := ev.Payload["call_id"].(string)
	if callID == "" {
		return false, nil
	}
	pc, err := s.store.GetPhoneCallByProviderID(ctx, callID)
	if errors.Is(err, storage.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if pc.RootOperationID == "" {
		return false, nil
	}
	if ev.Kind == phone.KindCallEnded || ev.Kind == phone.KindCallAnalyzed {
		if err := s.recordPhoneCompletion(ctx, pc); err != nil {
			return false, err
		}
	}
	if err := s.operations.Ingest(ctx, pc.RootOperationID, ev); err != nil {
		return false, err
	}
	return true, nil
}

// recordPhoneCompletion reads current provider facts before folding a terminal
// event. It also runs for late analysis on an already-terminal operation, which
// the state machine correctly ignores but billing still needs to measure.
func (s *OperationSink) recordPhoneCompletion(ctx context.Context, pc storage.PhoneCall) error {
	if s.phone == nil {
		return errors.New("ingressadapt: phone reconciliation is unavailable")
	}
	call, err := s.phone.GetCall(ctx, pc.ProviderCallID)
	if err != nil {
		return fmt.Errorf("ingressadapt: read final phone call: %w", err)
	}
	if call.ID != pc.ProviderCallID {
		return errors.New("ingressadapt: phone provider returned a different call")
	}
	if call.Status == phone.StatusNotConnected {
		return nil
	}
	if (call.Status != phone.StatusEnded && call.Status != phone.StatusError) ||
		call.StartTimestamp == nil || call.EndTimestamp == nil || call.DurationMs == nil {
		return errors.New("ingressadapt: phone final measurement is pending")
	}
	op, err := s.store.GetOperation(ctx, pc.RootOperationID)
	if err != nil {
		return fmt.Errorf("ingressadapt: read phone operation: %w", err)
	}
	return s.store.RecordPhoneCompletion(ctx, pc, op, storage.PhoneCompletion{
		StartTimestampMillis: *call.StartTimestamp,
		EndTimestampMillis:   *call.EndTimestamp,
		DurationMillis:       *call.DurationMs,
		CostCents:            call.ProviderCostCents,
	})
}
