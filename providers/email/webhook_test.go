package email_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/email"
	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resendtest"
)

func newTranslator(t *testing.T, srv *resendtest.Server) (*email.Provider, func([]byte) http.Header) {
	t.Helper()
	p, err := email.New(email.Config{
		APIKey:        "re_test",
		BaseURL:       srv.URL(),
		WebhookSecret: resendtest.WebhookSecret,
		Store:         newMemStore(),
		Clock:         memClock{now: testNow},
	})
	if err != nil {
		t.Fatal(err)
	}
	sign := func(body []byte) http.Header { return srv.SignDelivery("evt_1", body, testNow) }
	return p, sign
}

// TestTranslateRoutesDeliveryOutcomes proves each terminal delivery event maps
// to its kind, correlates by Resend id, and carries the normalized payload.
func TestTranslateRoutesDeliveryOutcomes(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	p, sign := newTranslator(t, srv)
	tr := p.Descriptor().Translator

	body := []byte(`{"type":"email.bounced","created_at":"2026-08-12T09:31:00Z",` +
		`"data":{"email_id":"re_9","message_id":"<Abc@Mail.Example.COM>","to":["bad@example.com"],` +
		`"subject":"quote","bounce":{"message":"mailbox does not exist","type":"Permanent"}}}`)

	ev, ok, err := tr.Translate(context.Background(), sign(body), body, testNow)
	if err != nil || !ok {
		t.Fatalf("translate = ok:%v err:%v", ok, err)
	}
	if ev.Kind != email.KindBounced {
		t.Fatalf("kind = %q, want %q", ev.Kind, email.KindBounced)
	}
	if len(ev.CorrelationKeys) != 1 || ev.CorrelationKeys[0] != "message:re_9" {
		t.Fatalf("correlation keys = %v", ev.CorrelationKeys)
	}
	// The RFC id is canonicalized: brackets stripped, domain lower-cased.
	if got := ev.Payload["rfc_message_id"]; got != "Abc@mail.example.com" {
		t.Fatalf("rfc_message_id = %q, want canonicalized", got)
	}
	if ev.Payload["reason"] != "mailbox does not exist" {
		t.Fatalf("reason = %v", ev.Payload["reason"])
	}
	if ev.ProviderEventID != "evt_1" {
		t.Fatalf("provider event id = %q, want svix-id", ev.ProviderEventID)
	}
}

// TestTranslateDropsUnroutedEvents proves engagement and in-flight events are
// authentic but not routed (ok=false, nil error).
func TestTranslateDropsUnroutedEvents(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	p, sign := newTranslator(t, srv)
	tr := p.Descriptor().Translator

	for _, typ := range []string{"email.sent", "email.opened", "email.clicked", "email.delivery_delayed"} {
		body := []byte(`{"type":"` + typ + `","created_at":"2026-08-12T09:31:00Z","data":{"email_id":"re_x"}}`)
		ev, ok, err := tr.Translate(context.Background(), sign(body), body, testNow)
		if err != nil {
			t.Fatalf("%s: unexpected error %v", typ, err)
		}
		if ok {
			t.Fatalf("%s: routed %+v, want dropped", typ, ev)
		}
	}
}

// TestTranslateRejectsBadSignature proves verification happens before parsing:
// a tampered body under a stale/forged signature is an error, not a drop.
func TestTranslateRejectsBadSignature(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	p, sign := newTranslator(t, srv)
	tr := p.Descriptor().Translator

	body := []byte(`{"type":"email.delivered","data":{"email_id":"re_1"}}`)
	hdr := sign(body)
	tampered := []byte(`{"type":"email.delivered","data":{"email_id":"re_INJECTED"}}`)
	if _, ok, err := tr.Translate(context.Background(), hdr, tampered, testNow); ok || err == nil {
		t.Fatal("tampered body under a valid signature must fail verification")
	}

	// A delivery outside the timestamp tolerance is rejected as a possible replay.
	late := testNow.Add(10 * time.Minute)
	if _, ok, err := tr.Translate(context.Background(), sign(body), body, late); ok || err == nil {
		t.Fatal("stale delivery must be rejected")
	}
}
