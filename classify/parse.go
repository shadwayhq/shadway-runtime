package classify

import (
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// The parsers here turn a string into a typed value or refuse it. They are the
// deterministic half of classification: a model may say "this looks like a
// payment", but the amount, the phone number, and the address are read by code
// that behaves the same on every replay and cannot be talked into a different
// answer by the text around the value.
//
// Each parser is strict about the WHOLE value: "call +1 555 0100 now" is not a
// phone number, because only a value that is nothing but an address can safely be
// treated as one. Callers that need to find values inside prose split first.

// ParseEmail returns the bare address in s, accepting a display-name form
// ("Ada <ada@example.com>") and a mailto: URL. The domain must contain a dot so
// a stray "a@b" record key is not mistaken for a mailbox.
func ParseEmail(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if rest, ok := cutPrefixFold(s, "mailto:"); ok {
		s, _, _ = strings.Cut(rest, "?")
	}
	if s == "" || !strings.Contains(s, "@") {
		return "", false
	}
	addr, err := mail.ParseAddress(s)
	if err != nil {
		return "", false
	}
	_, domain, ok := strings.Cut(addr.Address, "@")
	if !ok || !strings.Contains(domain, ".") || strings.HasPrefix(domain, ".") || strings.HasSuffix(domain, ".") {
		return "", false
	}
	return strings.ToLower(addr.Address), true
}

// ParsePhone returns s as an E.164 number ("+15551234567"). It accepts common
// punctuation (spaces, dots, dashes, parentheses) and a tel: prefix. A number
// with a leading + must have 8 to 15 digits. Without one, only a North American
// number is recognized (10 digits, or 11 starting with 1): guessing any other
// country's prefix would invent a destination.
func ParsePhone(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if rest, ok := cutPrefixFold(s, "tel:"); ok {
		s = rest
	}
	if s == "" {
		return "", false
	}
	plus := strings.HasPrefix(s, "+")
	if plus {
		s = s[1:]
	}
	var digits strings.Builder
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case r == ' ' || r == '-' || r == '.' || r == '(' || r == ')':
		default:
			return "", false
		}
	}
	d := digits.String()
	switch {
	case plus && len(d) >= 8 && len(d) <= 15 && d[0] != '0':
		return "+" + d, true
	case !plus && len(d) == 10 && d[0] >= '2':
		return "+1" + d, true
	case !plus && len(d) == 11 && d[0] == '1' && d[1] >= '2':
		return "+" + d, true
	}
	return "", false
}

// ParseURL returns s as an absolute web URL. It accepts http and https, and a
// bare "www." host (read as https). Anything else, including a relative path, is
// not a destination this parser can vouch for.
func ParseURL(s string) (*url.URL, bool) {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, " \t\n") {
		return nil, false
	}
	if strings.HasPrefix(strings.ToLower(s), "www.") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, false
	}
	return u, true
}

// Destination is the kind of outside party a string names.
type Destination string

const (
	// DestinationEmail is a mailbox.
	DestinationEmail Destination = "email"
	// DestinationPhone is a phone number.
	DestinationPhone Destination = "phone"
	// DestinationURL is a web address.
	DestinationURL Destination = "url"
)

// ParseDestination reports whether s, as a whole, names a place a message or
// data could be sent: an email address, a phone number, or a web URL. It is the
// conservative audience test for parameters no vocabulary declared a role for.
func ParseDestination(s string) (Destination, bool) {
	if _, ok := ParseEmail(s); ok {
		return DestinationEmail, true
	}
	if _, ok := ParsePhone(s); ok {
		return DestinationPhone, true
	}
	if _, ok := ParseURL(s); ok {
		return DestinationURL, true
	}
	return "", false
}

// Money is an amount in minor units of an ISO 4217 currency. Currency is empty
// when the text named none.
type Money struct {
	Currency string `json:"currency,omitempty"`
	Minor    int64  `json:"minor"`
}

