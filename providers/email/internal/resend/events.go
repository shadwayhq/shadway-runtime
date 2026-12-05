package resend

import (
	"encoding/json"
	"fmt"
)

// Event is the normalized shape of one Resend webhook delivery — the subset the
// provider routes on, lifted out of the vendor's nested payload so the vendor
// JSON stays confined to this package. RFCMessageID is returned raw (angle
// brackets intact); the caller canonicalizes.
type Event struct {
	Type         string
	ResendID     string
	RFCMessageID string
	To           []string
	Subject      string
	CreatedAt    string
	Reason       string
}

// rawEvent mirrors Resend's webhook envelope. The event id the provider
// correlates on is data.email_id (NOT data.id); the RFC Message-ID is
// data.message_id. Failure detail lives under data.failed.reason (send
// failures) or data.bounce.message (bounces).
type rawEvent struct {
	Type      string `json:"type"`
	CreatedAt string `json:"created_at"`
	Data      struct {
		EmailID   string          `json:"email_id"`
		MessageID string          `json:"message_id"`
		To        json.RawMessage `json:"to"`
		Subject   string          `json:"subject"`
		CreatedAt string          `json:"created_at"`
		Failed    struct {
			Reason string `json:"reason"`
		} `json:"failed"`
		Bounce struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			SubType string `json:"subType"`
		} `json:"bounce"`
	} `json:"data"`
}

// ParseEvent decodes a verified webhook body into an [Event]. It never verifies
// the signature — that is the translator's job, done before this is called.
func ParseEvent(body []byte) (Event, error) {
	var raw rawEvent
	if err := json.Unmarshal(body, &raw); err != nil {
		return Event{}, fmt.Errorf("email: decode webhook event: %w", err)
	}
	if raw.Type == "" {
		return Event{}, fmt.Errorf("email: webhook event has no type")
	}
	createdAt := raw.Data.CreatedAt
	if createdAt == "" {
		createdAt = raw.CreatedAt
	}
	return Event{
		Type:         raw.Type,
		ResendID:     raw.Data.EmailID,
		RFCMessageID: raw.Data.MessageID,
		To:           decodeRecipients(raw.Data.To),
		Subject:      raw.Data.Subject,
		CreatedAt:    createdAt,
		Reason:       reasonOf(raw),
	}, nil
}

// reasonOf pulls the most specific human reason a failure-class event carries.
func reasonOf(raw rawEvent) string {
	if raw.Data.Failed.Reason != "" {
		return raw.Data.Failed.Reason
	}
	return raw.Data.Bounce.Message
}

// decodeRecipients accepts the two shapes Resend uses for an address field: a
// JSON array of strings, or a single string.
func decodeRecipients(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return list
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil && one != "" {
		return []string{one}
	}
	return nil
}
