package composio

import "github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/mail"

// Mailers returns this backend's implementation of every toolkit the
// provider speaks, keyed by toolkit name. The map is the channel's routing
// table: an account whose toolkit is absent here fails definitively at
// execution.
func Mailers(c *Client) map[string]mail.Mailer {
	return map[string]mail.Mailer{
		ToolkitGmail:   &gmailMailer{client: c},
		ToolkitOutlook: &outlookMailer{client: c},
	}
}
