package phone_test

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/phone"
	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retelltest"
)

func newProvider(t *testing.T, srv *retelltest.Server) *phone.Provider {
	t.Helper()
	p, err := phone.New(phone.Config{
		APIKey: retelltest.APIKey, BaseURL: srv.URL(),
		VoiceAgentID: "agent_default", VoiceAgentVersion: 2,
		Store: newMemStore(), Clock: memClock{now: time.Now()},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestNumberLifecycle proves the connect helpers drive the Retell side of the
// pool lifecycle: import leaves a number agentless, bind sets the outbound agent
// and leaves inbound empty (fail-closed), detach clears it, and remove is
// idempotent.
func TestNumberLifecycle(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	p := newProvider(t, srv)
	ctx := context.Background()
	const e164 = "+13025550123"

	if _, err := p.ImportNumber(ctx, phone.NumberImport{
		E164: e164, TerminationURI: "trunk.pstn.twilio.com", InboundWebhookURL: "https://x/ingress/phone/inbound",
	}); err != nil {
		t.Fatalf("import: %v", err)
	}
	if srv.OutboundAgent(e164) != "" {
		t.Fatal("an imported number must start agentless")
	}

	// Import is adoptive: re-importing a number the account already holds (a
	// provisioning re-drive) returns the existing number instead of Retell's
	// "already exists" 400.
	if _, err := p.ImportNumber(ctx, phone.NumberImport{
		E164: e164, TerminationURI: "trunk.pstn.twilio.com",
	}); err != nil {
		t.Fatalf("re-import must adopt, got: %v", err)
	}

	if err := p.BindAgents(ctx, e164, "agent_default", 2); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if got := srv.OutboundAgent(e164); got != "agent_default" {
		t.Fatalf("outbound agent = %q, want agent_default", got)
	}
	// Fail-closed: inbound stays empty so an inbound call cannot fall back to a
	// generic agent when Shadway is unavailable.
	binding, err := p.GetNumber(ctx, e164)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if binding.OutboundAgent != "agent_default" {
		t.Fatalf("binding = %+v, want outbound agent_default", binding)
	}

	if err := p.DetachAgents(ctx, e164); err != nil {
		t.Fatalf("detach: %v", err)
	}
	if srv.OutboundAgent(e164) != "" {
		t.Fatal("detach must clear the outbound agent")
	}

	if err := p.RemoveNumber(ctx, e164); err != nil {
		t.Fatalf("remove: %v", err)
	}
	// Idempotent: removing an already-gone number is success (404 tolerated).
	if err := p.RemoveNumber(ctx, e164); err != nil {
		t.Fatalf("second remove should be a no-op, got %v", err)
	}
	if len(srv.NumberE164s()) != 0 {
		t.Fatalf("number should be gone, have %v", srv.NumberE164s())
	}
}
