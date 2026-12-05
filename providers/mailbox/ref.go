package mailbox

import (
	"fmt"
	"strings"
)

// PackRef encodes an [Account] as the opaque credential reference a task's
// Grant carries: "toolkit|user_id|connection_id" (e.g.
// "gmail|usr_123|ca_abc"). The app's resolver stores and returns this ref
// verbatim; the channel unpacks it at execution. It is account IDENTITY, not
// secret material — the mailbox tokens live in the backend's vault, keyed by
// the connection id, and never transit the SDK.
func PackRef(a Account) string {
	return a.Toolkit + "|" + a.UserID + "|" + a.ConnectionID
}

// ParseRef is PackRef's inverse. A malformed ref is a wiring bug (the app
// composed a grant this provider never issued), reported as a Go error so it
// fails loudly rather than as a recorded rejection the planner would retry.
// The Gmail evidence source shares this ref format with the mailbox capability,
// so it unpacks a connection's identity here rather than duplicating the shape.
func ParseRef(ref string) (Account, error) {
	parts := strings.Split(ref, "|")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return Account{}, fmt.Errorf("mailbox: malformed credential ref (want \"toolkit|user_id|connection_id\")")
	}
	return Account{Toolkit: parts[0], UserID: parts[1], ConnectionID: parts[2]}, nil
}
