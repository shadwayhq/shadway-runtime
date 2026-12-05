package smsbind

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/sms"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipients"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type sendFixture struct {
	claimed      bool
	result       json.RawMessage
	observation  json.RawMessage
	completeErr  error
	calls        int
	outcome      shadway.Result
	owns         bool
	ownershipErr error
	recipientErr error
}

func (f *sendFixture) OwnsSMSMessage(context.Context, string, string, string) (bool, error) {
	return f.owns, f.ownershipErr
}
func (f *sendFixture) LoadMandateForTask(context.Context, string) (storage.TaskMandate, error) {
	return storage.TaskMandate{OrgID: "org", Mode: "test"}, nil
}
func (f *sendFixture) ClaimSMSSend(context.Context, string, string, string, []byte) (json.RawMessage, bool, error) {
	if f.claimed {
		if len(f.result) > 0 {
			return f.result, false, nil
		}
		return f.observation, false, nil
	}
	f.claimed = true
	return nil, true, nil
}
func (f *sendFixture) ObserveSMSSend(_ context.Context, _, _, _ string, observation json.RawMessage) error {
	f.observation = append(json.RawMessage(nil), observation...)
	return nil
}
func (f *sendFixture) CompleteSMSSend(_ context.Context, _, _, _ string, result json.RawMessage) error {
	if f.completeErr != nil {
		return f.completeErr
	}
	f.result = append(json.RawMessage(nil), result...)
	return nil
}
func (f *sendFixture) Execute(context.Context, shadway.Execution) (shadway.Result, error) {
	f.calls++
	return f.outcome, nil
}

func TestDurableSendDoesNotRedispatch(t *testing.T) {
	cases := []struct {
		name          string
		outcome       shadway.Result
		completeErr   error
		wantUncertain bool
	}{
		{name: "accepted", outcome: shadway.Result{OK: true, Output: map[string]any{"message_id": "m1"}}},
		{name: "provider timeout", outcome: shadway.Result{Indeterminate: true}, wantUncertain: true},
		{name: "completion persistence failed", outcome: shadway.Result{OK: true}, completeErr: errors.New("database unavailable"), wantUncertain: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &sendFixture{outcome: tc.outcome, completeErr: tc.completeErr}
			sender := &durableSender{channel: fixture, store: fixture}
			ex := shadway.Execution{IdempotencyKey: "exec:task:0:1", Credentials: shadway.Credentials{Ref: "+14155550000"}, Action: shadway.Action{Name: sms.ActionSend}}
			for range 2 {
				result, err := sender.Execute(context.Background(), ex)
				if err != nil || result.Indeterminate != tc.wantUncertain {
					t.Fatalf("result=%+v err=%v", result, err)
				}
			}
			if fixture.calls != 1 {
				t.Fatalf("provider calls=%d, want 1", fixture.calls)
			}
		})
	}
}

func TestDurableSendReplaysProviderSegmentsAndCost(t *testing.T) {
	cost := int64(5_100_001)
	fixture := &sendFixture{outcome: shadway.Result{OK: true, Proof: "sms://message/m1",
		Output: map[string]any{"message_id": "m1", "segments": int64(2)}, CostNanoUSD: &cost}}
	sender := &durableSender{channel: fixture, store: fixture}
	execution := shadway.Execution{IdempotencyKey: "exec:task:0:1", Credentials: shadway.Credentials{Ref: "+14155550000"}, Action: shadway.Action{Name: sms.ActionSend}}
	for range 2 {
		result, err := sender.Execute(context.Background(), execution)
		if err != nil || !result.OK || result.Indeterminate || result.CostNanoUSD == nil || *result.CostNanoUSD != cost {
			t.Fatalf("result=%+v err=%v", result, err)
		}
		switch segments := result.Output["segments"].(type) {
		case int64:
			if segments != 2 {
				t.Fatalf("segments=%v", segments)
			}
		case float64:
			if segments != 2 {
				t.Fatalf("segments=%v", segments)
			}
		default:
			t.Fatalf("segments=%v", result.Output["segments"])
		}
	}
	if fixture.calls != 1 {
		t.Fatalf("provider calls=%d, want 1", fixture.calls)
	}
}

