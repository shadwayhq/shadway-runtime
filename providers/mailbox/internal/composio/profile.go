package composio

import (
	"context"
	"fmt"
	"strings"
)

// Profile tool slugs (pinned schema revision: see versions.go). They read the
// connected mailbox's own address, which the connected-account API does not
// expose.
const (
	gmailProfileSlug   = "GMAIL_GET_PROFILE"
	outlookProfileSlug = "OUTLOOK_GET_PROFILE"
)

// ProfileAddress returns the email address of a connected mailbox. An empty
// address with a nil error means the profile answered without one; callers
// treat that as unknown rather than inventing an address.
func (c *Client) ProfileAddress(ctx context.Context, toolkit, userID, connectionID string) (string, error) {
	var slug string
	switch toolkit {
	case ToolkitGmail:
		slug = gmailProfileSlug
	case ToolkitOutlook:
		slug = outlookProfileSlug
	default:
		return "", fmt.Errorf("composio: toolkit %q has no profile tool", toolkit)
	}
	resp, err := c.ExecuteTool(ctx, slug, ExecuteRequest{
		UserID:             userID,
		ConnectedAccountID: connectionID,
		Version:            c.Version(toolkit),
		Arguments:          map[string]any{},
	})
	if err != nil {
		return "", err
	}
	if !resp.Successful {
		return "", &ToolError{Slug: slug, Detail: resp.ErrorText()}
	}
	return profileAddress(resp.Data), nil
}

// profileAddress finds the mailbox address in a profile payload. Gmail
// answers emailAddress; Microsoft Graph answers mail, falling back to
// userPrincipalName for accounts without a mail attribute. The vendor has
// wrapped payloads in response_data in some revisions.
func profileAddress(data map[string]any) string {
	for _, m := range []map[string]any{data, nested(data, "response_data")} {
		if s := str(m, "emailAddress", "email_address", "mail", "userPrincipalName"); strings.Contains(s, "@") {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func nested(m map[string]any, key string) map[string]any {
	inner, _ := m[key].(map[string]any)
	return inner
}
