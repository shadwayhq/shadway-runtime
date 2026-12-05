package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/replies"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
)

// resendReceivingEndpoint serves a received email's content; the webhook
// carries metadata only.
const resendReceivingEndpoint = "https://api.resend.com/emails/receiving/"

// replyFetcher reads a received email from Resend with the account key the
// question emails were sent with, which owns the reply domain.
func replyFetcher(cfg config.Config) replies.Fetcher {
	key := cfg.NotificationsResendAPIKey
	if key == "" {
		key = cfg.ResendAPIKey
	}
	client := &http.Client{Timeout: 15 * time.Second}
	return func(ctx context.Context, emailID string) (replies.Received, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, resendReceivingEndpoint+url.PathEscape(emailID), nil)
		if err != nil {
			return replies.Received{}, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		res, err := client.Do(req)
		if err != nil {
			return replies.Received{}, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4<<10))
			return replies.Received{}, fmt.Errorf("resend: get received email: status %d", res.StatusCode)
		}
		var body struct {
			From           string  `json:"from"`
			Text           *string `json:"text"`
			HTML           *string `json:"html"`
			Authentication struct {
				DMARC string `json:"dmarc"`
			} `json:"authentication"`
		}
		if err := json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(&body); err != nil {
			return replies.Received{}, fmt.Errorf("resend: decode received email: %w", err)
		}
		out := replies.Received{From: body.From, Authenticated: body.Authentication.DMARC == "pass"}
		if body.Text != nil {
			out.Text = *body.Text
		}
		if body.HTML != nil {
			out.HTML = *body.HTML
		}
		return out, nil
	}
}

// replyHandler reads replies when the reply domain and the webhook secret are
// both configured, else nil.
func replyHandler(cfg config.Config) *replies.Handler {
	if replyDomain(cfg) == "" {
		return nil
	}
	return &replies.Handler{Secret: cfg.ReplyWebhookSecret, Fetch: replyFetcher(cfg)}
}
