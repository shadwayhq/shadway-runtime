package admission

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func ResendSender(key, from string) func(context.Context, storage.Invitation, string) error {
	if key == "" || from == "" {
		return nil
	}
	return func(ctx context.Context, inv storage.Invitation, link string) error {
		payload, _ := json.Marshal(map[string]any{"from": from, "to": []string{inv.Email}, "subject": "Your Shadway access is ready", "text": "Your Shadway access is ready.\n\nGet started: " + link + "\n\nSign in with " + inv.Email + ". This invitation expires in 7 days.", "html": `<div style="font-family:Arial,sans-serif;max-width:560px;margin:48px auto;padding:24px;color:#171717"><p>SHADWAY</p><h1>Your Shadway access is ready.</h1><p>Give your agents work worth following through.</p><p style="margin:32px 0"><a style="background:#171717;color:white;padding:14px 24px;border-radius:24px;text-decoration:none" href="` + html.EscapeString(link) + `">Get started →</a></p><p>Sign in with <strong>` + html.EscapeString(inv.Email) + `</strong>.</p><p>This invitation expires in 7 days. If you didn't request access, you can ignore this email.</p></div>`})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.resend.com/emails", bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "invitation/"+inv.ID)
		res, err := (&http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			return fmt.Errorf("resend status %d", res.StatusCode)
		}
		return nil
	}
}
