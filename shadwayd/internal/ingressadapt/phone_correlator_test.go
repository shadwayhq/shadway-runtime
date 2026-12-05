package ingressadapt_test

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ingressadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// TestCorrelatePhoneOutbound proves an outbound call event resolves to the task
// that placed it — by the Retell call id, and by the operation id (adopting the
// provider call id onto a row that predated it).
func TestCorrelatePhoneOutbound(t *testing.T) {
	s, pool := testStore(t)
	orgID, taskID := seedRunnableTask(t, s, pool)
	ctx := context.Background()
	c := ingressadapt.NewCorrelator(s)

	// A placed call with its provider id already captured.
	const opID, callID = "exec:t:0:0", "call_known"
	if _, _, err := s.ClaimPhoneCall(ctx, storage.NewPhoneCall{
		OperationID: opID, OrgID: orgID, Mode: "test", TaskID: taskID, Action: "phone.call",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AdvancePhoneCall(ctx, opID, storage.PhoneCallUpdate{Status: storage.CallRegistered, ProviderCallID: callID}); err != nil {
		t.Fatal(err)
	}
	got, _, err := c.Correlate(ctx, "phone", []string{"call:" + callID, "operation:" + opID, "number:+13025550123"})
	if err != nil {
		t.Fatal(err)
	}
	if got != taskID {
		t.Fatalf("correlate by call id = %q, want task %q", got, taskID)
	}

	// A second call whose provider id is NOT yet captured: an early call_started
	// arriving before the create response persisted. Resolving by operation id must
	// adopt the provider id onto the row.
	const opID2, callID2 = "exec:t:1:0", "call_early"
	if _, _, err := s.ClaimPhoneCall(ctx, storage.NewPhoneCall{
		OperationID: opID2, OrgID: orgID, Mode: "test", TaskID: taskID, Action: "phone.call",
	}); err != nil {
		t.Fatal(err)
	}
	got, _, err = c.Correlate(ctx, "phone", []string{"call:" + callID2, "operation:" + opID2})
	if err != nil {
		t.Fatal(err)
	}
	if got != taskID {
		t.Fatalf("correlate by operation id = %q, want task %q", got, taskID)
	}
	adopted, err := s.GetPhoneCall(ctx, opID2)
	if err != nil || adopted.ProviderCallID != callID2 {
		t.Fatalf("provider id not adopted: %+v err %v", adopted, err)
	}
}

// TestCorrelatePhoneOrphan proves an inbound event that matches only a number key
// resolves to no task — v1 records inbound calls as tenant-scoped orphans.
func TestCorrelatePhoneOrphan(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	c := ingressadapt.NewCorrelator(s)

	got, _, err := c.Correlate(ctx, "phone", []string{"number:+13025559999", "call:call_unknown"})
	if err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("unmatched inbound event resolved to task %q, want orphan", got)
	}
}

// TestCorrelatePhoneCallback proves a call someone made to the workspace
// reaches the job recorded on the call when it was answered, and that a call
// recorded with no job reaches none.
func TestCorrelatePhoneCallback(t *testing.T) {
	s, pool := testStore(t)
	orgID, taskID := seedRunnableTask(t, s, pool)
	ctx := context.Background()
	c := ingressadapt.NewCorrelator(s)
	tm, err := s.LoadMandateForTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}

	withJob, noJob := "call_cb_"+taskID, "call_nojob_"+taskID
	for id, mandate := range map[string]string{withJob: tm.MandateID, noJob: ""} {
		if _, err := s.RecordInboundCall(ctx, storage.InboundCall{
			ProviderCallID: id, OrgID: orgID, Mode: "test", From: "+15105550172", To: "+14155550142",
			MandateID: mandate, At: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}

	got, key, err := c.Correlate(ctx, "phone", []string{"call:" + withJob, "number:+14155550142", "callback:" + withJob})
	if err != nil || got != taskID || key != "callback:"+withJob {
		t.Fatalf("callback = %q via %q err=%v, want task %q", got, key, err, taskID)
	}
	got, _, err = c.Correlate(ctx, "phone", []string{"call:" + noJob, "callback:" + noJob})
	if err != nil || got != "" {
		t.Fatalf("a call with no job resolved to %q err=%v", got, err)
	}
}
