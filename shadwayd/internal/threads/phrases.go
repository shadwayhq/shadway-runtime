package threads

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/actionwords"

// The launch review is read by the person granting authority, so it must name
// actions the way they think of them ("Send email"), never as capability ids.
// Read-back companions (get_run, get_call, get_delivery) are how an agent learns
// the outcome of an action it already took; they grant nothing new, so they fold
// into their action instead of appearing as a second line.

// capabilityList turns capability ids into distinct plain phrases, in order.
func capabilityList(capabilities []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(capabilities))
	for _, capability := range capabilities {
		phrase := actionwords.Phrase(capability)
		if phrase == "" || seen[phrase] {
			continue
		}
		seen[phrase] = true
		out = append(out, phrase)
	}
	return out
}