func TestDurableSendPreservesIncompleteProviderReceipt(t *testing.T) {
	fixture := &sendFixture{outcome: shadway.Result{Err: "sms_segments_unknown", Indeterminate: true,
		Proof: "sms://message/m1", Output: map[string]any{"message_id": "m1", "status": "queued"}}}
	sender := &durableSender{channel: fixture, store: fixture}
	execution := shadway.Execution{IdempotencyKey: "exec:task:0:1", Credentials: shadway.Credentials{Ref: "+14155550000"}, Action: shadway.Action{Name: sms.ActionSend}}
	for range 2 {
		result, err := sender.Execute(context.Background(), execution)
		if err != nil || !result.Indeterminate || result.Proof != "sms://message/m1" || result.Output["message_id"] != "m1" {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	}
	if fixture.calls != 1 || len(fixture.observation) == 0 || len(fixture.result) != 0 {
		t.Fatalf("calls=%d observation=%s result=%s", fixture.calls, fixture.observation, fixture.result)
	}
}

func TestDurableSendReconcilesObservedReceiptWithoutRedispatch(t *testing.T) {
	fixture := &sendFixture{outcome: shadway.Result{Err: "sms_segments_unknown", Indeterminate: true,
		Proof: "sms://message/m1", Output: map[string]any{"message_id": "m1", "status": "queued"}}}
	lookups := 0
	sender := &durableSender{channel: fixture, store: fixture, lookup: func(_ context.Context, id string) (sms.Message, error) {
		lookups++
		cost := int64(5_100_001)
		return sms.Message{ID: id, Type: "SMS", Status: "delivered", From: "+14155550000", To: "+14155552671",
			Parts: 2, EvidenceRef: "sms://message/" + id, CostNanoUSD: &cost}, nil
	}}
	execution := shadway.Execution{IdempotencyKey: "exec:task:0:1",
		Credentials: shadway.Credentials{Ref: "+14155550000"},
		Action:      shadway.Action{Name: sms.ActionSend, Params: map[string]any{"to": "+14155552671"}}}
	first, err := sender.Execute(context.Background(), execution)
	if err != nil || !first.Indeterminate || len(fixture.observation) == 0 {
		t.Fatalf("first=%+v observation=%s err=%v", first, fixture.observation, err)
	}
	for range 2 {
		result, err := sender.Execute(context.Background(), execution)
		if err != nil || !result.OK || result.Indeterminate || result.CostNanoUSD == nil || *result.CostNanoUSD != 5_100_001 {
			t.Fatalf("resolved=%+v err=%v", result, err)
		}
	}
	if fixture.calls != 1 || lookups != 1 || len(fixture.result) == 0 {
		t.Fatalf("dispatches=%d lookups=%d result=%s", fixture.calls, lookups, fixture.result)
	}
}

func TestDurableSendRejectsMismatchedLookup(t *testing.T) {
	fixture := &sendFixture{outcome: shadway.Result{Err: "sms_segments_unknown", Indeterminate: true,
		Proof: "sms://message/m1", Output: map[string]any{"message_id": "m1"}}}
	sender := &durableSender{channel: fixture, store: fixture, lookup: func(context.Context, string) (sms.Message, error) {
		return sms.Message{ID: "m1", Type: "SMS", From: "+14155559999", To: "+14155552671",
			Parts: 2, EvidenceRef: "sms://message/m1"}, nil
	}}
	execution := shadway.Execution{IdempotencyKey: "exec:task:0:1",
		Credentials: shadway.Credentials{Ref: "+14155550000"},
		Action:      shadway.Action{Name: sms.ActionSend, Params: map[string]any{"to": "+14155552671"}}}
	for range 2 {
		result, err := sender.Execute(context.Background(), execution)
		if err != nil || !result.Indeterminate || result.OK {
			t.Fatalf("mismatch=%+v err=%v", result, err)
		}
	}
	if fixture.calls != 1 || len(fixture.result) != 0 {
		t.Fatalf("mismatched lookup settled send: calls=%d result=%s", fixture.calls, fixture.result)
	}
}

func TestUnboundSMSSenderCannotDispatch(t *testing.T) {
	fixture := &sendFixture{}
	sender := &durableSender{channel: fixture, store: fixture}
	result, err := sender.Execute(context.Background(), shadway.Execution{
		IdempotencyKey: "exec:task:0:1", Action: shadway.Action{Name: sms.ActionSend},
	})
	if err != nil || result.Err != "sms_sender_unavailable" || result.Indeterminate || fixture.claimed || fixture.calls != 0 {
		t.Fatalf("result=%+v claimed=%v calls=%d err=%v", result, fixture.claimed, fixture.calls, err)
	}
}

func TestSendTaskID(t *testing.T) {
	cases := []struct {
		name, key, want string
		wantErr         bool
	}{
		{name: "ordinary", key: "exec:task:0:1", want: "task"},
		{name: "nested", key: "exec:task:inv:invocation", want: "task"},
		{name: "invalid", key: "task", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := sendTaskID(tc.key)
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Fatalf("got=%q err=%v", got, err)
			}
		})
	}
}

