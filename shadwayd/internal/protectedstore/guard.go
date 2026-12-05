package protectedstore

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
)

// Guard is the concrete leak boundary that backs protecteddata.Guard. It is
// defense in depth, not the primary guarantee: the structural rule is that a
// Plaintext never enters a prompt, an action's params, durable state, a result,
// or a model request in the first place. This type is the backstop that turns a
// structural mistake into a loud, testable failure instead of a silent leak.
//
// It catches a leak two ways. First, a fingerprint registry: the broker registers
// an HMAC of every full value it materializes, for a bounded window, so a value
// that escapes into a durable payload or a model request is recognized even
// though the registry holds no plaintext of its own. Second, shape patterns:
// an SSN, a Luhn-valid card number, or a test canary marker is caught by its form
// alone, whether or not it was ever materialized in this process.
//
// The registry keys on an HMAC so the guard never stores a raw secret. Detection
// tokenizes the payload and HMACs each candidate token, so a value survives
// reformatting (dashes or spaces stripped) but the guard still holds nothing
// sensitive at rest.
type Guard struct {
	mu     sync.Mutex
	key    []byte               // per-process HMAC key; the registry is meaningless without it
	prints map[string]time.Time // fingerprint hex -> expiry
	ttl    time.Duration
	now    func() time.Time
}

var _ protecteddata.Guard = (*Guard)(nil)

// defaultFingerprintTTL bounds how long a materialized value stays recognizable.
// A disclosure and the sinks that might mistakenly capture it happen within one
// step, so minutes is ample; past the window the fingerprint is pruned so the
// registry cannot grow without bound.
const defaultFingerprintTTL = 10 * time.Minute

// minRegisterLen is the shortest value worth fingerprinting. A short value (a
// last4, a two-digit code) collides with ordinary text and would flag legitimate
// masked displays, so the registry holds only whole secrets. Shape patterns still
// cover the structured short forms that matter, like an SSN.
const minRegisterLen = 6

// shapePatterns match a protected value by its form alone, independent of the
// registry. tokenBreak splits a payload into the candidate tokens the registry is
// checked against.
var (
	canaryPattern = regexp.MustCompile(`SHADWAY_CANARY_[0-9A-Za-z]+`)
	ssnPattern    = regexp.MustCompile(`\b\d{3}-\d{2}-\d{4}\b`)
	digitRun      = regexp.MustCompile(`\d[\d -]{11,21}\d`)
	tokenBreak    = regexp.MustCompile(`[\s"',:;{}\[\]()<>\\]+`)
)

// NewGuard returns a ready Guard. now defaults to time.Now in UTC.
func NewGuard(now func() time.Time) *Guard {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		// A process without a working CSPRNG cannot safely run the protected plane.
		panic(fmt.Sprintf("protectedstore: guard key: %v", err))
	}
	return &Guard{key: key, prints: make(map[string]time.Time), ttl: defaultFingerprintTTL, now: now}
}

// Register fingerprints a materialized secret for the bounded window. The broker
// calls it for every full value it discloses, so an accidental capture of that
// value into a durable surface or a model request is caught. It stores only an
// HMAC, in two forms (as given, and alphanumeric-only) so the value is recognized
// even if a sink reformats it. Values shorter than minRegisterLen are ignored.
func (g *Guard) Register(secret []byte) {
	if len(secret) < minRegisterLen {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.prune()
	expiry := g.now().Add(g.ttl)
	g.prints[g.fingerprint(secret)] = expiry
	if stripped := alnumOnly(secret); len(stripped) >= minRegisterLen && !hmac.Equal(stripped, secret) {
		g.prints[g.fingerprint(stripped)] = expiry
	}
}

// RegisterCanary fingerprints a test canary so a test can assert the guard would
// have caught it even without the shape pattern. Production code does not call it.
func (g *Guard) RegisterCanary(s string) { g.Register([]byte(s)) }

// CheckDurable scans bytes bound for a durable surface and errors if they carry a
// registered secret or match a protected-value shape. The caller must abort the
// write on error. The error never contains the offending value, only what kind of
// match fired and where.
func (g *Guard) CheckDurable(_ context.Context, surface string, payload []byte) error {
	if match := g.scanRecord(payload); match != "" {
		return fmt.Errorf("protectedstore: guard blocked a protected value from durable surface %q (%s)", surface, match)
	}
	return nil
}

// redacted replaces a protected value the guard removed from a payload.
const redacted = "[redacted]"

// SanitizeJSON returns a JSON payload with every protected value in its text
// removed: card- and SSN-shaped runs, canary markers, and registered values,
// each replaced with [redacted]. Numbers are left as they are: a timestamp, a
// duration or an amount is structure, never a value someone typed, and reading
// them as card numbers is how a production call's end-of-call webhook was
// refused forever. ok is false when the payload isn't JSON, and the caller
// checks it whole instead.
//
// It is for records the system must keep, such as a provider's delivery, where
// refusing the whole record to keep one value out would also lose everything
// else in it.
func (g *Guard) SanitizeJSON(payload []byte) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	out, err := json.Marshal(g.sanitizeValue(v))
	if err != nil {
		return nil, false
	}
	return out, true
}

