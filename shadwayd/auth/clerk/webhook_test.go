package clerkauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http/httptest"
	"testing"
	"time"
)

func TestWebhookVerifierChecksSignatureAndTimestamp(t *testing.T) {
	secret := []byte("test signing secret")
	v, err := NewWebhookVerifier("whsec_" + base64.StdEncoding.EncodeToString(secret))
	if err != nil {
		t.Fatal(err)
	}
	v.now = func() time.Time { return time.Unix(1_700_000_000, 0) }
	body := []byte(`{"type":"organization.updated","data":{"id":"org_1"}}`)
	id, timestamp := "msg_1", "1700000000"
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(append([]byte(id+"."+timestamp+"."), body...))
	req := httptest.NewRequest("POST", "/ingress/clerk", nil)
	req.Header.Set("svix-id", id)
	req.Header.Set("svix-timestamp", timestamp)
	req.Header.Set("svix-signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	event, err := v.VerifyWebhook(req, body)
	if err != nil {
		t.Fatal(err)
	}
	if event.ID != id || event.Type != "organization.updated" || len(event.PayloadSHA256) != sha256.Size {
		t.Fatalf("event = %+v", event)
	}

	body[0] = '['
	if _, err := v.VerifyWebhook(req, body); err == nil {
		t.Fatal("tampered body accepted")
	}
}
