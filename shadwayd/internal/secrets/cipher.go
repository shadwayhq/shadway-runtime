package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
)

// masterKeyBytes is the required length of the master key: 32 bytes for
// AES-256-GCM.
const masterKeyBytes = 32

const contextCipherVersion byte = 1

// Cipher encrypts secrets we must be able to recover later — webhook signing
// secrets, provider credentials — under one master key, with AES-256-GCM.
// AES-GCM is authenticated, so a tampered ciphertext fails to open rather than
// decrypting to garbage. The master key lives in configuration, never in the
// database, so a database leak alone does not surrender the secrets it holds.
type Cipher struct {
	aead cipher.AEAD
	// macKey signs values the runtime must recognize later without storing
	// them (link tokens). It is derived from the master key, never the master
	// key itself, so a MAC can never be confused with ciphertext.
	macKey []byte
}

// macKeyLabel separates the MAC key from the encryption key derived from the
// same master key.
const macKeyLabel = "shadway/secrets/mac/v1"

// NewCipher builds a Cipher from a 32-byte master key.
func NewCipher(key []byte) (*Cipher, error) {
	if len(key) != masterKeyBytes {
		return nil, fmt.Errorf("secrets: master key must be %d bytes, got %d", masterKeyBytes, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("secrets: build cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("secrets: build gcm: %w", err)
	}
	derive := hmac.New(sha256.New, key)
	derive.Write([]byte(macKeyLabel))
	return &Cipher{aead: aead, macKey: derive.Sum(nil)}, nil
}

// MAC returns HMAC-SHA256 of msg bound to purpose. The same inputs always give
// the same bytes, so a value can be recomputed and checked rather than stored.
// Purpose separates uses: a MAC made for one purpose never verifies as another.
func (c *Cipher) MAC(purpose string, msg []byte) []byte {
	h := hmac.New(sha256.New, c.macKey)
	h.Write([]byte(purpose))
	h.Write([]byte{0})
	h.Write(msg)
	return h.Sum(nil)
}

// Seal encrypts plaintext and returns nonce||ciphertext as one opaque blob, safe
// to store. A fresh random nonce is prepended each time, so encrypting the same
// secret twice yields different bytes.
func (c *Cipher) Seal(plaintext []byte) ([]byte, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("secrets: read nonce: %w", err)
	}
	// Seal appends the ciphertext to its first argument, so passing nonce here
	// yields nonce||ciphertext in one allocation.
	return c.aead.Seal(nonce, nonce, plaintext, nil), nil
}

// Open reverses Seal, recovering the plaintext. It fails if the blob was
// truncated or tampered with, since GCM authenticates the ciphertext.
func (c *Cipher) Open(blob []byte) ([]byte, error) {
	ns := c.aead.NonceSize()
	if len(blob) < ns {
		return nil, errors.New("secrets: ciphertext too short to contain a nonce")
	}
	nonce, ciphertext := blob[:ns], blob[ns:]
	plaintext, err := c.aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, fmt.Errorf("secrets: open: %w", err)
	}
	return plaintext, nil
}

// SealFor encrypts plaintext and cryptographically binds it to purpose. The
// purpose is authenticated but not encrypted and should identify the tenant and
// record that may consume the value. A ciphertext copied into another tenant or
// record consequently fails to open. The leading version byte leaves room for a
// future key-ring/envelope format without guessing how legacy bytes were made.
func (c *Cipher) SealFor(purpose string, plaintext []byte) ([]byte, error) {
	if purpose == "" {
		return nil, errors.New("secrets: encryption purpose is required")
	}
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("secrets: read nonce: %w", err)
	}
	blob := make([]byte, 1, 1+len(nonce)+len(plaintext)+c.aead.Overhead())
	blob[0] = contextCipherVersion
	blob = append(blob, nonce...)
	return c.aead.Seal(blob, nonce, plaintext, []byte(purpose)), nil
}

// OpenFor decrypts a context-bound blob. It fails closed for unknown versions,
// a mismatched purpose, truncation, or any ciphertext modification.
func (c *Cipher) OpenFor(purpose string, blob []byte) ([]byte, error) {
	if purpose == "" {
		return nil, errors.New("secrets: decryption purpose is required")
	}
	if len(blob) == 0 || blob[0] != contextCipherVersion {
		return nil, errors.New("secrets: unsupported context ciphertext version")
	}
	ns := c.aead.NonceSize()
	if len(blob) < 1+ns {
		return nil, errors.New("secrets: context ciphertext too short to contain a nonce")
	}
	nonce, ciphertext := blob[1:1+ns], blob[1+ns:]
	plaintext, err := c.aead.Open(nil, nonce, ciphertext, []byte(purpose))
	if err != nil {
		return nil, fmt.Errorf("secrets: open context ciphertext: %w", err)
	}
	return plaintext, nil
}

// ApprovalInputPurpose is the stable domain-separation context for ephemeral
// approval input. Centralizing it prevents writers and readers from drifting.
func ApprovalInputPurpose(orgID, mode, approvalID string) string {
	return "approval-input:" + orgID + ":" + mode + ":" + approvalID
}

// NeedInputPurpose is the stable domain-separation context for an operation
// need's ephemeral input, bound to the tenant and the need so a sealed value
// cannot open under a different need or tenant. It mirrors ApprovalInputPurpose
// for the operation-need input path.
func NeedInputPurpose(orgID, mode, needID string) string {
	return "need-input:" + orgID + ":" + mode + ":" + needID
}

// ManagedResourcePurpose is the domain-separation context for a managed
// resource's encrypted fields. field names which column the ciphertext may
// fill ("external-ref", "credentials", "webhook-secret"), so a blob moved
// between columns fails to open just like one moved between tenants or rows.
func ManagedResourcePurpose(orgID, mode, resourceID, field string) string {
	return "managed-resource:" + orgID + ":" + mode + ":" + resourceID + ":" + field
}

// EmailMessageBodyPurpose is the domain-separation context for a sent email's
// stored body ciphertext, bound to the tenant and the message's idempotency key
// so a body cannot open under another message or another tenant.
func EmailMessageBodyPurpose(orgID, mode, idempotencyKey string) string {
	return "email-message:" + orgID + ":" + mode + ":" + idempotencyKey
}

// JobEmailBodyPurpose is the domain-separation context for the body of an
// email in a job's record, bound to the tenant and the email's id.
func JobEmailBodyPurpose(orgID, mode, emailID string) string {
	return "job-email:" + orgID + ":" + mode + ":" + emailID
}

// ProviderWebhookPurpose is the domain-separation context for a provider webhook
// endpoint's sealed fields (the provider-side id and the signing secret). It is
// keyed by provider and account rather than a tenant: the endpoint is a
// platform-account singleton, not tenant-scoped. field names the column
// ("external-ref", "secret").
func ProviderWebhookPurpose(provider, account, field string) string {
	return "provider-webhook:" + provider + ":" + account + ":" + field
}
