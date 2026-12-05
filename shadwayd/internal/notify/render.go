package notify

import (
	"bytes"
	htmltemplate "html/template"
	"net/url"
	"strconv"
	"strings"
	texttemplate "text/template"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/actionwords"
)

// ApprovalContent is what an approval email says. It deliberately has no
// field for the action's arguments: they can carry personal data (addresses,
// amounts, message bodies), and email is a channel Shadway cannot revoke.
// The capability and its human-readable consequence are enough to decide
// whether to open the dashboard.
type ApprovalContent struct {
	Workspace   string
	ApprovalID  string
	Question    string
	Capability  string
	Consequence string
	ExpiresAt   *time.Time
}

// TaskContent is what a finished or failed task email says.
type TaskContent struct {
	Workspace string
	MandateID string
	Objective string
	Summary   string
}

// InboundMessageContent is what an inbound-text email says. Like an approval
// email it carries no message text and only the tail of the sender's number:
// email cannot be recalled, and the dashboard shows the rest.
type InboundMessageContent struct {
	Workspace        string
	ContactAddress   string
	WorkspaceAddress string
	MessageCount     int
}

// email is the shape every notification renders through, so the approval and
// task emails share one layout.
type email struct {
	Subject  string
	Lead     string
	Headline string
	Details  []detail
	// Links are extra labelled links above the main action, such as a
	// digest's groups.
	Links       []link
	ActionLabel string
	ActionURL   string
	Reason      string
	SettingsURL string
}

type detail struct {
	Label string
	Value string
}

type link struct {
	Label string
	URL   string
}

// RenderApproval renders the approval email. appBaseURL is the dashboard
// origin without a trailing slash.
func RenderApproval(appBaseURL string, c ApprovalContent) Message {
	var details []detail
	if why := oneLine(actionwords.Reason(c.Consequence), 500); why != "" {
		details = append(details, detail{Label: "Why", Value: why})
	}
	if phrase := actionwords.Phrase(c.Capability); c.Capability != "" && phrase != "" {
		details = append(details, detail{Label: "Action", Value: phrase})
	}
	if c.ExpiresAt != nil {
		details = append(details, detail{Label: "Expires", Value: c.ExpiresAt.UTC().Format("Mon, 2 Jan 2006 15:04 MST")})
	}
	// Approvals are answered from the dashboard's Needs you list, which also
	// serves a sample email that has no real approval behind it.
	review := appBaseURL + "/needs-you"
	return render(email{
		Subject:     "Approval needed: " + oneLine(actionwords.InSentence(c.Question), 80),
		Lead:        "A task in " + c.Workspace + " is waiting for you.",
		Headline:    oneLine(actionwords.InSentence(c.Question), 2000),
		Details:     details,
		ActionLabel: "Review",
		ActionURL:   review,
		Reason:      "You get this because approval emails are on for " + c.Workspace + ".",
		SettingsURL: appBaseURL + "/settings/notifications",
	})
}

// RenderTask renders the finished or failed task email. failed picks which.
func RenderTask(appBaseURL string, c TaskContent, failed bool) Message {
	verb, subject, reason := "finished", "Task finished: ", "finished-task"
	if failed {
		verb, subject, reason = "failed", "Task failed: ", "failed-task"
	}
	var details []detail
	if summary := oneLine(c.Summary, 500); summary != "" {
		details = append(details, detail{Label: "Outcome", Value: summary})
	}
	return render(email{
		Subject:     subject + oneLine(c.Objective, 80),
		Lead:        "A task in " + c.Workspace + " " + verb + ".",
		Headline:    oneLine(c.Objective, 300),
		Details:     details,
		ActionLabel: "View task",
		ActionURL:   appBaseURL + "/mandates/" + url.PathEscape(c.MandateID),
		Reason:      "You get this because " + reason + " emails are on for " + c.Workspace + ".",
		SettingsURL: appBaseURL + "/settings/notifications",
	})
}