func (*sendFixture) GetPlanEntitlement(context.Context, string) (storage.PlanEntitlement, error) {
	return storage.PlanEntitlement{Plan: billingplan.Sandbox}, nil
}
func (f *sendFixture) RecipientPermitted(context.Context, string, string, string) (bool, error) {
	return false, f.recipientErr
}

func TestRecipientLookupFailureResolvesNoSendIntent(t *testing.T) {
	fixture := &sendFixture{recipientErr: errors.New("verification store unavailable")}
	sender := &durableSender{channel: fixture, store: fixture, guard: recipients.NewDispatchGuard(fixture)}
	execution := shadway.Execution{IdempotencyKey: "exec:task:0:1", Credentials: shadway.Credentials{Ref: "+14155550000"}, Action: shadway.Action{Name: sms.ActionSend, Params: map[string]any{"to": "+14155552671"}}}
	for range 2 {
		result, err := sender.Execute(context.Background(), execution)
		if err != nil || result.Err != "recipient_verification_unavailable" || result.Indeterminate {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	}
	if fixture.calls != 0 || len(fixture.result) == 0 {
		t.Fatalf("provider calls=%d persisted result=%s", fixture.calls, fixture.result)
	}
}

func TestRecipientLookupFailureWithPersistenceFailureCannotSendOnReplay(t *testing.T) {
	fixture := &sendFixture{recipientErr: errors.New("verification store unavailable"), completeErr: errors.New("intent store unavailable")}
	sender := &durableSender{channel: fixture, store: fixture, guard: recipients.NewDispatchGuard(fixture)}
	execution := shadway.Execution{IdempotencyKey: "exec:task:0:1", Credentials: shadway.Credentials{Ref: "+14155550000"}, Action: shadway.Action{Name: sms.ActionSend, Params: map[string]any{"to": "+14155552671"}}}
	first, err := sender.Execute(context.Background(), execution)
	if err == nil || !first.Indeterminate {
		t.Fatalf("first result=%+v err=%v", first, err)
	}
	fixture.recipientErr = nil
	replayed, err := sender.Execute(context.Background(), execution)
	if err != nil || !replayed.Indeterminate || fixture.calls != 0 {
		t.Fatalf("replayed result=%+v provider calls=%d err=%v", replayed, fixture.calls, err)
	}
}

func TestUnverifiedSMSNeverDispatches(t *testing.T) {
	fixture := &sendFixture{}
	sender := &durableSender{channel: fixture, store: fixture, guard: recipients.NewDispatchGuard(fixture)}
	execution := shadway.Execution{IdempotencyKey: "exec:task:0:1", Credentials: shadway.Credentials{Ref: "+14155550000"}, Action: shadway.Action{Name: sms.ActionSend, Params: map[string]any{"to": "+14155552671"}}}
	for range 2 {
		result, err := sender.Execute(context.Background(), execution)
		if err != nil || result.Err != "recipient_not_permitted" || result.Indeterminate {
			t.Fatalf("result=%+v err=%v", result, err)
		}
	}
	if fixture.calls != 0 {
		t.Fatal("unverified destination reached provider")
	}
}

func TestMessageLookupRequiresTenantOwnership(t *testing.T) {
	cases := []struct {
		name      string
		owns      bool
		storeErr  error
		wantCalls int
	}{
		{name: "other tenant"},
		{name: "unavailable registry", storeErr: errors.New("database unavailable")},
		{name: "owned", owns: true, wantCalls: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &sendFixture{owns: tc.owns, ownershipErr: tc.storeErr, outcome: shadway.Result{OK: true}}
			sender := &durableSender{store: fixture, channel: fixture}
			result, err := sender.Execute(context.Background(), shadway.Execution{IdempotencyKey: "exec:task:0:1", Action: shadway.Action{Name: sms.ActionGetMessage, Params: map[string]any{"message_id": "message"}}})
			if fixture.calls != tc.wantCalls {
				t.Fatalf("provider calls=%d", fixture.calls)
			}
			if tc.storeErr != nil && err == nil {
				t.Fatal("ownership outage ignored")
			}
			if !tc.owns && tc.storeErr == nil && result.Err != "sms_message_not_found" {
				t.Fatalf("unowned lookup=%+v", result)
			}
		})
	}
}
