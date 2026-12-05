package clerkauth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

// VerifiedPrimaryEmail uses Clerk's server API, never browser-supplied metadata.
func VerifiedPrimaryEmail(ctx context.Context, secret, userID string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.clerk.com/v1/users/"+url.PathEscape(userID), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	res, err := (&http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", errors.New("Clerk identity lookup unavailable")
	}
	return decodeVerifiedPrimaryEmail(io.LimitReader(res.Body, 1<<20))
}

func decodeVerifiedPrimaryEmail(body io.Reader) (string, error) {
	var user struct {
		Primary string `json:"primary_email_address_id"`
		Emails  []struct {
			ID           string `json:"id"`
			Email        string `json:"email_address"`
			Verification struct {
				Status string `json:"status"`
			} `json:"verification"`
		} `json:"email_addresses"`
	}
	if err := json.NewDecoder(body).Decode(&user); err != nil {
		return "", err
	}
	for _, e := range user.Emails {
		if e.ID == user.Primary && e.Verification.Status == "verified" {
			return strings.ToLower(strings.TrimSpace(e.Email)), nil
		}
	}
	return "", sessionauth.ErrEmailUnverified
}

// FullName returns a person's name as they set it in Clerk ("Jordan Kim"),
// or "" when they set none. Outside people see it as who a request is for.
func FullName(ctx context.Context, secret, userID string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.clerk.com/v1/users/"+url.PathEscape(userID), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	res, err := (&http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", errors.New("Clerk identity lookup unavailable")
	}
	var user struct {
		First *string `json:"first_name"`
		Last  *string `json:"last_name"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&user); err != nil {
		return "", err
	}
	var parts []string
	for _, p := range []*string{user.First, user.Last} {
		if p != nil && strings.TrimSpace(*p) != "" {
			parts = append(parts, strings.TrimSpace(*p))
		}
	}
	return strings.Join(parts, " "), nil
}
