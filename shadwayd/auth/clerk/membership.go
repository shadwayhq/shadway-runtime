package clerkauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// clerkAPI is a var only so tests can point it at a local server.
var clerkAPI = "https://api.clerk.com"

// OrganizationMember reports whether userID currently belongs to the Clerk
// organization. Shadway keeps a person's workspace binding after they leave
// the Clerk organization, so anything sent on a person's behalf later checks
// Clerk, the source of truth, rather than that binding.
func OrganizationMember(ctx context.Context, secret, organizationID, userID string) (bool, error) {
	endpoint := clerkAPI + "/v1/organizations/" + url.PathEscape(organizationID) + "/memberships?limit=1&user_id=" + url.QueryEscape(userID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	res, err := (&http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	// A deleted organization has no members.
	if res.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("clerk membership lookup: status %d", res.StatusCode)
	}
	var page struct {
		TotalCount int `json:"total_count"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&page); err != nil {
		return false, fmt.Errorf("clerk membership lookup: %w", err)
	}
	return page.TotalCount > 0, nil
}
