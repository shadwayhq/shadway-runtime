package mailbox

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/composio"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/composiotest"
)

// newTestTranslator wires a translator over the fake backend, with real
// mailers so the id-only follow-up fetch exercises the wire path.
func newTestTranslator(t *testing.T) (*translator, *composiotest.Server) {
	t.Helper()
	srv := composiotest.NewServer()
	t.Cleanup(srv.Close)
	client, err := composio.NewClient(composio.Config{APIKey: "k", BaseURL: srv.URL()})
	if err != nil {
		t.Fatal(err)
	}
	mailers := make(map[string]mailer, 2)
	for toolkit, m := range composio.Mailers(client) {
		mailers[toolkit] = m
	}
	return &translator{secret: composiotest.WebhookSecret, mailers: mailers}, srv
}

// envelope builds a signed delivery for the given trigger slug and data.
func envelope(t *testing.T, srv *composiotest.Server, deliveryID, slug string, data map[string]any, at time.Time) (http.Header, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"id":   "msg_" + deliveryID,
		"type": "trigger.message",
		"metadata": map[string]any{
			"trigger_slug":         slug,
			"trigger_id":           "ti_1",
			"connected_account_id": "ca_1",
			"user_id":              "usr_1",
		},
		"data":      data,
		"timestamp": at.Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv.SignDelivery(deliveryID, body, at), body
}

var gmailTriggerData = map[string]any{
	"message_id":        "m_in",
	"thread_id":         "t_in",
	"sender":            "supplier@x.com",
	"to":                "me@x.com",
	"subject":           "re: quote",
	"message_text":      "our price is 3.80",
	"message_timestamp": "2026-08-12T09:30:00Z",
}

// signedFor builds a signed delivery whose connection identity (user_id) is a
// mailbox address, so the self-authored check has an address to compare against.
func signedFor(t *testing.T, srv *composiotest.Server, deliveryID, ownerAddr string, data map[string]any, at time.Time) (http.Header, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"id":   "msg_" + deliveryID,
		"type": "trigger.message",
		"metadata": map[string]any{
			"trigger_slug":         "GMAIL_NEW_GMAIL_MESSAGE",
			"trigger_id":           "ti_1",
			"connected_account_id": "ca_1",
			"user_id":              ownerAddr,
		},
		"data":      data,
		"timestamp": at.Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv.SignDelivery(deliveryID, body, at), body
}

// TestTranslateDropsSelfAuthored pins that the mailbox's own message re-entering
// the INBOX (a forward back to this address, a list post, a cc to self) is
// acknowledged and dropped, while a genuine counterparty reply on the same
// connection still routes.
func TestTranslateDropsSelfAuthored(t *testing.T) {
	t.Parallel()
	tr, srv := newTestTranslator(t)
	at := time.Date(2026, 8, 27, 20, 0, 0, 0, time.UTC)
	owner := "me@company.com"

	echo := map[string]any{
		"message_id": "m_echo", "thread_id": "t1",
		"sender": "\"Me\" <me@company.com>", "to": "them@vendor.com",
		"subject": "re: quote", "message_text": "our own words", "message_timestamp": at.Format(time.RFC3339),
	}
	hdr, body := signedFor(t, srv, "echo", owner, echo, at)
	if _, ok, err := tr.Translate(context.Background(), hdr, body, at); ok || err != nil {
		t.Fatalf("self-authored delivery: ok=%v err=%v, want dropped (false, nil)", ok, err)
	}

	reply := map[string]any{
		"message_id": "m_reply", "thread_id": "t1",
		"sender": "Them <them@vendor.com>", "to": "me@company.com",
		"subject": "re: quote", "message_text": "3pm works", "message_timestamp": at.Format(time.RFC3339),
	}
	hdr, body = signedFor(t, srv, "reply", owner, reply, at)
	ev, ok, err := tr.Translate(context.Background(), hdr, body, at)
	if err != nil || !ok {
		t.Fatalf("counterparty reply: ok=%v err=%v, want routed", ok, err)
	}
	if ev.Payload["from"] != "Them <them@vendor.com>" {
		t.Fatalf("routed the wrong message: %v", ev.Payload["from"])
	}
}

func TestTranslateGmailDelivery(t *testing.T) {
	t.Parallel()
	tr, srv := newTestTranslator(t)
	hdr, body := envelope(t, srv, "wh_1", "GMAIL_NEW_GMAIL_MESSAGE", gmailTriggerData, testNow)

	ev, ok, err := tr.Translate(context.Background(), hdr, body, testNow)
	if err != nil || !ok {
		t.Fatalf("Translate = ok:%v err:%v", ok, err)
	}
	if ev.Provider != "mailbox" || ev.Capability != "mailbox" || ev.Kind != KindReceived {
		t.Fatalf("event identity = %+v", ev)
	}
	if ev.ProviderEventID != "wh_1" {
		t.Fatalf("ProviderEventID = %q, want the webhook-id header", ev.ProviderEventID)
	}
	wantKeys := []string{"account:ca_1", "thread:t_in", "message:m_in"}
	if !slices.Equal(ev.CorrelationKeys, wantKeys) {
		t.Fatalf("CorrelationKeys = %v, want %v", ev.CorrelationKeys, wantKeys)
	}
	if ev.Payload["from"] != "supplier@x.com" || ev.Payload["body_text"] != "our price is 3.80" {
		t.Fatalf("Payload = %+v", ev.Payload)
	}
	if ev.Proof != "mailbox://message/m_in" || !ev.ReceivedAt.Equal(testNow) {
		t.Fatalf("Proof/ReceivedAt = %q / %v", ev.Proof, ev.ReceivedAt)
	}
	// The rich payload needs no follow-up fetch.
	if calls := srv.ExecuteCalls(""); len(calls) != 0 {
		t.Fatalf("gmail delivery caused %d backend calls", len(calls))
	}
}

