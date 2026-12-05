package resend

// Standard-Webhooks (Svix) signature verification — the scheme Resend signs
// event deliveries with. The signed content is the literal
// "{id}.{timestamp}.{body}" where body is the RAW request bytes: the webhook
// edge MUST read the raw body before any JSON middleware, since re-serializing
// would change the bytes and break the HMAC. Same scheme as the mailbox
// provider's verifier — kept per-provider because each module must stand alone
// at breakout.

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
// before it is rejected as a possible replay (the Standard Webhooks reference
// value: 5 minutes).
const WebhookTolerance = 5 * time.Minute

// Verification failure modes, exported so the translator can branch with
// errors.Is. Messages carry the capability prefix, not the vendor's name.
var (
	ErrNoSignature   = errors.New("email: missing svix-signature header")
	ErrBadTimestamp  = errors.New("email: missing or invalid svix-timestamp header")
	ErrStaleDelivery = errors.New("email: webhook timestamp outside tolerance (possible replay)")
	ErrNoMatch       = errors.New("email: no webhook signature matched")
)

// VerifyWebhook returns nil iff at least one signature in the header is a valid
// HMAC-SHA256 over "{id}.{timestamp}.{body}" under the decoded whsec key, and
// the timestamp is within tolerance of now.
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

	key, err := decodeWhsec(secret)
	if err != nil {
		return err
	}

	signedContent := id + "." + timestamp + "." + string(body)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(signedContent))
	expected := base64.StdEncoding.EncodeToString(mac.Sum(nil))

	// The header may carry several versioned signatures; a constant-time match
	// on any is a pass. This also survives secret rotation, where deliveries are
	// signed with both keys.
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
// counterpart of VerifyWebhook, used by the fake backend (and usable for local
// end-to-end drills) so tests exercise the REAL verifier rather than a stub.
func SignWebhook(secret, id, timestamp string, body []byte) (string, error) {
	key, err := decodeWhsec(secret)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + timestamp + "." + string(body)))
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}

func decodeWhsec(secret string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil {
		return nil, fmt.Errorf("email: decode webhook secret: %w", err)
	}
	return key, nil
}
