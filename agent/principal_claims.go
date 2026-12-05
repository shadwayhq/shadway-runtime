package agent

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
)

// The principal-claim check is the narrow, high-consequence guard behind the
// PHONE failure in the postmortem: an outward action that states a contact
// detail about the PERSON the agent acts for — a phone number, a street address —
// which the agent was never given. Asked for a number it did not have, the model
// invented one and tried to send it. This check makes an unbacked contact detail
// escalate to a human instead of going out as a fabricated fact.
//
// A detail is backed only when it traces to a principal-controlled source (the
// mandate the user wrote, a value the user supplied, an authorized profile —
// see [shadway.IsPrincipalTrusted]). A number that merely appeared in the
// counterparty's own message is NOT the principal's to assert back as "my
// number", so textual occurrence anywhere is deliberately not enough.
//
// It is intentionally limited to phone numbers and street addresses, the
// concrete identity details a wrong value on is damaging and a deterministic
// pattern can catch. It is a floor, not a proof of everything; free-form claims
// the runtime cannot establish are handled by escalation elsewhere.

var (
	// phonePattern matches a North-American / E.164-ish phone number: an optional
	// country code and separators around 10 significant digits. Loose on purpose —
	// a false match escalates for a human, it does not send a wrong number.
	phonePattern = regexp.MustCompile(`(?:\+?\d[\s.\-]?)?\(?\d{3}\)?[\s.\-]?\d{3}[\s.\-]?\d{4}`)
	// addressPattern matches a US-style street address: a number then words ending
	// in a street-type token. Narrow, to keep ordinary prose from tripping it.
	addressPattern = regexp.MustCompile(`(?i)\b\d{1,6}\s+[\w.]+(?:\s+[\w.]+){0,4}\s+(?:street|st|avenue|ave|road|rd|boulevard|blvd|lane|ln|drive|dr|court|ct|way|place|pl)\b\.?`)
)

// ValidatePrincipalClaims returns the contact details an external action states
// in its string params that no principal-controlled source backs. An empty
// result means every stated detail is backed, or the action is internal, or it
// states none. It is pure.
func ValidatePrincipalClaims(a shadway.Action, state *State, task Task) []string {
	if len(a.Audience) == 0 {
		return nil // internal action: not an outward assertion about the principal
	}
	backing := principalCorpus(state, task)

	var unbacked []string
	seen := make(map[string]bool)
	for _, key := range sortedParamKeys(a.Params) {
		text, ok := a.Params[key].(string)
		if !ok {
			continue
		}
		for _, match := range phonePattern.FindAllString(text, -1) {
			digits := digitsOf(match)
			if len(digits) < 10 || seen[digits] {
				continue
			}
			seen[digits] = true
			if !strings.Contains(backing.digits, last10(digits)) {
				unbacked = append(unbacked, strings.TrimSpace(match))
			}
		}
		for _, match := range addressPattern.FindAllString(text, -1) {
			norm := normalizeAddress(match)
			if norm == "" || seen[norm] {
				continue
			}
			seen[norm] = true
			if !strings.Contains(backing.addresses, norm) {
				unbacked = append(unbacked, strings.TrimSpace(match))
			}
		}
	}
	return unbacked
}

// principalCorpus is the text a stated contact detail may be backed by: what the
// user wrote in the mandate, and the values of world-state claims that trace to a
// principal-controlled source. A counterparty's message, a provider result, and
// unattributed history are excluded — occurrence there is not the principal's
// authority.
type corpus struct {
	digits    string
	addresses string
}

func principalCorpus(state *State, task Task) corpus {
	var text strings.Builder
	// The mandate the user authored, and the subject the authority names.
	text.WriteString(task.Goal)
	text.WriteByte(' ')
	text.WriteString(task.Mandate.Subject)
	text.WriteByte(' ')
	// World-state claims whose provenance is principal-controlled.
	for _, claim := range state.World.Claims {
		if !principalTrustedClaim(claim) {
			continue
		}
		fmt.Fprintf(&text, "%v ", claim.Value)
	}
	joined := text.String()
	return corpus{
		digits:    digitsOf(joined),
		addresses: " " + normalizeAddress(joined) + " ",
	}
}

func principalTrustedClaim(c Claim) bool {
	for _, p := range c.Provenance {
		if shadway.IsPrincipalTrusted(p) {
			return true
		}
	}
	return false
}

// digitsOf keeps only the digits of s, so "+1 (555) 123-4567" and "15551234567"
// compare through a substring search.
func digitsOf(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteByte(byte(r))
		}
	}
	return b.String()
}

// last10 returns the last ten digits, so a number backed with or without its
// country code still matches.
func last10(digits string) string {
	if len(digits) <= 10 {
		return digits
	}
	return digits[len(digits)-10:]
}

var addressPunct = regexp.MustCompile(`[^\w\s]`)

// normalizeAddress lowercases and collapses whitespace/punctuation so two
// spellings of the same address compare equal.
func normalizeAddress(s string) string {
	s = strings.ToLower(s)
	s = addressPunct.ReplaceAllString(s, " ")
	return strings.Join(strings.Fields(s), " ")
}
