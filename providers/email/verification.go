package email

import (
	"context"
	"errors"
	"net/url"

	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resend"
)

// SendOwnershipLink is a platform acquisition send, outside the agent action
// vocabulary. The caller must persist a bounded delivery intent first. It does
// not create customer usage or infer permission to retry an uncertain request.
func (p *Provider) SendOwnershipLink(ctx context.Context, destination, link, deliveryID string) error {
	parsed, err := url.Parse(link)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || deliveryID == "" || p.platformDomain == "" {
		return errors.New("email: invalid ownership delivery configuration")
	}
	_, err = p.client.Send(ctx, "", deliveryID, resend.SendRequest{From: "Shadway <verification@" + p.platformDomain + ">", To: []string{destination}, Subject: "Verify your Shadway Sandbox email", Text: "Confirm that you own this email address:\n\n" + link + "\n\nThis link expires in ten minutes. If you did not request it, you can ignore this email."})
	return err
}
