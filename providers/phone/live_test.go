package phone_test

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/phone"
	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retelltest"
)

// newLiveControl builds a provider over the fake backend and returns its live
// control surface, the public face of the Retell client the durable driver uses.
func newLiveControl(t *testing.T, srv *retelltest.Server) phone.LiveControl {
	t.Helper()
	p, err := phone.New(phone.Config{
		APIKey: retelltest.APIKey, BaseURL: srv.URL(),
		VoiceAgentID: "agent_default", Store: newMemStore(),
		Clock: memClock{now: time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p.LiveControl()
}

// TestLiveControlStopAndUpdate proves the live-call surface reaches the vendor:
// a stop ends the seeded call, an update pushes dynamic variables, and both are
// recorded by the fake backend.
func TestLiveControlStopAndUpdate(t *testing.T) {
	srv := retelltest.NewServer()
	defer srv.Close()
	srv.SeedCall("call_live", "ongoing", "")
	ctx := context.Background()
	lc := newLiveControl(t, srv)

	if err := lc.UpdateLiveCall(ctx, "call_live", phone.LiveUpdate{
		DynamicVariables: map[string]string{"max_spend_minor": "2500"}, TriggerResponse: true,
	}); err != nil {
		t.Fatalf("update: %v", err)
	}
	got := srv.LiveUpdates("call_live")
	if len(got) != 1 || got[0].FieldsToOverride == nil ||
		got[0].FieldsToOverride.OverrideDynamicVariables["max_spend_minor"] != "2500" {
		t.Fatalf("live updates = %+v, want one push of max_spend_minor=2500", got)
	}
	if got[0].CallControl == nil || !got[0].CallControl.TriggerResponse {
		t.Fatalf("live update = %+v, want call_control.trigger_response=true", got)
	}

	if err := lc.StopCall(ctx, "call_live"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if stops := srv.Stops(); len(stops) != 1 || stops[0] != "call_live" {
		t.Fatalf("stops = %v, want [call_live]", stops)
	}
}

// TestLiveControlNotFound proves a stop or update against a call the backend does
// not hold surfaces as NotFound, which the driver reads as already-done rather
// than a failure to retry.
func TestLiveControlNotFound(t *testing.T) {
	srv := retelltest.NewServer()
	defer srv.Close()
	ctx := context.Background()
	lc := newLiveControl(t, srv)

	err := lc.StopCall(ctx, "call_missing")
	if err == nil || !lc.NotFound(err) {
		t.Fatalf("stop missing call err = %v, want a NotFound error", err)
	}
}
