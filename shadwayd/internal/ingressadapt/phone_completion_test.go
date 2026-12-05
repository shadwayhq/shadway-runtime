package ingressadapt_test

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ingressadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type finalPhone struct{ call phone.Call }

func (f *finalPhone) StopCall(context.Context, string) error                         { return nil }
func (f *finalPhone) UpdateLiveCall(context.Context, string, phone.LiveUpdate) error { return nil }
func (f *finalPhone) GetCall(context.Context, string) (phone.Call, error)            { return f.call, nil }
func (f *finalPhone) NotFound(error) bool                                            { return false }
func (f *finalPhone) Indeterminate(error) bool                                       { return false }

func TestLatePhoneAnalysisAddsCostAfterTerminalOperation(t *testing.T) {
	s, pool := testStore(t)
	org, mandate := seedRunnableTask(t, s, pool)
	ctx := context.Background()
	call, op, fresh, err := s.ClaimPhoneCallWithOperation(ctx, storage.NewPhoneCall{
		OperationID: "exec:" + mandate + ":0:0", OrgID: org, Mode: "test",
		TaskID: mandate, Action: "phone.call", Direction: "outbound",
	}, mandate, nil, 1)
	if err != nil || !fresh {
		t.Fatalf("claim phone: fresh=%v err=%v", fresh, err)
	}
	call, err = s.AdvancePhoneCall(ctx, call.OperationID, storage.PhoneCallUpdate{
		Status: storage.CallEnded, ProviderCallID: "call_late",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `update operations set status='completed' where id=$1`, op.ID); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC).UnixMilli()
	end, duration := start+60000, int64(60000)
	control := &finalPhone{call: phone.Call{
		ID: call.ProviderCallID, Status: phone.StatusEnded,
		StartTimestamp: &start, EndTimestamp: &end, DurationMs: &duration,
	}}
	sink := ingressadapt.NewOperationSink(s, operation.NewService(s), control)
	event := shadway.ExternalEvent{Capability: "phone", Kind: phone.KindCallEnded,
		Payload: map[string]any{"call_id": call.ProviderCallID}}
	if handled, err := sink.Deliver(ctx, event); err != nil || !handled {
		t.Fatalf("ended: handled=%v err=%v", handled, err)
	}
	cents := "3.4466"
	control.call.ProviderCostCents = &cents
	event.Kind = phone.KindCallAnalyzed
	for range 2 {
		if handled, err := sink.Deliver(ctx, event); err != nil || !handled {
			t.Fatalf("late analysis: handled=%v err=%v", handled, err)
		}
	}
	var measurements, corrections int
	if err := pool.QueryRow(ctx, `select count(*) from usage_records where source_operation_id=$1 and meter='phone_connected_milliseconds'`, call.OperationID).Scan(&measurements); err != nil || measurements != 1 {
		t.Fatalf("measurements=%d err=%v", measurements, err)
	}
	if err := pool.QueryRow(ctx, `select count(*) from provider_costs where source_operation_id=$1 and correction_of is not null`, call.OperationID).Scan(&corrections); err != nil || corrections != 1 {
		t.Fatalf("cost corrections=%d err=%v", corrections, err)
	}
}