func (g *Guard) sanitizeValue(v any) any {
	switch t := v.(type) {
	case string:
		return g.redactText(t)
	case []any:
		for i := range t {
			t[i] = g.sanitizeValue(t[i])
		}
		return t
	case map[string]any:
		for k, val := range t {
			t[k] = g.sanitizeValue(val)
		}
		return t
	}
	return v
}

// redactText removes every protected value from one string.
func (g *Guard) redactText(s string) string {
	if g.scan([]byte(s)) == "" {
		return s
	}
	s = canaryPattern.ReplaceAllString(s, redacted)
	s = ssnPattern.ReplaceAllString(s, redacted)
	s = digitRun.ReplaceAllStringFunc(s, func(run string) string {
		if cardShaped(alnumOnly([]byte(run))) {
			return redacted
		}
		return run
	})
	if g.scanRegistry([]byte(s)) == "" {
		return s
	}
	// A registered value is a token: replace each token that matches, and
	// keep the separators and the rest of the text.
	var b strings.Builder
	last := 0
	for _, sep := range tokenBreak.FindAllStringIndex(s, -1) {
		b.WriteString(g.redactToken(s[last:sep[0]]))
		b.WriteString(s[sep[0]:sep[1]])
		last = sep[1]
	}
	b.WriteString(g.redactToken(s[last:]))
	return b.String()
}

// redactToken replaces a token that matches a registered value.
func (g *Guard) redactToken(tok string) string {
	if tok != "" && g.scanRegistry([]byte(tok)) != "" {
		return redacted
	}
	return tok
}

// CheckModelRequest scans an outbound model request before it is sent, so a leak
// never reaches a vendor.
func (g *Guard) CheckModelRequest(_ context.Context, texts []string) error {
	if match := g.scanTexts(texts); match != "" {
		return fmt.Errorf("protectedstore: guard blocked a protected value from a model request (%s)", match)
	}
	return nil
}

// CheckModelCompletion scans a model completion (message text, reasoning, tool-
// call arguments) before any of it becomes durable or a proposed action, so a
// value echoed back by a compromised page cannot persist or drive an effect.
func (g *Guard) CheckModelCompletion(_ context.Context, texts []string) error {
	if match := g.scanTexts(texts); match != "" {
		return fmt.Errorf("protectedstore: guard blocked a protected value echoed in a model completion (%s)", match)
	}
	return nil
}

// scanTexts joins and scans several strings.
func (g *Guard) scanTexts(texts []string) string {
	for _, t := range texts {
		if match := g.scan([]byte(t)); match != "" {
			return match
		}
	}
	return ""
}

// scanRecord scans a payload about to be stored, value by value when it is
// JSON. Text gets every check. A number gets only the card check, which needs
// a card network's prefix: scanning raw bytes read a call's 13-digit
// millisecond timestamp as a card number and refused the record of the call
// ending, and any of the guard's sinks (a job's state, its ledger) could
// refuse a write the same way. Anything that isn't JSON is scanned whole.
func (g *Guard) scanRecord(payload []byte) string {
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return g.scan(payload)
	}
	return g.scanValue(v)
}