// TestTranslateBridgesReplyByRFCMessageID proves the cross-provider bridge: a
// reply carrying In-Reply-To and References (angle brackets and all) surfaces
// typed rfc822 correlation keys — brackets stripped — so a message this
// platform sent through a different provider can be traced to its mandate. The
// keys are ordered most-specific first, with the direct parent ahead of the
// ancestry, and the account scope leads so no forged id can reach another
// tenant.
func TestTranslateBridgesReplyByRFCMessageID(t *testing.T) {
	t.Parallel()
	tr, srv := newTestTranslator(t)
	data := map[string]any{
		"message_id":        "m_reply",
		"thread_id":         "t_conv",
		"sender":            "supplier@x.com",
		"to":                "agent@updates.acme.com",
		"subject":           "re: your order",
		"message_text":      "confirmed",
		"message_timestamp": "2026-08-12T10:00:00Z",
		"rfc822_message_id": "<reply-abc@mail.x.com>",
		"in_reply_to":       "<sent-123@updates.acme.com>",
		"references":        "<root-000@updates.acme.com>, <sent-123@updates.acme.com>",
	}
	hdr, body := envelope(t, srv, "wh_bridge", "GMAIL_NEW_GMAIL_MESSAGE", data, testNow)

	ev, ok, err := tr.Translate(context.Background(), hdr, body, testNow)
	if err != nil || !ok {
		t.Fatalf("Translate = ok:%v err:%v", ok, err)
	}
	wantKeys := []string{
		"account:ca_1",
		"thread:t_conv",
		"rfc822:sent-123@updates.acme.com",
		"rfc822:root-000@updates.acme.com",
		"rfc822:sent-123@updates.acme.com",
		"message:m_reply",
	}
	if !slices.Equal(ev.CorrelationKeys, wantKeys) {
		t.Fatalf("CorrelationKeys = %v, want %v", ev.CorrelationKeys, wantKeys)
	}
	// The reply's own Message-ID (brackets stripped) rides the payload for
	// evidence, distinct from the parent it answers.
	if ev.Payload["rfc_message_id"] != "reply-abc@mail.x.com" {
		t.Fatalf("rfc_message_id = %v, want the stripped reply id", ev.Payload["rfc_message_id"])
	}
}

// TestTranslateOutlookDelivery: the id-only push forces a follow-up fetch
// through the account's mailer, which also supplies the thread identity.
func TestTranslateOutlookDelivery(t *testing.T) {
	t.Parallel()
	tr, srv := newTestTranslator(t)
	srv.Respond("OUTLOOK_GET_MESSAGE", map[string]any{
		"id": "m_o", "conversationId": "t_o", "sender": "supplier@x.com",
		"to_recipients": []any{"me@x.com"}, "subject": "re: quote",
		"body_preview": "3.95 works", "sent_date_time": "2026-08-12T09:45:00Z",
		// Graph's RFC headers, proving Outlook's distinct key spellings.
		"internetMessageId": "<reply-o@outlook.com>", "in_reply_to": "<sent-9@updates.acme.com>",
	})
	hdr, body := envelope(t, srv, "wh_2", "OUTLOOK_MESSAGE_TRIGGER", map[string]any{"id": "m_o"}, testNow)

	ev, ok, err := tr.Translate(context.Background(), hdr, body, testNow)
	if err != nil || !ok {
		t.Fatalf("Translate = ok:%v err:%v", ok, err)
	}
	wantKeys := []string{"account:ca_1", "thread:t_o", "rfc822:sent-9@updates.acme.com", "message:m_o"}
	if !slices.Equal(ev.CorrelationKeys, wantKeys) {
		t.Fatalf("CorrelationKeys = %v, want %v", ev.CorrelationKeys, wantKeys)
	}
	if ev.Payload["rfc_message_id"] != "reply-o@outlook.com" {
		t.Fatalf("rfc_message_id = %v", ev.Payload["rfc_message_id"])
	}
	if ev.Payload["body_text"] != "3.95 works" || ev.Payload["thread_id"] != "t_o" {
		t.Fatalf("Payload = %+v", ev.Payload)
	}
	fetches := srv.ExecuteCalls("OUTLOOK_GET_MESSAGE")
	if len(fetches) != 1 || fetches[0].Request.Arguments["message_id"] != "m_o" {
		t.Fatalf("follow-up fetch calls = %+v", fetches)
	}
	if fetches[0].Request.ConnectedAccountID != "ca_1" || fetches[0].Request.UserID != "usr_1" {
		t.Fatalf("fetch identity from envelope metadata = %+v", fetches[0].Request)
	}

	// A failed follow-up fetch must error (vendor redelivers) — an event
	// without content has nothing to correlate on.
	srv.FailNext("OUTLOOK_GET_MESSAGE", http.StatusBadGateway)
	hdr, body = envelope(t, srv, "wh_3", "OUTLOOK_MESSAGE_TRIGGER", map[string]any{"id": "m_o2"}, testNow)
	if _, _, err := tr.Translate(context.Background(), hdr, body, testNow); err == nil {
		t.Fatal("failed follow-up fetch must surface as an error")
	}
}

