package clerkauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

var ErrInvalidWebhook = errors.New("clerkauth: invalid webhook signature")

type WebhookVerifier struct {
	secret []byte
	now    func() time.Time
}

func NewWebhookVerifier(secret string) (*WebhookVerifier, error) {
	raw := strings.TrimPrefix(strings.TrimSpace(secret), "whsec_")
	key, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(key) == 0 {
		return nil, ErrInvalidWebhook
	}
	return &WebhookVerifier{secret: key, now: time.Now}, nil
}

func (v *WebhookVerifier) VerifyWebhook(r *http.Request, body []byte) (sessionauth.WebhookEvent, error) {
	id, timestamp, signatures := r.Header.Get("svix-id"), r.Header.Get("svix-timestamp"), r.Header.Get("svix-signature")
	unix, err := strconv.ParseInt(timestamp, 10, 64)
	if id == "" || err != nil || v.now().Sub(time.Unix(unix, 0)).Abs() > 5*time.Minute {
		return sessionauth.WebhookEvent{}, ErrInvalidWebhook
	}
	mac := hmac.New(sha256.New, v.secret)
	_, _ = mac.Write([]byte(id + "." + timestamp + "."))
	_, _ = mac.Write(body)
	want := mac.Sum(nil)
	valid := false
	for _, field := range strings.Fields(signatures) {
		version, encoded, ok := strings.Cut(field, ",")
		if !ok || version != "v1" {
			continue
		}
		got, decodeErr := base64.StdEncoding.DecodeString(encoded)
		if decodeErr == nil && hmac.Equal(got, want) {
			valid = true
		}
	}
	if !valid {
		return sessionauth.WebhookEvent{}, ErrInvalidWebhook
	}
	var envelope struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(body, &envelope) != nil || envelope.Type == "" {
		return sessionauth.WebhookEvent{}, ErrInvalidWebhook
	}
	digest := sha256.Sum256(body)
	return sessionauth.WebhookEvent{ID: id, Type: envelope.Type, PayloadSHA256: digest[:]}, nil
}