// scanValue scans the text in a decoded JSON value: its strings and its keys.
func (g *Guard) scanValue(v any) string {
	switch t := v.(type) {
	case string:
		return g.scan([]byte(t))
	case json.Number:
		if cardShaped(alnumOnly([]byte(t.String()))) {
			return "payment-card shape"
		}
	case []any:
		for _, e := range t {
			if m := g.scanValue(e); m != "" {
				return m
			}
		}
	case map[string]any:
		for k, e := range t {
			if m := g.scan([]byte(k)); m != "" {
				return m
			}
			if m := g.scanValue(e); m != "" {
				return m
			}
		}
	}
	return ""
}

// scan reports a non-empty description of the first match found, or "" if the
// payload is clean. It checks shape patterns first (independent of any
// registration) then the fingerprint registry over the payload's tokens.
func (g *Guard) scan(payload []byte) string {
	if canaryPattern.Match(payload) {
		return "canary marker"
	}
	if ssnPattern.Match(payload) {
		return "ssn shape"
	}
	for _, run := range digitRun.FindAll(payload, -1) {
		if cardShaped(alnumOnly(run)) {
			return "payment-card shape"
		}
	}
	return g.scanRegistry(payload)
}

// scanRegistry tokenizes the payload and reports whether any token, as-is or
// alphanumeric-only, matches a live fingerprint.
func (g *Guard) scanRegistry(payload []byte) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.prune()
	if len(g.prints) == 0 {
		return ""
	}
	for _, tok := range tokenBreak.Split(string(payload), -1) {
		if tok == "" {
			continue
		}
		if _, ok := g.prints[g.fingerprint([]byte(tok))]; ok {
			return "registered value"
		}
		if stripped := alnumOnly([]byte(tok)); len(stripped) >= minRegisterLen {
			if _, ok := g.prints[g.fingerprint(stripped)]; ok {
				return "registered value"
			}
		}
	}
	return ""
}

// fingerprint is the HMAC of a candidate under the per-process key. Callers hold
// g.mu.
func (g *Guard) fingerprint(b []byte) string {
	mac := hmac.New(sha256.New, g.key)
	mac.Write(b)
	return hex.EncodeToString(mac.Sum(nil))
}

// prune drops expired fingerprints. Callers hold g.mu.
func (g *Guard) prune() {
	now := g.now()
	for fp, expiry := range g.prints {
		if !expiry.After(now) {
			delete(g.prints, fp)
		}
	}
}

// alnumOnly returns the ASCII letters and digits of b, lowercased. It is how a
// value is compared across reformatting: "123-45-6789" and "123 45 6789" reduce
// to the same bytes.
func alnumOnly(b []byte) []byte {
	out := make([]byte, 0, len(b))
	for _, c := range b {
		switch {
		case c >= '0' && c <= '9':
			out = append(out, c)
		case c >= 'a' && c <= 'z':
			out = append(out, c)
		case c >= 'A' && c <= 'Z':
			out = append(out, c+('a'-'A'))
		}
	}
	return out
}

// cardShaped reports whether a digit run could be a card number: a card
// network's prefix (2 through 6: Mastercard's 2-series, Amex, Diners and JCB's
// 3, Visa's 4, Mastercard's 5, Discover and UnionPay's 6) and a valid Luhn
// checksum. Luhn alone passes one random number in ten, and the guard scans
// whole provider payloads: a call's millisecond timestamps are 13 digits, and
// one that passed held a production call's end-of-call webhooks forever, so
// the job never learned the call had ended. Timestamps begin with 1 until
// 2033. A UATP airline card also begins with 1, a gap this accepts.
func cardShaped(digits []byte) bool {
	if len(digits) == 0 || digits[0] < '2' || digits[0] > '6' {
		return false
	}
	return luhnValid(digits)
}

// luhnValid reports whether a digit-only byte slice of plausible card length
// passes the Luhn checksum. It is what separates a real card number from an
// arbitrary long digit run (an id, a timestamp), so the card shape pattern does
// not flag every long number.
func luhnValid(digits []byte) bool {
	if len(digits) < 13 || len(digits) > 19 {
		return false
	}
	sum := 0
	double := false
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i] - '0')
		if d < 0 || d > 9 {
			return false
		}
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}
