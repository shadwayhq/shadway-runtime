package email

import "strings"

// canonicalMessageID normalizes an RFC 5322 Message-ID to the single form this
// provider stores and compares on. It is defined once and used everywhere a
// Message-ID crosses the boundary — the value Resend reports for a send and the
// value a reply carries in In-Reply-To must reduce to the same bytes, or the
// cross-provider reply bridge silently fails to match.
//
// The normalization: strip surrounding angle brackets and whitespace, preserve
// the local part's case (it is case-sensitive per RFC 5321), and lower-case the
// domain (case-insensitive). An input with no '@' is returned bracket-stripped
// and otherwise untouched — malformed, but we do not invent structure.
func canonicalMessageID(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "<")
	s = strings.TrimSuffix(s, ">")
	s = strings.TrimSpace(s)
	at := strings.LastIndexByte(s, '@')
	if at < 0 {
		return s
	}
	return s[:at+1] + strings.ToLower(s[at+1:])
}
