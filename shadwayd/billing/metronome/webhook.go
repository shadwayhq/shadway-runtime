package metronome

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing"
)

// Deliveries older than this are refused so a captured request cannot be
// replayed later. It matches Stripe's default tolerance.
const webhookTolerance = 5 * time.Minute

type verifier struct {
	secrets []string
}

// ParseWebhook authenticates a notification with the documented scheme,
// HMAC-SHA256 over the X-Metronome-Date header, a newline and the raw body,
// and extracts the customer it concerns. Every notification is treated as a
// prompt to re-read the account; none is trusted as financial state.
func (l *Ledger) ParseWebhook(header http.Header, body []byte) (billing.Event, error) {
	if !l.sigs.valid(header, body, l.now()) {
		return billing.Event{}, billing.ErrInvalidSignature
	}
	var envelope struct {
		ID         string `json:"id"`
		Type       string `json:"type"`
		CustomerID string `json:"customer_id"`
		Properties struct {
			CustomerID string `json:"customer_id"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return billing.Event{}, billing.ErrInvalidSignature
	}
	customer := envelope.Properties.CustomerID
	if customer == "" {
		customer = envelope.CustomerID
	}
	return billing.Event{ID: envelope.ID, Type: envelope.Type, CustomerID: customer}, nil
}

func (v verifier) valid(header http.Header, body []byte, now time.Time) bool {
	date := header.Get("X-Metronome-Date")
	signed, err := http.ParseTime(date)
	if err != nil {
		return false
	}
	if age := now.Sub(signed); age > webhookTolerance || age < -webhookTolerance {
		return false
	}
	got, err := hex.DecodeString(header.Get("Metronome-Webhook-Signature"))
	if err != nil {
		return false
	}
	for _, secret := range v.secrets {
		if secret == "" {
			continue
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(date + "\n"))
		mac.Write(body)
		if hmac.Equal(mac.Sum(nil), got) {
			return true
		}
	}
	return false
}
