package ingressinbox

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/ingress"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ingresshttp"
)

// TestEncodeDecode proves a held event comes back as the pipeline needs it:
// every field intact and every number with its exact digits.
func TestEncodeDecode(t *testing.T) {
	ev := ingress.RawEvent{
		Provider: "phone", ProviderEventID: "call_ended:c_1", Capability: "phone", Kind: "phone.call_ended",
		CorrelationKeys: []string{"call:c_1"},
		Payload: map[string]any{
			"call_id": "c_1", "duration_ms": int64(9007199254740993), "to": []string{"+15550100"},
		},
		Proof: "phone://call/c_1", ReceivedAt: time.Date(2026, 9, 30, 12, 0, 0, 123456789, time.UTC),
	}
	body, err := Encode(ev)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Decode(body)
	if err != nil {
		t.Fatal(err)
	}
	if got.Provider != ev.Provider || got.ProviderEventID != ev.ProviderEventID || got.Kind != ev.Kind ||
		got.Capability != ev.Capability || got.Proof != ev.Proof || !got.ReceivedAt.Equal(ev.ReceivedAt) ||
		len(got.CorrelationKeys) != 1 || got.CorrelationKeys[0] != "call:c_1" {
		t.Fatalf("decoded %+v, want %+v", got, ev)
	}
	if n, ok := got.Payload["duration_ms"].(json.Number); !ok || n.String() != "9007199254740993" {
		t.Fatalf("duration_ms = %#v, want the exact integer", got.Payload["duration_ms"])
	}
	if s, ok := got.Payload["call_id"].(string); !ok || s != "c_1" {
		t.Fatalf("call_id = %#v", got.Payload["call_id"])
	}
}

// TestEncodeRefusesArtifacts proves an event with lazily fetched artifact
// content is refused in a way the edge reads as "route it inline".
func TestEncodeRefusesArtifacts(t *testing.T) {
	_, err := Encode(ingress.RawEvent{Provider: "mailbox", ProviderEventID: "m_1", Artifacts: []artifact.Pending{{}}})
	if !errors.Is(err, ErrNotPersistable) || !errors.Is(err, ingresshttp.ErrNotHeld) {
		t.Fatalf("err = %v, want ErrNotPersistable wrapping ErrNotHeld", err)
	}
}

// TestOrgLimiter proves the per-tenant bucket spends its burst, then asks for
// a wait that matches its rate, refills with time, and never limits an event
// that wakes no tenant or one tenant on another's account.
func TestOrgLimiter(t *testing.T) {
	now := time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
	l := newOrgLimiter(2, 2, func() time.Time { return now })
	for i := 0; i < 2; i++ {
		if _, ok := l.reserve("org_a"); !ok {
			t.Fatalf("event %d within the burst was limited", i)
		}
	}
	wait, ok := l.reserve("org_a")
	if ok || wait <= 0 || wait > time.Second {
		t.Fatalf("over the burst = %v, %v; want limited with a wait under 1s", wait, ok)
	}
	if _, ok := l.reserve("org_b"); !ok {
		t.Fatal("another tenant was limited by org_a's burst")
	}
	if _, ok := l.reserve(""); !ok {
		t.Fatal("an event that wakes no tenant was limited")
	}
	now = now.Add(time.Second)
	if _, ok := l.reserve("org_a"); !ok {
		t.Fatal("org_a did not refill after a second")
	}
}
