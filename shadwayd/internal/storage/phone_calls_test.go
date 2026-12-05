package storage

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// TestPhoneCallClaimReplay proves the two-phase claim inserts once: the first
// caller owns the dispatch, and a replay under the same operation id gets the
// original record back with inserted=false — the floor of the no-redial rule.
func TestPhoneCallClaimReplay(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	opID := "exec:" + mandateID + ":0:0"

	claim := NewPhoneCall{
		OperationID: opID, OrgID: orgID, Mode: "test", TaskID: taskID,
		Ref: "phone://call", Action: "phone.call", FromNumber: "+13025550107", ToNumber: "+13025550999",
	}
	first, inserted, err := s.ClaimPhoneCall(ctx, claim)
	if err != nil || !inserted {
		t.Fatalf("first claim inserted=%v err=%v, want inserted", inserted, err)
	}
	if first.Status != CallAttempting {
		t.Fatalf("fresh claim status = %s, want attempting", first.Status)
	}
	replay, inserted, err := s.ClaimPhoneCall(ctx, claim)
	if err != nil {
		t.Fatal(err)
	}
	if inserted {
		t.Fatal("replay must not insert a second row")
	}
	if replay.OperationID != first.OperationID {
		t.Fatalf("replay = %s, want original %s", replay.OperationID, first.OperationID)
	}
}

// TestPhoneCallMonotonicStatus proves a promotion only advances: an out-of-order
// or duplicate event cannot regress a call that already reached a later state, and
// the provider id is adopted exactly once.
func TestPhoneCallMonotonicStatus(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	opID := "exec:" + mandateID + ":0:0"

	if _, _, err := s.ClaimPhoneCall(ctx, NewPhoneCall{
		OperationID: opID, OrgID: orgID, Mode: "test", TaskID: taskID, Action: "phone.call",
	}); err != nil {
		t.Fatal(err)
	}
	callID := "call_" + ids.New("x")
	if _, err := s.AdvancePhoneCall(ctx, opID, PhoneCallUpdate{Status: CallRegistered, ProviderCallID: callID}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AdvancePhoneCall(ctx, opID, PhoneCallUpdate{Status: CallEnded}); err != nil {
		t.Fatal(err)
	}
	// A late duplicate call_started must not regress an ended call, and must not
	// overwrite the adopted provider id.
	got, err := s.AdvancePhoneCall(ctx, opID, PhoneCallUpdate{Status: CallOngoing, ProviderCallID: "call_other"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != CallEnded {
		t.Fatalf("status regressed to %s, want ended to stand", got.Status)
	}
	if got.ProviderCallID != callID {
		t.Fatalf("provider id overwritten to %s, want %s", got.ProviderCallID, callID)
	}

	byProvider, err := s.GetPhoneCallByProviderID(ctx, callID)
	if err != nil || byProvider.OperationID != opID {
		t.Fatalf("lookup by provider id = %+v err %v", byProvider, err)
	}
}
