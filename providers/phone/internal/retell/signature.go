package retell

// Retell's webhook signature scheme, ported verbatim from Retell's own SDK
// (retell-sdk lib/webhook_auth: identical in the TypeScript and Python clients).
// The signed content is the literal "{body}{timestamp}" where body is the RAW
// request bytes and timestamp is the delivery's millisecond Unix time as decimal
// digits: the webhook edge MUST read the raw body before any JSON middleware,
// since re-serializing would change the bytes and break the HMAC. The header is
// "v={timestamp_ms},d={hex_sha256}", keyed with the account's API key.

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"
)

// WebhookTolerance bounds how far a delivery's timestamp may drift from now
// before it is rejected as a possible replay (Retell's SDK value: 5 minutes).
const WebhookTolerance = 5 * time.Minute

// Verification failure modes, exported so the translator can branch with
// errors.Is. Messages carry the capability prefix, not the vendor's name.
var (
	ErrNoSignature   = errors.New("phone: missing webhook signature header")
	ErrBadSignature  = errors.New("phone: malformed webhook signature header")
	ErrStaleDelivery = errors.New("phone: webhook timestamp outside tolerance (possible replay)")
	ErrNoMatch       = errors.New("phone: webhook signature did not match")
)

// VerifyWebhook returns nil iff signatureHeader is a valid HMAC-SHA256 over
// "{body}{timestamp}" under the API key, and the timestamp is within tolerance
// of now. secret is the account's Retell API key (Retell signs with the key
// itself, not a separately-minted webhook secret).
func VerifyWebhook(secret, signatureHeader string, body []byte, now time.Time) error {
	if signatureHeader == "" {
		return ErrNoSignature
	}
	tsMillis, digest, err := parseSignature(signatureHeader)
	if err != nil {
		return err
	}
	if delta := now.Sub(time.UnixMilli(tsMillis)); delta > WebhookTolerance || delta < -WebhookTolerance {
		return ErrStaleDelivery
	}

	expected := signDigest(secret, body, tsMillis)
	if !hmac.Equal([]byte(digest), []byte(expected)) {
		return ErrNoMatch
	}
	return nil
}

// SignWebhook produces the signature header value for one delivery — the
// counterpart of VerifyWebhook, used by the fake backend (and usable for local
// end-to-end drills) so tests exercise the REAL verifier rather than a stub.
func SignWebhook(secret string, body []byte, now time.Time) string {
	ts := now.UnixMilli()
	return "v=" + strconv.FormatInt(ts, 10) + ",d=" + signDigest(secret, body, ts)
}

// signDigest computes the lowercase-hex HMAC-SHA256 over body followed by the
// decimal timestamp — the exact input Retell's SDK signs.
func signDigest(secret string, body []byte, tsMillis int64) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	mac.Write([]byte(strconv.FormatInt(tsMillis, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

// parseSignature splits "v={ms},d={hex}" into its timestamp and digest.
func parseSignature(header string) (tsMillis int64, digest string, err error) {
	version, rest, ok := strings.Cut(strings.TrimSpace(header), ",")
	if !ok {
		return 0, "", ErrBadSignature
	}
	tsStr, ok := strings.CutPrefix(version, "v=")
	if !ok {
		return 0, "", ErrBadSignature
	}
	digest, ok = strings.CutPrefix(rest, "d=")
	if !ok || digest == "" {
		return 0, "", ErrBadSignature
	}
	tsMillis, parseErr := strconv.ParseInt(tsStr, 10, 64)
	if parseErr != nil {
		return 0, "", ErrBadSignature
	}
	return tsMillis, digest, nil
}
