package composio

// Standard-Webhooks-style (Svix) signature verification — the scheme the
// vendor signs trigger deliveries with. The signed content is the literal
// "{id}.{timestamp}.{body}" where body is the RAW request bytes: the webhook
// edge MUST read the raw body before any JSON middleware, since
// re-serializing would change the bytes and break the HMAC. Same scheme and
// shape as the browser provider's verifier — kept per-provider because each
// module must stand alone at breakout.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// WebhookTolerance bounds how far a delivery's timestamp may drift from now
// before it is rejected as a possible replay (the Standard Webhooks
// reference value: 5 minutes).
const WebhookTolerance = 5 * time.Minute

// Verification failure modes, exported so the translator can branch with
// errors.Is. Messages carry the capability prefix, not the vendor's name —
// they surface through the provider's public Translate.
var (
	ErrNoSignature   = errors.New("mailbox: missing webhook-signature header")
	ErrBadTimestamp  = errors.New("mailbox: missing or invalid webhook-timestamp header")
	ErrStaleDelivery = errors.New("mailbox: webhook timestamp outside tolerance (possible replay)")
	ErrNoMatch       = errors.New("mailbox: no webhook signature matched")
	ErrNoSecret      = errors.New("mailbox: webhook secret is empty")
)

// VerifyWebhook returns nil iff at least one signature in the header is a
// valid HMAC-SHA256 over "{id}.{timestamp}.{body}" under the subscription
// secret, and the timestamp is within tolerance of now.
//
// The key derivation follows the secret's own shape (see webhookKey): Composio
// issues raw secrets its SDKs use verbatim, while Standard Webhooks tooling
// issues whsec_-prefixed base64. Applying the wrong rule derives a different
// key and rejects every genuine delivery.
func VerifyWebhook(secret, id, timestamp, signatureHeader string, body []byte, now time.Time) error {
	if signatureHeader == "" {
		return ErrNoSignature
	}
	tsUnix, err := strconv.ParseInt(strings.TrimSpace(timestamp), 10, 64)
	if err != nil {
		return ErrBadTimestamp
	}
	if delta := now.Sub(time.Unix(tsUnix, 0)); delta > WebhookTolerance || delta < -WebhookTolerance {
		return ErrStaleDelivery
	}

	key, err := webhookKey(secret)
	if err != nil {
		return err
	}

	signedContent := id + "." + timestamp + "." + string(body)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(signedContent))
	expected := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	// The header may carry several versioned signatures; a constant-time match
	// on any is a pass. This also survives secret rotation, where deliveries
	// are signed with both keys.
	for _, tok := range strings.Fields(signatureHeader) {
		version, sig, ok := strings.Cut(tok, ",")
		if !ok || version != "v1" {
			continue
		}
		if hmac.Equal([]byte(sig), []byte(expected)) {
			return nil
		}
	}
	return ErrNoMatch
}

// SignWebhook produces the signature header value for one delivery — the
// counterpart of VerifyWebhook, used by the fake backend (and usable for
// local end-to-end drills) so tests exercise the REAL verifier rather than a
// stub.
func SignWebhook(secret, id, timestamp string, body []byte) (string, error) {
	key, err := webhookKey(secret)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + timestamp + "." + string(body)))
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}

// whsecPrefix marks a Standard Webhooks (Svix) secret: base64 key material
// behind a fixed prefix.
const whsecPrefix = "whsec_"

// webhookKey derives the HMAC key from the configured secret. A whsec_-prefixed
// secret is base64-decoded as Standard Webhooks specifies; any other secret is
// the key verbatim, which is what Composio issues and verifies with. The prefix
// is the discriminator so an operator can paste whichever form their dashboard
// shows without a separate format switch.
func webhookKey(secret string) ([]byte, error) {
	if secret == "" {
		return nil, ErrNoSecret
	}
	if encoded, ok := strings.CutPrefix(secret, whsecPrefix); ok {
		key, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return nil, fmt.Errorf("mailbox: decode whsec_ webhook secret: %w", err)
		}
		return key, nil
	}
	return []byte(secret), nil
}
