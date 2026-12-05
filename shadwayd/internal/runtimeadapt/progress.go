package runtimeadapt

import (
	"strings"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rulehold"
)

// describeProgress renders what an executed action did, for the person to read as
// the mandate's progress. It is deterministic and derived only from the action
// the runtime resolved and the receipt the channel returned — never from anything
// the model wrote. That is the whole point: "Sent an email to X" can appear only
// because a send actually happened, so the app can never claim an action it did
// not take.
//
// Recipients come from the resolved Audience (the runtime-owned recipient set),
// never from a free-text param. An action this renderer does not have bespoke
// wording for still gets an honest, generic line rather than silence.
func describeProgress(action shadway.Action, result *shadway.Result) string {
	to := recipientPhrase(action.Audience)
	// A placement did not finish anything; it started a durable operation the
	// runtime now drives. Word it as a start so the person reads "started a call",
	// not "placed a call and it is done". The operation's own terminal wake later
	// produces the honest completion line.
	if result != nil && result.Operation != nil {
		// A workspace rule held the action instead of running it, so nothing
		// started: say what it waits on, in the hold's own words.
		if result.Operation.Kind == rulehold.Kind {
			if waiting, ok := result.Output["waiting"].(string); ok && waiting != "" {
				return waiting
			}
		}
		switch {
		case action.Name == "phone.call" && to != "":
			return "Started a call to " + to + "."
		case action.Name == "phone.call":
			return "Started a call."
		case strings.HasPrefix(action.Name, "browser."):
			return "Started a browser task."
		default:
			return "Started " + action.Name + "."
		}
	}
	switch action.Name {
	case "mailbox.send", "email.send":
		if to != "" {
			return "Sent an email to " + to + "."
		}
		return "Sent an email."
	case "mailbox.reply":
		if to != "" {
			return "Replied to " + to + "."
		}
		return "Replied on the conversation."
	case "mailbox.read_thread", "mailbox.search", "email.read_thread":
		return "Read the conversation."
	case "phone.call":
		if to != "" {
			return "Placed a call to " + to + "."
		}
		return "Placed a call."
	}
	// Checking on something already reported (a call, a browser run) changes
	// nothing anyone needs told; neither does any other read without its own
	// wording above. It showed in the chat as "Ran check on a call."
	if action.Effect == shadway.EffectRead || action.Name == "phone.get_call" || action.Name == "browser.get_run" {
		return ""
	}
	if strings.HasPrefix(action.Name, "browser.") {
		return "Ran a browser task."
	}
	// A generic but honest fallback: name the action without dressing it up as a
	// success it may not be. The action ran; that is all this line asserts.
	return "Ran " + action.Name + "."
}

// recipientPhrase joins a resolved audience into a readable list, bounded so a
// large recipient set does not sprawl into the summary.
func recipientPhrase(audience []string) string {
	const maxNamed = 3
	clean := make([]string, 0, len(audience))
	for _, a := range audience {
		if a = strings.TrimSpace(a); a != "" {
			clean = append(clean, shadway.ReadableAddress(a))
		}
	}
	switch {
	case len(clean) == 0:
		return ""
	case len(clean) <= maxNamed:
		return strings.Join(clean, ", ")
	default:
		return strings.Join(clean[:maxNamed], ", ") + " and others"
	}
}
