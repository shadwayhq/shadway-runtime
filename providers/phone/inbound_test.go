package phone_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/phone"
	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retelltest"
)

func newInboundProvider(t *testing.T, srv *retelltest.Server) *phone.Provider {
	t.Helper()
	p, err := phone.New(phone.Config{
		APIKey: retelltest.APIKey, BaseURL: srv.URL(),
		Store: newMemStore(), Clock: memClock{now: time.Now()},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// TestInboundVerifyAndParse proves a signed inbound delivery verifies and parses,
// and a forged one is refused before parsing.
func TestInboundVerifyAndParse(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	p := newInboundProvider(t, srv)
	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"call_inbound":{"from_number":"+14155550100","to_number":"+13025550123"}}`)

	if err := p.VerifyWebhook(context.Background(), srv.SignDelivery(body, now), body, now); err != nil {
		t.Fatalf("signed delivery should verify: %v", err)
	}
	if err := p.VerifyWebhook(context.Background(), http.Header{}, body, now); err == nil {
		t.Fatal("unsigned inbound delivery must be refused")
	}

	call, err := phone.ParseInboundCall(body)
	if err != nil {
		t.Fatal(err)
	}
	if call.ToNumber != "+13025550123" || call.FromNumber != "+14155550100" {
		t.Fatalf("parsed call = %+v", call)
	}
}

// TestInboundResponseEncoding proves an accept encodes the agent override and a
// zero decision encodes an empty call_inbound (the fail-closed reject).
func TestInboundResponseEncoding(t *testing.T) {
	accept, err := phone.EncodeInboundResponse(phone.InboundDecision{
		OverrideAgentID: "agent_default", OverrideAgentVersion: 7,
		Metadata: map[string]string{"shadway_agent_id": "agt_1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]map[string]any
	if err := json.Unmarshal(accept, &got); err != nil {
		t.Fatal(err)
	}
	if got["call_inbound"]["override_agent_id"] != "agent_default" {
		t.Fatalf("accept response = %s", accept)
	}
	if got["call_inbound"]["override_agent_version"].(float64) != 7 {
		t.Fatalf("version not encoded: %s", accept)
	}

	reject, err := phone.EncodeInboundResponse(phone.InboundDecision{})
	if err != nil {
		t.Fatal(err)
	}
	var rejectGot map[string]map[string]any
	if err := json.Unmarshal(reject, &rejectGot); err != nil {
		t.Fatal(err)
	}
	if _, present := rejectGot["call_inbound"]["override_agent_id"]; present {
		t.Fatalf("reject must carry no agent override: %s", reject)
	}
}
