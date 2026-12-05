package sessionauth

import (
	"context"
	"errors"
	"net/http"
)

type Identity struct {
	OrganizationID   string
	OrganizationName string
	OrganizationRole string
	UserID           string
	SessionID        string
	Permissions      []string
}

type Verifier interface {
	Verify(context.Context, string) (Identity, error)
}

type WebhookEvent struct {
	ID            string
	Type          string
	PayloadSHA256 []byte
}

type WebhookVerifier interface {
	VerifyWebhook(*http.Request, []byte) (WebhookEvent, error)
}

var ErrEmailUnverified = errors.New("a verified primary email is required")