// RenderInboundMessage renders the email for an inbound text that no job
// handled.
func RenderInboundMessage(appBaseURL string, c InboundMessageContent) Message {
	from := "a number ending " + lastDigits(c.ContactAddress, 4)
	headline := "A text from " + from + " is waiting for someone."
	if c.MessageCount > 1 {
		headline = strconv.Itoa(c.MessageCount) + " texts from " + from + " are waiting for someone."
	}
	details := []detail{{Label: "Sent to", Value: c.WorkspaceAddress}}
	return render(email{
		Subject:     "Text waiting in " + c.Workspace,
		Lead:        "No agent answers texts to this number, so " + c.Workspace + " needs a person.",
		Headline:    headline,
		Details:     details,
		ActionLabel: "Open",
		ActionURL:   appBaseURL + "/needs-you",
		Reason:      "You get this because approval emails are on for " + c.Workspace + ".",
		SettingsURL: appBaseURL + "/settings/notifications",
	})
}

// lastDigits returns the final n digits of a phone number.
func lastDigits(number string, n int) string {
	var digits []rune
	for _, r := range number {
		if r >= '0' && r <= '9' {
			digits = append(digits, r)
		}
	}
	if len(digits) > n {
		digits = digits[len(digits)-n:]
	}
	return string(digits)
}

func render(e email) Message {
	var text, html bytes.Buffer
	// Both templates are fixed and every value is a plain string, so execution
	// can only fail on a writer error, which bytes.Buffer never returns.
	_ = textEmail.Execute(&text, e)
	_ = htmlEmail.Execute(&html, e)
	return Message{Subject: e.Subject, Text: text.String(), HTML: html.String()}
}

// oneLine collapses whitespace, including newlines that would otherwise break
// a subject header, and truncates to limit runes.
func oneLine(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	runes := []rune(s)
	return strings.TrimSpace(string(runes[:limit-1])) + "…"
}

var textEmail = texttemplate.Must(texttemplate.New("text").Parse(`{{.Lead}}

{{.Headline}}
{{range .Details}}
{{.Label}}: {{.Value}}{{end}}{{range .Links}}
{{.Label}}: {{.URL}}{{end}}

{{.ActionLabel}}: {{.ActionURL}}

--
{{.Reason}} Change this in Settings → Notifications ({{.SettingsURL}}).
Shadway, Inc.
`))

// htmlEmail is table-based with inline styles because mail clients ignore
// stylesheets and flex layout. html/template escapes every value and refuses
// non-http(s) URLs in href.
var htmlEmail = htmltemplate.Must(htmltemplate.New("html").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="light">
<title>{{.Subject}}</title>
</head>
<body style="margin:0;padding:0;background-color:#f5f5f4;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="background-color:#f5f5f4;">
<tr><td align="center" style="padding:32px 16px;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="max-width:560px;background-color:#ffffff;border:1px solid #e7e5e4;border-radius:8px;">
<tr><td style="padding:32px;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Helvetica,Arial,sans-serif;font-size:15px;line-height:1.5;color:#171717;">
<p style="margin:0 0 24px;font-size:12px;font-weight:600;letter-spacing:0.08em;color:#171717;">SHADWAY</p>
<p style="margin:0 0 12px;color:#404040;">{{.Lead}}</p>
<p style="margin:0 0 20px;font-size:18px;line-height:1.4;font-weight:600;color:#171717;">{{.Headline}}</p>
{{range .Details}}<p style="margin:0 0 8px;color:#404040;"><span style="color:#737373;">{{.Label}}:</span> {{.Value}}</p>
{{end}}{{range .Links}}<p style="margin:0 0 8px;"><a href="{{.URL}}" style="color:#171717;font-weight:600;">{{.Label}}</a></p>
{{end}}<table role="presentation" cellpadding="0" cellspacing="0" border="0" style="margin:24px 0 0;">
<tr><td style="border-radius:6px;background-color:#171717;"><a href="{{.ActionURL}}" style="display:inline-block;padding:12px 24px;font-weight:600;color:#ffffff;text-decoration:none;">{{.ActionLabel}}</a></td></tr>
</table>
</td></tr>
</table>
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="max-width:560px;">
<tr><td style="padding:20px 32px 0;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Helvetica,Arial,sans-serif;font-size:12px;line-height:1.5;color:#737373;">
<p style="margin:0 0 8px;">{{.Reason}} Change this in <a href="{{.SettingsURL}}" style="color:#525252;">Settings → Notifications</a>.</p>
<p style="margin:0;">Shadway, Inc.</p>
</td></tr>
</table>
</td></tr>
</table>
</body>
</html>
`))
