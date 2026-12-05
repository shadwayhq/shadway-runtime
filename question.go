package shadway

import (
	"strconv"
	"strings"
)

// ActionQuestion is the yes-or-no question a person answers to let an action
// run, naming who it reaches: "Call (312) 555-0147?". It reads only the
// resolved Audience, never a model-written param, so the question cannot name
// someone the action does not reach. It returns "" for an action it has no
// wording for, and the caller words that one itself.
func ActionQuestion(a Action) string {
	who := audiencePhrase(a.Audience)
	if who == "" {
		return ""
	}
	switch a.Name {
	case "phone.call":
		return "Call " + who + "?"
	case "email.send", "mailbox.send":
		return "Email " + who + "?"
	case "email.reply", "mailbox.reply":
		return "Reply to " + who + "?"
	case "mailbox.forward":
		return "Forward the email to " + who + "?"
	case "sms.send", "sms.reply":
		return "Text " + who + "?"
	}
	return ""
}

// audiencePhrase names the first recipient and counts the rest, so a long
// recipient list stays one readable line.
func audiencePhrase(audience []string) string {
	var named []string
	for _, a := range audience {
		if a = strings.TrimSpace(a); a != "" {
			named = append(named, ReadableAddress(a))
		}
	}
	switch len(named) {
	case 0:
		return ""
	case 1:
		return named[0]
	case 2:
		return named[0] + " and " + named[1]
	}
	return named[0] + " and " + strconv.Itoa(len(named)-1) + " others"
}

// ReadableAddress writes a North American E.164 number the way people read
// it, "(312) 555-0147". Any other address, an email or an international
// number, is returned as given.
func ReadableAddress(addr string) string {
	if len(addr) != 12 || !strings.HasPrefix(addr, "+1") {
		return addr
	}
	digits := addr[2:]
	for _, r := range digits {
		if r < '0' || r > '9' {
			return addr
		}
	}
	return "(" + digits[:3] + ") " + digits[3:6] + "-" + digits[6:]
}
