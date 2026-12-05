// Package webhook holds the verification helpers connector triggers use on
// inbound deliveries. Every helper compares in constant time and every
// delivery is verified before its body is parsed.
package webhook

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"hash"
	"strings"
	"time"
)

// ErrUnverified is returned for a delivery that fails verification. It never
// says which check failed.
var ErrUnverified = errors.New("webhook: delivery could not be verified")

// DeriveSecret derives a per-subscription shared secret from the deployment
// key, so the value a vendor echoes back (a Graph clientState, a Drive
// channel token) never needs storing: it is recomputed on each delivery.
// The result is URL-safe and at most 128 characters, within every vendor's
// limit.
func DeriveSecret(key []byte, parts ...string) string {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write([]byte("connector-webhook-secret"))
	for _, p := range parts {
		_, _ = m.Write([]byte{0})
		_, _ = m.Write([]byte(p))
	}
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// EqualSecret compares a delivered shared secret with the expected one in
// constant time. An empty expected value never matches.
func EqualSecret(expected, delivered string) bool {
	if expected == "" {
		return false
	}
	return hmac.Equal([]byte(expected), []byte(delivered))
}

// Algorithm selects the HMAC hash.
type Algorithm int

// Supported HMAC hashes.
const (
	SHA256 Algorithm = iota + 1
	SHA1
)

// Encoding selects how a signature is written.
type Encoding int

// Signature encodings.
const (
	Hex Encoding = iota + 1
	Base64
)

// VerifyHMAC checks that signature is the HMAC of payload under secret. The
// signature may carry a scheme prefix such as "sha256=".
func VerifyHMAC(secret []byte, payload []byte, signature string, alg Algorithm, enc Encoding) error {
	if len(secret) == 0 || signature == "" {
		return ErrUnverified
	}
	if _, after, ok := strings.Cut(signature, "="); ok && (strings.HasPrefix(signature, "sha256=") || strings.HasPrefix(signature, "sha1=")) {
		signature = after
	}
	var provided []byte
	var err error
	switch enc {
	case Hex:
		provided, err = hex.DecodeString(signature)
	case Base64:
		provided, err = base64.StdEncoding.DecodeString(signature)
	default:
		return ErrUnverified
	}
	if err != nil {
		return ErrUnverified
	}
	var h func() hash.Hash
	switch alg {
	case SHA256:
		h = sha256.New
	case SHA1:
		h = sha1.New
	default:
		return ErrUnverified
	}
	m := hmac.New(h, secret)
	_, _ = m.Write(payload)
	if !hmac.Equal(m.Sum(nil), provided) {
		return ErrUnverified
	}
	return nil
}

// CheckTimestamp rejects a signed timestamp outside tolerance of now, the
// replay window for schemes that sign one.
func CheckTimestamp(signed, now time.Time, tolerance time.Duration) error {
	d := now.Sub(signed)
	if d < -tolerance || d > tolerance {
		return ErrUnverified
	}
	return nil
}
