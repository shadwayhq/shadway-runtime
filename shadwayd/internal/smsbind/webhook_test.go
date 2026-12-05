package smsbind

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/sms"
)

func newTestVerifier(t *testing.T) (*Verifier, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	v, err := NewVerifier(base64.StdEncoding.EncodeToString(pub))
	if err != nil {
		t.Fatal(err)
	}
	return v, priv
}

func TestVerifyWebhook(t *testing.T) {
	v, key := newTestVerifier(t)
	_, otherKey := newTestVerifier(t)
	now := time.Unix(1_790_000_000, 0)
	body := []byte(`{"data":{"id":"evt_1"}}`)

	cases := map[string]struct {
		key     ed25519.PrivateKey
		signed  time.Time
		body    []byte
		wantErr error
	}{
		"valid":         {key: key, signed: now, body: body},
		"clock skew ok": {key: key, signed: now.Add(4 * time.Minute), body: body},
		"stale":         {key: key, signed: now.Add(-6 * time.Minute), body: body, wantErr: ErrStaleDelivery},
		"future":        {key: key, signed: now.Add(6 * time.Minute), body: body, wantErr: ErrStaleDelivery},
		"other key":     {key: otherKey, signed: now, body: body, wantErr: ErrNoMatch},
		"tampered body": {key: key, signed: now, body: []byte(`{"data":{"id":"evt_2"}}`), wantErr: ErrNoMatch},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			hdr := SignWebhook(tc.key, body, tc.signed)
			if err := v.Verify(hdr, tc.body, now); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Verify() = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestVerifyWebhookRequiresHeaders(t *testing.T) {
	v, _ := newTestVerifier(t)
	if err := v.Verify(nil, []byte(`{}`), time.Now()); !errors.Is(err, ErrNoSignature) {
		t.Fatalf("Verify() = %v, want ErrNoSignature", err)
	}
}

func TestNewVerifierRejectsBadKey(t *testing.T) {
	for _, key := range []string{"", "not base64!", base64.StdEncoding.EncodeToString([]byte("short"))} {
		if _, err := NewVerifier(key); err == nil {
			t.Errorf("NewVerifier(%q) succeeded", key)
		}
	}
}

func TestParseInboundWebhook(t *testing.T) {
	body := []byte(`{"data":{"event_type":"message.received","id":"evt_1","occurred_at":"2026-09-26T12:00:01Z",
		"payload":{"id":"msg_1","direction":"inbound","type":"MMS","text":"Is Tuesday ok?","parts":1,
		"from":{"phone_number":"+14155550100"},"to":[{"phone_number":"+14155550199","status":"webhook_delivered"}],
		"media":[{"url":"https://media/1","content_type":"image/jpeg","size":42,"hash_sha256":"abc"}],
		"received_at":"2026-09-26T12:00:00Z"},"record_type":"event"},"meta":{"attempt":1}}`)
	got, err := ParseWebhook(body)
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != WebhookInbound || got.EventID != "evt_1" {
		t.Fatalf("kind=%v event=%q", got.Kind, got.EventID)
	}
	m := got.Inbound
	if m.ID != "msg_1" || m.From != "+14155550100" || m.To != "+14155550199" || m.Body != "Is Tuesday ok?" ||
		m.Type != "MMS" || m.Keyword != sms.KeywordNone || len(m.CC) != 0 ||
		!m.ReceivedAt.Equal(time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("inbound = %+v", m)
	}
	if len(m.Media) != 1 || m.Media[0].SHA256 != "abc" || m.Media[0].Size != 42 {
		t.Errorf("media = %+v", m.Media)
	}
}

func TestParseInboundGroupMessage(t *testing.T) {
	body := []byte(`{"data":{"event_type":"message.received","id":"evt_1","payload":{"id":"msg_1","text":"hi",
		"from":{"phone_number":"+1"},"to":[{"phone_number":"+2"},{"phone_number":"+3"}],"cc":[{"phone_number":"+4"}]}}}`)
	got, err := ParseWebhook(body)
	if err != nil {
		t.Fatal(err)
	}
	if got.Inbound.To != "+2" || len(got.Inbound.CC) != 2 {
		t.Errorf("to=%q cc=%v, want +2 and two others", got.Inbound.To, got.Inbound.CC)
	}
}

func TestParseKeyword(t *testing.T) {
	cases := map[string]struct {
		autoresponse string
		text         string
		want         sms.Keyword
	}{
		"telnyx stop":  {autoresponse: "STOP", text: "Stop.", want: sms.KeywordStop},
		"body stop":    {text: "  Stop ", want: sms.KeywordStop},
		"stop all":     {text: "STOP  ALL", want: sms.KeywordStop},
		"body start":   {text: "unstop", want: sms.KeywordStart},
		"help":         {text: "HELP", want: sms.KeywordHelp},
		"sentence":     {text: "please stop texting me", want: sms.KeywordNone},
		"conversation": {text: "Sounds good", want: sms.KeywordNone},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := keywordFor(tc.autoresponse, tc.text); got != tc.want {
				t.Errorf("keywordFor(%q, %q) = %q, want %q", tc.autoresponse, tc.text, got, tc.want)
			}
		})
	}
}

func TestParseDeliveryAndIgnored(t *testing.T) {
	got, err := ParseWebhook([]byte(`{"data":{"event_type":"message.finalized","id":"evt_2","occurred_at":"2026-09-26T12:00:00Z",
		"payload":{"id":"msg_9","to":[{"phone_number":"+1","status":"delivered"}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != WebhookDelivery || got.Delivery.ID != "msg_9" || got.Delivery.Status != "delivered" {
		t.Errorf("delivery = %+v", got)
	}
	got, err = ParseWebhook([]byte(`{"data":{"event_type":"message.sent","id":"evt_3","payload":{"id":"msg_9"}}}`))
	if err != nil || got.Kind != WebhookIgnored {
		t.Errorf("sent = %+v, %v; want ignored", got, err)
	}
	for _, bad := range []string{`not json`, `{"data":{}}`,
		`{"data":{"event_type":"message.received","id":"e","payload":{"id":"m"}}}`} {
		if _, err := ParseWebhook([]byte(bad)); err == nil {
			t.Errorf("ParseWebhook(%s) succeeded", bad)
		}
	}
}
