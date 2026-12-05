// Package actionwords names actions and the runtime's pause reasons the way a
// person reads them. The chat, the dashboard's emails and anything else a
// person reads use it, so "phone.call" and "requirements:message_judge_failed"
// never reach them as ids.
package actionwords

import (
	"regexp"
	"strings"
)

// Read-back companions (get_run, get_call, get_delivery) are how an agent
// learns the outcome of an action it already took; they grant nothing new, so
// their phrase is empty and lists fold them into their action.
var phrases = map[string]string{
	"browser.run":            "Use a web browser",
	"browser.get_run":        "",
	"browser.cancel_run":     "",
	"email.send":             "Send email",
	"email.reply":            "Reply to email",
	"email.draft":            "Draft email",
	"email.read":             "Read email",
	"email.read_thread":      "Read email threads",
	"email.search":           "Search email",
	"email.archive":          "Archive email",
	"email.get_delivery":     "",
	"mailbox.send":           "Send email from your mailbox",
	"mailbox.reply":          "Reply from your mailbox",
	"mailbox.read_thread":    "Read your email threads",
	"mailbox.search":         "Search your mailbox",
	"mailbox.get_attachment": "Open email attachments",
	"phone.call":             "Make phone calls",
	"phone.get_call":         "",
	"phone.text":             "Send texts",
	"sms.send":               "Send texts",
	"sms.reply":              "Reply by text",
	"sms.read_conversation":  "",
	"sms.attach_to_job":      "Hand conversations to jobs",
	"sms.open_job":           "Open jobs for texts",
	"sms.escalate":           "Ask a person to take a conversation",
	"research.search":        "Search the web",
	"research.read":          "Read web pages",
	"verify.identity":        "Verify identity",
}

// Phrase names one capability: its known phrase ("Make phone calls"), empty
// for a read-back companion, or for a custom capability ("procurement.
// create_po") the humanized id, "Procurement: create po", which reads
// acceptably and never invents meaning.
func Phrase(capability string) string {
	if phrase, known := phrases[capability]; known {
		return phrase
	}
	return Humanize(capability)
}

// Humanize turns an id into words without a table.
func Humanize(capability string) string {
	namespace, action, found := strings.Cut(capability, ".")
	if !found {
		return strings.ReplaceAll(capability, "_", " ")
	}
	if namespace != "" {
		namespace = strings.ToUpper(namespace[:1]) + namespace[1:]
	}
	return namespace + ": " + strings.ReplaceAll(action, "_", " ")
}

var capabilityID = regexp.MustCompile(`\b[a-z]+\.[a-z_]+\b`)

// InSentence rewrites known capability ids inside a runtime-written sentence
// ("Approval needed to phone.call for ...") into their phrases, lower-cased to
// sit mid-sentence. Unknown ids are left alone: a domain or file name can look
// like one.
func InSentence(text string) string {
	return capabilityID.ReplaceAllStringFunc(text, func(id string) string {
		phrase := phrases[id]
		if phrase == "" {
			return id
		}
		return strings.ToLower(phrase[:1]) + phrase[1:]
	})
}

// reasons are the runtime's pause and denial codes in words.
var reasons = map[string]string{
	"requirements:human_approval":           "Your rules ask someone to approve this first.",
	"requirements:unbacked_figure":          "It states a number Shadway couldn't find in the job.",
	"requirements:unbacked_principal_claim": "It says something on your behalf that Shadway couldn't confirm.",
	"requirements:message_promise":          "The message makes a promise on your behalf.",
	"requirements:message_disclosure":       "The message shares private information.",
	"requirements:message_unbacked_fact":    "The message states something Shadway couldn't find in the job.",
	"requirements:message_consequential":    "The message may commit you or share something it shouldn't.",
	"requirements:message_low_confidence":   "Shadway couldn't confirm what part of the message says.",
	"requirements:message_judge_failed":     "Shadway couldn't check the message.",
	"requirements:message_no_judgment":      "Shadway couldn't check the message.",
	"verifier:escalate":                     "A second check wants a person to look first.",
}

var reasonCode = regexp.MustCompile(`^[a-z_]+:[a-z_]+$`)

// Reason says why an action waits. A code it doesn't know still never reaches
// a person as a code; prose passes through with its ids rewritten.
func Reason(reason string) string {
	if text, ok := reasons[reason]; ok {
		return text
	}
	if reasonCode.MatchString(reason) {
		return "Shadway wants you to check this first."
	}
	return InSentence(reason)
}