// currencySymbols are the symbols the parser recognizes, longest first so "US$"
// wins over "$" deterministically. A bare "$" is read as USD: an ambiguous symbol
// still yields an amount, and the amount, not the currency, is what raises risk.
var currencySymbols = []struct{ symbol, code string }{
	{"US$", "USD"}, {"C$", "CAD"}, {"A$", "AUD"}, {"$", "USD"}, {"€", "EUR"}, {"£", "GBP"}, {"¥", "JPY"}, {"₹", "INR"},
}

// zeroDecimal lists currencies without minor units.
var zeroDecimal = map[string]bool{"JPY": true, "KRW": true, "VND": true, "CLP": true, "ISK": true}

// ParseMoney reads an amount like "$1,234.56", "USD 12", "12.50 EUR", "€1.234,56"
// or "1234.5". It refuses anything with more than one number or trailing words,
// and anything with more decimals than the currency has, so "1.2.3" or "$5 or $6"
// never becomes a single confident amount.
func ParseMoney(s string) (Money, bool) {
	s = strings.TrimSpace(s)
	var cur string
	for _, c := range currencySymbols {
		if rest, ok := strings.CutPrefix(s, c.symbol); ok {
			cur, s = c.code, strings.TrimSpace(rest)
			break
		}
		if rest, ok := strings.CutSuffix(s, c.symbol); ok {
			cur, s = c.code, strings.TrimSpace(rest)
			break
		}
	}
	if cur == "" {
		if code, rest, ok := isoAffix(s, true); ok {
			cur, s = code, rest
		} else if code, rest, ok := isoAffix(s, false); ok {
			cur, s = code, rest
		}
	}
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	whole, frac, ok := splitAmount(s)
	if !ok {
		return Money{}, false
	}
	places := 2
	if zeroDecimal[cur] {
		places = 0
	}
	if len(frac) > places {
		return Money{}, false
	}
	frac += strings.Repeat("0", places-len(frac))
	n, err := strconv.ParseInt(whole+frac, 10, 64)
	if err != nil {
		return Money{}, false
	}
	if neg {
		n = -n
	}
	return Money{Currency: cur, Minor: n}, true
}

// isoAffix strips a three-letter uppercase ISO code from the start (prefix true)
// or end of s.
func isoAffix(s string, prefix bool) (string, string, bool) {
	if len(s) < 4 {
		return "", "", false
	}
	code, rest := s[:3], s[3:]
	if !prefix {
		code, rest = s[len(s)-3:], s[:len(s)-3]
	}
	for _, r := range code {
		if r < 'A' || r > 'Z' {
			return "", "", false
		}
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return "", "", false
	}
	return code, rest, true
}

// splitAmount splits a number into whole and fractional digits, reading "," or
// "." as the decimal mark only when it is the last separator and followed by
// one or two digits; every other separator must group exactly three digits.
func splitAmount(s string) (string, string, bool) {
	if s == "" {
		return "", "", false
	}
	for _, r := range s {
		if !unicode.IsDigit(r) && r != ',' && r != '.' && r != ' ' {
			return "", "", false
		}
	}
	whole, frac := s, ""
	if i := strings.LastIndexAny(s, ".,"); i >= 0 && len(s)-i-1 >= 1 && len(s)-i-1 <= 2 {
		whole, frac = s[:i], s[i+1:]
	}
	groups := strings.FieldsFunc(whole, func(r rune) bool { return r == ',' || r == '.' || r == ' ' })
	if len(groups) == 0 {
		return "", "", false
	}
	for i, g := range groups {
		if i > 0 && len(g) != 3 {
			return "", "", false
		}
	}
	return strings.Join(groups, ""), frac, true
}

// dateLayouts are the whole-value date forms ParseDate accepts, most specific
// first. Numeric day/month forms are read month-first (US), the convention of
// the forms this runtime fills.
var dateLayouts = []string{
	time.RFC3339, "2006-01-02", "January 2, 2006", "Jan 2, 2006", "2 January 2006", "2 Jan 2006", "01/02/2006", "1/2/2006",
}

// ParseDate reads a whole-value date or timestamp. It returns the instant in UTC.
func ParseDate(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, layout := range dateLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func cutPrefixFold(s, prefix string) (string, bool) {
	if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		return s[len(prefix):], true
	}
	return s, false
}