func TestTranslateRejectsUnauthenticDeliveries(t *testing.T) {
	t.Parallel()
	tr, srv := newTestTranslator(t)
	hdr, body := envelope(t, srv, "wh_4", "GMAIL_NEW_GMAIL_MESSAGE", gmailTriggerData, testNow)

	t.Run("tampered body", func(t *testing.T) {
		tampered := []byte(strings.Replace(string(body), "3.80", "9.99", 1))
		if _, _, err := tr.Translate(context.Background(), hdr, tampered, testNow); err == nil {
			t.Fatal("tampered body verified")
		}
	})
	t.Run("missing webhook id", func(t *testing.T) {
		anon := http.Header{}
		anon.Set("webhook-timestamp", hdr.Get("webhook-timestamp"))
		anon.Set("webhook-signature", hdr.Get("webhook-signature"))
		if _, _, err := tr.Translate(context.Background(), anon, body, testNow); err == nil {
			t.Fatal("delivery without an id verified")
		}
	})
	t.Run("stale delivery", func(t *testing.T) {
		if _, _, err := tr.Translate(context.Background(), hdr, body, testNow.Add(time.Hour)); err == nil {
			t.Fatal("stale delivery verified")
		}
	})
	t.Run("unconfigured ingress", func(t *testing.T) {
		bare := &translator{}
		if _, _, err := bare.Translate(context.Background(), hdr, body, testNow); err == nil {
			t.Fatal("translator without a secret verified a delivery")
		}
	})
}

// TestTranslateUnroutedSlug: authentic housekeeping notifications are
// acknowledged and dropped, not errored (an error would make the vendor
// redeliver forever).
func TestTranslateUnroutedSlug(t *testing.T) {
	t.Parallel()
	tr, srv := newTestTranslator(t)
	hdr, body := envelope(t, srv, "wh_5", "GMAIL_EMAIL_SENT_TRIGGER", map[string]any{"id": "x"}, testNow)

	_, ok, err := tr.Translate(context.Background(), hdr, body, testNow)
	if err != nil || ok {
		t.Fatalf("Translate = ok:%v err:%v; want authenticated drop", ok, err)
	}
}

// TestTranslateClipsOversizedBodies: payloads are ledger- and prompt-bound;
// the full message stays reachable via email.read_thread.
func TestTranslateClipsOversizedBodies(t *testing.T) {
	t.Parallel()
	tr, srv := newTestTranslator(t)
	data := map[string]any{}
	for k, v := range gmailTriggerData {
		data[k] = v
	}
	data["message_text"] = strings.Repeat("x", payloadBodyLimit+500)
	hdr, body := envelope(t, srv, "wh_6", "GMAIL_NEW_GMAIL_MESSAGE", data, testNow)

	ev, ok, err := tr.Translate(context.Background(), hdr, body, testNow)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if got := ev.Payload["body_text"].(string); len(got) != payloadBodyLimit {
		t.Fatalf("body_text length = %d, want clipped to %d", len(got), payloadBodyLimit)
	}
}

func TestTranslateClipsBodiesAtUTF8Boundary(t *testing.T) {
	t.Parallel()
	tr, srv := newTestTranslator(t)
	data := map[string]any{}
	for k, v := range gmailTriggerData {
		data[k] = v
	}
	data["message_text"] = strings.Repeat("🙂", payloadBodyLimit)
	hdr, body := envelope(t, srv, "wh_utf8", "GMAIL_NEW_GMAIL_MESSAGE", data, testNow)

	ev, ok, err := tr.Translate(context.Background(), hdr, body, testNow)
	if err != nil || !ok {
		t.Fatalf("Translate = ok:%v err:%v", ok, err)
	}
	got := ev.Payload["body_text"].(string)
	if len(got) > payloadBodyLimit || !utf8.ValidString(got) {
		t.Fatalf("body_text = %d bytes, valid UTF-8=%v", len(got), utf8.ValidString(got))
	}
}

func TestTranslateRejectsOversizedDelivery(t *testing.T) {
	t.Parallel()
	tr, _ := newTestTranslator(t)
	if _, _, err := tr.Translate(context.Background(), nil,
		make([]byte, maxWebhookBodyBytes+1), testNow); err == nil {
		t.Fatal("oversized webhook body was accepted")
	}
}
