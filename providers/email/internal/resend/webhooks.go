package resend

import (
	"context"
	"net/http"
	"net/url"
)

// WebhookEndpoint is one registered webhook destination. SigningSecret is the
// whsec_ key Resend MINTS on creation (the caller cannot choose it) and returns
// on create, retrieve, and list — the app seals it and verifies deliveries with
// it. Never log it.
type WebhookEndpoint struct {
	ID            string   `json:"id"`
	Endpoint      string   `json:"endpoint"`
	Events        []string `json:"events"`
	SigningSecret string   `json:"signing_secret"`
}

// webhookRequest is the create/update body.
type webhookRequest struct {
	Endpoint string   `json:"endpoint"`
	Events   []string `json:"events"`
}

// CreateWebhook registers an endpoint for the given event types and returns it,
// including the freshly-minted signing secret.
func (c *Client) CreateWebhook(ctx context.Context, endpoint string, events []string) (WebhookEndpoint, error) {
	var out WebhookEndpoint
	body := webhookRequest{Endpoint: endpoint, Events: events}
	if err := c.do(ctx, http.MethodPost, "/webhooks", c.apiKey, nil, body, &out); err != nil {
		return WebhookEndpoint{}, err
	}
	return out, nil
}

// ListWebhooks returns the registered endpoints. Resend wraps the list under a
// "data" key.
func (c *Client) ListWebhooks(ctx context.Context) ([]WebhookEndpoint, error) {
	var out struct {
		Data []WebhookEndpoint `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/webhooks", c.apiKey, nil, nil, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

// UpdateWebhook reconciles an existing endpoint's URL and event set.
func (c *Client) UpdateWebhook(ctx context.Context, id, endpoint string, events []string) (WebhookEndpoint, error) {
	var out WebhookEndpoint
	body := webhookRequest{Endpoint: endpoint, Events: events}
	if err := c.do(ctx, http.MethodPatch, "/webhooks/"+url.PathEscape(id), c.apiKey, nil, body, &out); err != nil {
		return WebhookEndpoint{}, err
	}
	return out, nil
}
