package notify

import (
	"bytes"
	htmltemplate "html/template"
	"net/url"
	"strings"
	texttemplate "text/template"
	"time"

	"github.com/shadwayhq/shadway-runtime"
)

// OutsideContent is a job's question to someone outside the workspace, such
// as a vendor. Unlike a question to the workspace's own people, it has to
// say who is asking and that an AI assistant sent it: the reader has never
// heard of Shadway, and every outside email is also the first impression of
// it.
type OutsideContent struct {
	Workspace     string
	Starter       string
	RecipientName string
	Headline      string
	Why           string
	Facts         []shadway.AskFact
	Choices       []DecisionChoice
	OtherAllowed  bool
	Token         string
	// Replies says the email has a reply address that answers the question.
	Replies bool
	DueAt   time.Time
}

type outsideEmail struct {
	OutsideContent
	Subject  string
	Greeting string
	Intro    string
	Choices  []decisionChoiceView
	Help     string
	Reason   string
	MarkURL  string
}

// RenderOutside renders an outside question email. appBaseURL is the
// dashboard origin without a trailing slash.
func RenderOutside(appBaseURL string, c OutsideContent) Message {
	who := c.Starter
	if who == "" {
		who = "a team"
	}
	at := ""
	if c.Workspace != "" {
		at = " at " + c.Workspace
	}
	e := outsideEmail{
		OutsideContent: c,
		Subject:        oneLine(c.Headline, 120),
		Greeting:       "Hi,",
		Intro:          "I’m Shadway, an AI assistant working for " + who + at + ".",
		MarkURL:        appBaseURL + "/email/mark.png",
	}
	if first := strings.Fields(c.RecipientName); len(first) > 0 {
		e.Greeting = "Hi " + first[0] + ","
	}
	for _, choice := range c.Choices {
		line := choice.Detail
		if choice.Warning != "" {
			line = choice.Warning
		}
		e.Choices = append(e.Choices, decisionChoiceView{
			DecisionChoice: choice,
			URL:            appBaseURL + "/answer#" + url.Values{"t": {c.Token}, "c": {choice.ID}}.Encode(),
			Line:           line,
		})
	}
	reader := c.Starter
	if reader == "" {
		reader = "They"
	}
	e.Help = "No account needed: pick one to confirm it on the next page."
	if c.Replies {
		e.Help = "No account needed: pick one to confirm it on the next page, or reply to this email with the number or in your own words."
	}
	e.Help += " " + reader + " sees your answer either way."
	e.Reason = "You’re getting this because " + who + at + " asked Shadway to reach you about this. Shadway sends it on behalf of " +
		orDefault(c.Workspace, who) + ", and " + orDefault(c.Workspace, who) + " is responsible for this request."
	var text, html bytes.Buffer
	_ = outsideText.Execute(&text, e)
	_ = outsideHTML.Execute(&html, e)
	return Message{Subject: e.Subject, Text: text.String(), HTML: html.String()}
}

func orDefault(s, fallback string) string {
	if s != "" {
		return s
	}
	return fallback
}

var outsideText = texttemplate.Must(texttemplate.New("outside").Parse(`{{.Greeting}}

{{.Intro}}{{if .Why}} {{.Why}}{{end}}

{{.Headline}}
{{range .Choices}}
{{.ID}}. {{.Label}}{{if .Line}}
   {{.Line}}{{end}}
   {{.URL}}
{{end}}
{{.Help}}

--
{{.Reason}}
Shadway is an AI agent that sees work through, for days or weeks, and asks a person only when a decision is theirs. https://shadway.com
Shadway, Inc. never asks for passwords, payments or security codes by email.
`))

// outsideHTML follows the "Outside person: the email" board: a short note in
// the first person from Shadway, the question, numbered choices, and a
// footer that says who is responsible and what Shadway is.
var outsideHTML = htmltemplate.Must(htmltemplate.New("outside").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="light">
<title>{{.Subject}}</title>
</head>
<body style="margin:0;padding:0;background-color:#f4f4f3;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="background-color:#f4f4f3;">
<tr><td align="center" style="padding:32px 16px;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="max-width:560px;background-color:#ffffff;border-radius:20px;">
<tr><td style="padding:36px 36px 32px;font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Inter,Helvetica,Arial,sans-serif;font-size:15px;line-height:1.55;color:#1c1c1b;">
{{if .Workspace}}<p style="margin:0 0 28px;font-size:15px;font-weight:600;color:#1c1c1b;">{{.Workspace}}</p>{{end}}
<p style="margin:0 0 12px;font-size:15px;color:#1c1c1b;">{{.Greeting}}</p>
<p style="margin:0 0 20px;font-size:15px;color:#3a3a39;">{{.Intro}}{{if .Why}} {{.Why}}{{end}}</p>
<h1 style="margin:0 0 20px;font-size:20px;line-height:1.3;font-weight:600;letter-spacing:-0.01em;color:#1c1c1b;">{{.Headline}}</h1>
{{range .Choices}}<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="margin:0 0 8px;border-collapse:separate;">
<tr><td style="border:1px solid #e2e2e0;border-radius:12px;padding:0;">
<a href="{{.URL}}" style="display:block;padding:14px 16px;color:#1c1c1b;text-decoration:none;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0"><tr>
<td width="40" valign="middle"><span style="display:inline-block;width:26px;height:26px;line-height:26px;text-align:center;border-radius:7px;font-size:14px;font-weight:600;background-color:#f4f4f3;color:#1c1c1b;">{{.ID}}</span></td>
<td valign="middle"><span style="display:block;font-size:15px;font-weight:600;">{{.Label}}</span>{{if .Line}}<span style="display:block;font-size:14px;color:#6e6e6c;">{{.Line}}</span>{{end}}</td>
</tr></table>
</a>
</td></tr></table>
{{end}}<p style="margin:16px 0 0;font-size:14px;color:#6e6e6c;">{{.Help}}</p>
<hr style="margin:28px 0 18px;border:0;border-top:1px solid #ececea;">
<p style="margin:0 0 8px;font-size:13px;line-height:1.5;color:#8a8a88;">{{.Reason}}</p>
<p style="margin:0 0 8px;font-size:13px;line-height:1.5;color:#8a8a88;"><img src="{{.MarkURL}}" width="14" height="14" alt="" style="display:inline-block;vertical-align:-2px;border-radius:3px;margin-right:6px;border:0;">Shadway is an AI agent that sees work through, for days or weeks, and asks a person only when a decision is theirs. <a href="https://shadway.com" style="color:#6e6e6c;">shadway.com</a></p>
<p style="margin:0;font-size:13px;line-height:1.5;color:#8a8a88;">Shadway, Inc. never asks for passwords, payments or security codes by email.</p>
</td></tr>
</table>
</td></tr>
</table>
</body>
</html>
`))
