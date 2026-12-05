// Package secrets mints and checks the API key secrets callers authenticate
// with. A secret is shown to the caller exactly once, when the key is created;
// we keep only its hash. Authentication hashes the presented secret the same way
// and looks the hash up, so the raw secret never has to be stored to be checked.
package secrets

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"strings"
)

// randomBytes is the entropy behind a secret: 32 bytes (256 bits) is far beyond
// guessable and matches the hash width.
const randomBytes = 32

// last4Len is how many trailing characters of a secret we keep in clear so a
// caller can tell two keys apart in a list without exposing the secret.
const last4Len = 4

// Secret is a freshly minted API key secret and the pieces derived from it: the
// full token to hand back once, the hash to store, and the last four characters
// to show later. The full token lives only long enough to be returned in the
// create response.
type Secret struct {
	Token string // the full secret, e.g. "sk_live_9f3k..."; shown once, never stored
	Hash  []byte // SHA-256 of Token; this is what we store and look up
	Last4 string // the last four characters of Token, safe to display
}

// Generate mints a new secret for the given mode. The token is prefixed
// "sk_live_" or "sk_test_" so its mode is legible at a glance and a test secret
// can never be mistaken for a live one. mode must be "live" or "test".
func Generate(mode string) (Secret, error) {
	if mode != "live" && mode != "test" {
		return Secret{}, fmt.Errorf("secrets: mode must be live or test, got %q", mode)
	}
	buf := make([]byte, randomBytes)
	if _, err := rand.Read(buf); err != nil {
		return Secret{}, fmt.Errorf("secrets: read randomness: %w", err)
	}
	token := "sk_" + mode + "_" + hex.EncodeToString(buf)
	return Secret{
		Token: token,
		Hash:  Hash(token),
		Last4: token[len(token)-last4Len:],
	}, nil
}

// Hash is the one-way function from a presented secret to the value we store and
// compare. Creation and authentication both call it, so a secret hashes to the
// same bytes on the way in and on every later check.
func Hash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// BearerToken pulls the secret out of an Authorization header value. It accepts
// "Bearer <token>" (the scheme the contract declares) case-insensitively on the
// scheme, and returns "" when the header is missing or not a bearer credential.
func BearerToken(authorization string) string {
	const prefix = "bearer "
	if len(authorization) <= len(prefix) || !strings.EqualFold(authorization[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(authorization[len(prefix):])
}

// Equal compares two hashes without leaking, through timing, how much of a
// guessed secret was right.
func Equal(a, b []byte) bool {
	return subtle.ConstantTimeCompare(a, b) == 1
}
