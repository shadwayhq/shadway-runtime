package secrets

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
)

// webhookKeyBytes is the entropy behind a webhook signing secret: 32 bytes, the
// width of the HMAC-SHA256 key it becomes.
const webhookKeyBytes = 32

// WebhookSecret is a freshly minted webhook signing secret. The full token is
// shown to the caller once, at creation or rotation; only its ciphertext is
// stored (see Cipher), because Shadway must recover the key later to sign each
// delivery — so, unlike an API key, it cannot be reduced to a one-way hash.
type WebhookSecret struct {
	// Token is the whole value, e.g. "whsec_EXAMPLE...". The part after the prefix
	// is unpadded base64url and decodes to the HMAC key, exactly as the contract
	// documents to receivers.
	Token string
}

// GenerateWebhookSecret mints a new signing secret. The 32 random bytes are
// carried as unpadded base64url so the token is URL- and header-safe and matches
// the contract's `^whsec_[A-Za-z0-9_-]{32,}$` shape (32 bytes → 43 characters).
func GenerateWebhookSecret() (WebhookSecret, error) {
	buf := make([]byte, webhookKeyBytes)
	if _, err := rand.Read(buf); err != nil {
		return WebhookSecret{}, fmt.Errorf("secrets: read randomness: %w", err)
	}
	return WebhookSecret{Token: "whsec_" + base64.RawURLEncoding.EncodeToString(buf)}, nil
}
