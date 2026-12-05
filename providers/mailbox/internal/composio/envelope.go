package composio

import (
	"encoding/json"
	"fmt"
	"time"
)

// Envelope is one verified trigger delivery, as the vendor wraps it. The
// translator dispatches on Metadata.TriggerSlug and reads Data with the
// toolkit that produced it.
type Envelope struct {
	// ID is the vendor's message id for this event. NOTE: this is not the
	// dedupe key — the webhook-id HEADER is, because it is documented stable
	// across redeliveries. ID is kept for evidence only.
	ID        string          `json:"id"`
	Type      string          `json:"type"`
	Timestamp time.Time       `json:"timestamp"`
	Metadata  Metadata        `json:"metadata"`
	Data      json.RawMessage `json:"data"`
}

// Metadata identifies which trigger, on whose connected account, produced
// the delivery.
type Metadata struct {
	LogID              string `json:"log_id"`
	TriggerSlug        string `json:"trigger_slug"`
	TriggerID          string `json:"trigger_id"`
	ConnectedAccountID string `json:"connected_account_id"`
	AuthConfigID       string `json:"auth_config_id"`
	UserID             string `json:"user_id"`
}

// ParseEnvelope decodes a verified delivery body. Verification happens
// FIRST (VerifyWebhook) — unauthenticated bytes are never parsed.
func ParseEnvelope(body []byte) (Envelope, error) {
	var env Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return Envelope{}, fmt.Errorf("mailbox: parse webhook envelope: %w", err)
	}
	if env.Metadata.TriggerSlug == "" {
		return Envelope{}, fmt.Errorf("mailbox: webhook envelope has no trigger slug")
	}
	return env, nil
}
