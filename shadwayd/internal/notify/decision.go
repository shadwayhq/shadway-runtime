package notify

import (
	"bytes"
	htmltemplate "html/template"
	"net/url"
	texttemplate "text/template"
)

// DecisionContent is what a question email says. Each choice links to the
// answer page, which confirms before answering, so a link scanner opening
// every URL in the email cannot answer for the person.
type DecisionContent struct {
	Workspace string
	JobTitle  string
	MandateID string
	Headline  string
	Why       string
	Choices   []DecisionChoice
	// OtherAllowed says the person may answer in their own words.
	OtherAllowed bool
	Next         string
	// Token is the person's answer link token. The links put it after "#",
	// which browsers never send to a server, so it stays out of every log.
	Token string
	// Owner is true when the person started the job, which is why they are
	// asked; false when the job's route sends its questions to them.
	Owner bool
	// Replies says the email has a reply address that answers the question.
	Replies bool
}

// DecisionChoice is one numbered option in the email.
type DecisionChoice struct {
	ID        string
	Label     string
	Detail    string
	Suggested bool
	Warning   string
}

type decisionEmail struct {
	DecisionContent
	Subject     string
	Choices     []decisionChoiceView
	Help        string
	JobURL      string
	Reason      string
	SettingsURL string
	MarkURL     string
}

type decisionChoiceView struct {
	DecisionChoice
	URL string
	// Line is the one line under the label: the warning when the choice
	// breaks something (that is what the person must see), else the detail.
	Line string
}

// RenderDecision renders a question email. appBaseURL is the dashboard origin
// without a trailing slash.
func RenderDecision(appBaseURL string, c DecisionContent) Message {
	e := decisionEmail{
		DecisionContent: c,
		Subject:         oneLine(c.Headline, 120),
		JobURL:          appBaseURL + "/jobs/" + url.PathEscape(c.MandateID),
		SettingsURL:     appBaseURL + "/settings/notifications",
		MarkURL:         appBaseURL + "/email/mark.png",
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
	e.Help = "Pick one to confirm it. The job keeps going while it waits."
	if c.Replies {
		e.Help = "Pick one to confirm it, or reply with the number or in your own words. The job keeps going while it waits."
	}
	job := c.JobTitle
	if job == "" {
		job = "a job"
	} else {
		job = "“" + oneLine(job, 120) + "”"
	}
	if c.Owner {
		e.Reason = "You started " + job + " in " + c.Workspace + "."
	} else {
		e.Reason = c.Workspace + " sends questions from " + job + " to you."
	}
	var text, html bytes.Buffer
	_ = decisionText.Execute(&text, e)
	_ = decisionHTML.Execute(&html, e)
	return Message{Subject: e.Subject, Text: text.String(), HTML: html.String()}
}

var decisionText = texttemplate.Must(texttemplate.New("decision").Parse(
	`{{if .JobTitle}}{{.JobTitle}}

{{end}}{{.Headline}}
{{if .Why}}
{{.Why}}
{{end}}{{range .Choices}}
{{.ID}}. {{.Label}}{{if .Suggested}} (suggested){{end}}{{if .Line}}
   {{.Line}}{{end}}
   {{.URL}}
{{end}}
{{.Help}}

Open the job: {{.JobURL}}

--
{{.Reason}} Notification settings: {{.SettingsURL}}
Shadway, Inc. never asks for passwords, payments or security codes by email.
`))

// decisionHTML follows the Question email board, pared down: the job named
// quietly above the question, the choices as one-line cards with the
// suggested one outlined, one line of help, and a two-line footer. Table
// layout and inline styles because mail clients ignore stylesheets and flex.
var decisionHTML = htmltemplate.Must(htmltemplate.New("decision").Parse(`<!DOCTYPE html>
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
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0"><tr>
<td style="font-size:15px;font-weight:600;color:#1c1c1b;"><img src="{{.MarkURL}}" width="24" height="24" alt="" style="display:inline-block;vertical-align:middle;border-radius:6px;margin-right:8px;border:0;">Shadway</td>
<td align="right" style="font-size:14px;color:#6e6e6c;">{{.Workspace}}</td>
</tr></table>
{{if .JobTitle}}<p style="margin:32px 0 6px;font-size:14px;color:#6e6e6c;">{{.JobTitle}}</p>{{end}}
<h1 style="margin:{{if .JobTitle}}0{{else}}32px 0 0{{end}};font-size:22px;line-height:1.3;font-weight:600;letter-spacing:-0.02em;color:#1c1c1b;">{{.Headline}}</h1>
{{if .Why}}<p style="margin:10px 0 0;font-size:15px;color:#555553;">{{.Why}}</p>{{end}}
<div style="height:24px;line-height:24px;">&nbsp;</div>
{{range .Choices}}<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0" style="margin:0 0 8px;border-collapse:separate;">
<tr><td style="border:{{if .Suggested}}2px solid #1c1c1b{{else}}1px solid #e2e2e0{{end}};border-radius:12px;padding:0;">
<a href="{{.URL}}" style="display:block;padding:{{if .Suggested}}13px 15px{{else}}14px 16px{{end}};color:#1c1c1b;text-decoration:none;">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" border="0"><tr>
<td width="40" valign="middle"><span style="display:inline-block;width:26px;height:26px;line-height:26px;text-align:center;border-radius:7px;font-size:14px;font-weight:600;background-color:#f4f4f3;color:#1c1c1b;">{{.ID}}</span></td>
<td valign="middle"><span style="display:block;font-size:15px;font-weight:600;">{{.Label}}</span>{{if .Line}}<span style="display:block;font-size:14px;color:{{if .Warning}}#c2410c{{else}}#6e6e6c{{end}};">{{.Line}}</span>{{end}}</td>
{{if .Suggested}}<td align="right" valign="middle" style="font-size:13px;color:#6e6e6c;white-space:nowrap;padding-left:12px;">Suggested</td>{{end}}
</tr></table>
</a>
</td></tr></table>
{{end}}<p style="margin:16px 0 0;font-size:14px;color:#6e6e6c;">{{.Help}}</p>
<hr style="margin:28px 0 18px;border:0;border-top:1px solid #ececea;">
<p style="margin:0 0 6px;font-size:13px;line-height:1.5;color:#8a8a88;">{{.Reason}} <a href="{{.JobURL}}" style="color:#6e6e6c;">Open the job</a> · <a href="{{.SettingsURL}}" style="color:#6e6e6c;">Notification settings</a></p>
<p style="margin:0;font-size:13px;line-height:1.5;color:#8a8a88;">Shadway, Inc. never asks for passwords, payments or security codes by email.</p>
</td></tr>
</table>
</td></tr>
</table>
</body>
</html>
`))
