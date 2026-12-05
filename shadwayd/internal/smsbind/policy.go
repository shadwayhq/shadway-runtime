package smsbind

import (
	"regexp"
	"strings"
)

// Reply refusals. Each is a definitive no-send the planner can act on: hand
// the request to a job, verify the sender, or ask a person.
const (
	// refuseCommits: an intake job tried to accept, confirm, or agree to
	// something. Intake passes requests on; the job that owns them commits.
	refuseCommits = "sms_reply_commits_needs_job"
	// refuseClaimsHuman: the reply says or implies a person wrote it.
	refuseClaimsHuman = "sms_reply_claims_human"
	// refuseUnverified: the reply discusses payment, identity, or bank details
	// with a sender who has not been verified through the contact on file.
	refuseUnverified = "sms_sender_unverified"
	// refuseUnbackedPromise: an intake job said someone will follow up
	// without having opened a job or reached a person.
	refuseUnbackedPromise = "sms_reply_promise_without_handoff"
	// refuseRateLimited: the conversation hit its auto-reply ceiling.
	refuseRateLimited = "sms_reply_rate_limited"
)

// replyCheck is what the reply policy needs to judge one outbound text.
type replyCheck struct {
	Body string
	// Commits is the planner's own declaration that the reply commits.
	Commits bool
	// Intake is true when the sending job is an intake job.
	Intake bool
	// SenderVerified is whether the contact proved who they are.
	SenderVerified bool
	// HandedOff is whether the conversation was handed to a job or a person
	// since the intake job started.
	HandedOff bool
}

// judgeReply returns the refusal code for a reply, or "" to send it. The
// checks are deterministic patterns, not a model: they are the backstop for
// what the intake guidance already tells the planner, so a model that ignores
// its guidance still cannot commit, pose as a person, or leak account details
// by text. They err toward refusing, since a refused reply costs a retry and
// a sent one cannot be recalled.
func judgeReply(c replyCheck) string {
	body := normalize(c.Body)
	switch {
	case claimsHuman.MatchString(body):
		return refuseClaimsHuman
	case !c.SenderVerified && sensitive.MatchString(body):
		return refuseUnverified
	case c.Intake && (c.Commits || commitment.MatchString(body)):
		return refuseCommits
	case c.Intake && !c.HandedOff && followUp.MatchString(body):
		return refuseUnbackedPromise
	}
	return ""
}

// mentionsSensitive reports whether text touches payment, identity, or bank
// details. It gates handing an unverified sender's request to other work.
func mentionsSensitive(text string) bool { return sensitive.MatchString(normalize(text)) }

func normalize(s string) string {
	s = strings.ToLower(s)
	s = strings.NewReplacer("’", "'", "‘", "'").Replace(s)
	return strings.Join(strings.Fields(s), " ")
}

var (
	// claimsHuman catches a reply asserting a person wrote it. Replies come
	// from the org's name, and a direct question gets an honest answer.
	claimsHuman = regexp.MustCompile(`\b(i'?m|i am|this is) (a )?(real |live )?(person|human)\b|\bnot a (bot|robot|machine|ai)\b|\b(i'?m|i am) not (an? )?(bot|robot|ai|automated)\b`)

	// sensitive covers payment, identity, and bank details.
	sensitive = regexp.MustCompile(`\b(card number|credit card|debit card|cvv|cvc|expiration date|expiry date|bank account|account number|routing number|iban|swift|sort code|wire (transfer|instructions)|ach|direct deposit|payment (details|info|information|method)|billing (details|info|information|address)|social security|ssn|tax id|ein|driver'?s licen[cs]e|passport|date of birth|dob|password|pin code|one[- ]time code|verification code|login)\b`)

	// commitment covers acceptance, confirmation, and changes to money or
	// terms. A plain acknowledgment ("got it", "thanks") does not match.
	commitment = regexp.MustCompile(`\b(we|i) (accept|agree|approve|confirm|guarantee|promise|commit)\b|\b(accepted|approved|confirmed|booked|scheduled|reserved|deal)\b|\b(that|this|it|tuesday|monday|wednesday|thursday|friday|saturday|sunday|tomorrow|today) (works|is fine|is confirmed)\b|\b(see you (on|at|then|tomorrow))\b|\b(we'?ll|we will|i'?ll|i will) (refund|credit|waive|discount|pay|charge|cancel|change your|update your)\b|\b(refund(ed)?|price match|discount of|\$\s?\d)`)

	// followUp covers promises that someone will get back to the contact.
	followUp = regexp.MustCompile(`\b(we'?ll|we will|someone will|somebody will|a (person|team member|member of (our|the) team) will|the team will|i'?ll have someone)( be)? (follow(ing)? up|get(ting)? back|reach(ing)? out|be in touch|call you|text you|contact you)\b|\bwill follow up\b`)
)
