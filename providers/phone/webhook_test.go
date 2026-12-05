package phone_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/phone"
	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retelltest"
)

func newTranslator(t *testing.T, srv *retelltest.Server) provider.Translator {
	t.Helper()
	p, err := phone.New(phone.Config{
		APIKey: retelltest.APIKey, BaseURL: srv.URL(),
		Store: newMemStore(), Clock: memClock{now: time.Now()},
	})
	if err != nil {
		t.Fatal(err)
	}
	d := p.Descriptor()
	if d.Translator == nil {
		t.Fatal("descriptor should carry a translator when a webhook secret is available")
	}
	return d.Translator
}

// TestTranslatorRejectsForgedSignature proves an unsigned or wrongly-signed
// delivery is refused (an error), never translated — the verify-before-parse
// contract.
func TestTranslatorRejectsForgedSignature(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	tr := newTranslator(t, srv)
	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"event":"call_ended","call":{"call_id":"call_1","call_status":"ended"}}`)

	// No signature header at all.
	if _, ok, err := tr.Translate(context.Background(), http.Header{}, body, now); ok || err == nil {
		t.Fatal("unsigned delivery must be refused")
	}
	// A signature over DIFFERENT bytes must not verify this body.
	forged := srv.SignDelivery([]byte(`{"event":"call_ended","call":{"call_id":"other"}}`), now)
	if _, ok, err := tr.Translate(context.Background(), forged, body, now); ok || err == nil {
		t.Fatal("a signature over other bytes must not verify")
	}
}

// TestTranslatorStaleDelivery proves a delivery whose timestamp is outside the
// tolerance window is refused as a possible replay.
func TestTranslatorStaleDelivery(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	tr := newTranslator(t, srv)
	signedAt := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"event":"call_ended","call":{"call_id":"call_1","call_status":"ended"}}`)
	hdr := srv.SignDelivery(body, signedAt)

	// Verified an hour later: outside the 5-minute window.
	if _, ok, err := tr.Translate(context.Background(), hdr, body, signedAt.Add(time.Hour)); ok || err == nil {
		t.Fatal("a stale delivery must be refused")
	}
}

// TestTranslatorUnroutedEvent proves an authentic but non-routed event is
// dropped (ok=false, nil error), not surfaced as an error.
func TestTranslatorUnroutedEvent(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	tr := newTranslator(t, srv)
	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"event":"call_transferred","call":{"call_id":"call_1","call_status":"ongoing"}}`)
	hdr := srv.SignDelivery(body, now)

	ev, ok, err := tr.Translate(context.Background(), hdr, body, now)
	if err != nil {
		t.Fatalf("an authentic unrouted event must not error: %v", err)
	}
	if ok {
		t.Fatalf("an unrouted event must not route: %+v", ev)
	}
}

// TestTranslatorCorrelationKeys proves a routed event carries the operation-id
// correlation key derived from call metadata, so a webhook that beats the create
// response can adopt the call.
func TestTranslatorCorrelationKeys(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	tr := newTranslator(t, srv)
	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"event":"call_started","call":{"call_id":"call_1","call_status":"ongoing",` +
		`"direction":"outbound","from_number":"+13025550123","to_number":"+14155550100",` +
		`"metadata":{"shadway_operation_id":"exec:t:0:0"}}}`)
	hdr := srv.SignDelivery(body, now)

	ev, ok, err := tr.Translate(context.Background(), hdr, body, now)
	if err != nil || !ok {
		t.Fatalf("routed event = ok:%v err:%v", ok, err)
	}
	want := map[string]bool{"call:call_1": true, "operation:exec:t:0:0": true, "number:+13025550123": true}
	for _, k := range ev.CorrelationKeys {
		delete(want, k)
	}
	if len(want) != 0 {
		t.Fatalf("missing correlation keys %v (got %v)", want, ev.CorrelationKeys)
	}
	if ev.ProviderEventID != "call_1:call_started" {
		t.Fatalf("ProviderEventID = %q, want call_1:call_started", ev.ProviderEventID)
	}
}

func TestTranslatorCarriesFinalCallInterval(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	tr := newTranslator(t, srv)
	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"event":"call_analyzed","call":{"call_id":"call_1","call_status":"ended",` +
		`"start_timestamp":1787227200000,"end_timestamp":1787227260123,"duration_ms":60123}}`)
	ev, ok, err := tr.Translate(context.Background(), srv.SignDelivery(body, now), body, now)
	if err != nil || !ok {
		t.Fatalf("translate = ok:%v err:%v", ok, err)
	}
	for key, want := range map[string]int64{
		"start_timestamp": 1787227200000,
		"end_timestamp":   1787227260123,
		"duration_ms":     60123,
	} {
		if got, ok := ev.Payload[key].(int64); !ok || got != want {
			t.Errorf("%s = %v, want %d", key, ev.Payload[key], want)
		}
	}
}
