// Package signer is shadwayd's concrete [shadway.Signer]: it seals a mandate's
// authority with an in-process Ed25519 key and verifies a stored mandate against a
// keyring on read. Authority in shadwayd is a signed document, not a database row —
// the mandate_authority_versions table keeps the signed bytes and they are
// re-verified every time they are loaded, so a tampered or forged authority is
// refused before the gateway ever judges it.
//
// # Key id is the trust anchor
//
// [shadway.Mandate.Verify] trusts the keyring's contents, never a field on the
// document: a mandate names a KeyID and its signature is honored only if that id is
// in the ring and the signature checks out under it. A mandate naming an unknown
// key fails; swapping KeyID to another known key cannot forge authority because the
// existing signature will not verify under a different key.
//
// # The KMS seam
//
// This signer holds a raw private key in process — fine for development and
// staging, not for production authority over real money or account actions.
// Production replaces the Sign half with a KMS/HSM call (the private key never
// leaves the boundary) while reusing this exact [Keyring] for verification, which
// only ever needs public keys. The [shadway.Signer] port is that seam: no caller
// changes when the backend does.
package signer

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"
)

// Ed25519Signer signs with one active key and verifies against a ring of public
// keys selected by key id.
type Ed25519Signer struct {
	ring        Keyring
	activeKeyID string
	active      ed25519.PrivateKey
}

var _ shadway.Signer = (*Ed25519Signer)(nil)

// Verify delegates to the signer's [Keyring] — the same verification logic a
// future KMS-backed signer reuses, without embedding the ring into this type's
// public API.
func (s *Ed25519Signer) Verify(payload, sig []byte, keyID string) error {
	return s.ring.Verify(payload, sig, keyID)
}

// New builds a signer whose ring holds every keypair in keys and whose active
// signing key is activeKeyID. Every private key's public half is derived into the
// ring, so a signature from any of them verifies while only the active key signs
// new mandates. It fails on an empty set, a malformed key, or an active id absent
// from the set — a signer that cannot name its own active key must not start.
func New(activeKeyID string, keys map[string]ed25519.PrivateKey) (*Ed25519Signer, error) {
	if len(keys) == 0 {
		return nil, errors.New("signer: needs at least one key")
	}
	active, ok := keys[activeKeyID]
	if !ok {
		return nil, fmt.Errorf("signer: active key %q is not in the keyring", activeKeyID)
	}
	ring := Keyring{keys: make(map[string]ed25519.PublicKey, len(keys))}
	for id, priv := range keys {
		if len(priv) != ed25519.PrivateKeySize {
			return nil, fmt.Errorf("signer: key %q is not a valid Ed25519 private key", id)
		}
		pub, ok := priv.Public().(ed25519.PublicKey)
		if !ok {
			return nil, fmt.Errorf("signer: key %q has no Ed25519 public half", id)
		}
		ring.keys[id] = pub
	}
	return &Ed25519Signer{ring: ring, activeKeyID: activeKeyID, active: active}, nil
}

// Sign signs payload with the active key and reports that key's id. It never
// errors: the constructor validated the key and ed25519.Sign is total for a
// correctly sized key.
func (s *Ed25519Signer) Sign(payload []byte) (sig []byte, keyID string, err error) {
	return ed25519.Sign(s.active, payload), s.activeKeyID, nil
}

// Keyring maps key ids to the public keys shadwayd verifies under. It is the trust
// anchor from [shadway.Mandate.Verify]'s contract: verification is purely local, so
// a KMS-backed signer and this one share the exact verification path.
type Keyring struct {
	keys map[string]ed25519.PublicKey
}

// Verify rejects an unknown key id (the ring is the trust anchor) and then checks
// the signature. Both failure modes error; an unverifiable mandate carries no
// authority.
func (r Keyring) Verify(payload, sig []byte, keyID string) error {
	pub, ok := r.keys[keyID]
	if !ok {
		return fmt.Errorf("signer: unknown signing key %q", keyID)
	}
	if !ed25519.Verify(pub, payload, sig) {
		return errors.New("signer: signature does not verify")
	}
	return nil
}

// Generate mints a fresh keypair from the OS CSPRNG, for dev bootstrap and tests.
func Generate() (ed25519.PrivateKey, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("signer: generate key: %w", err)
	}
	return priv, nil
}

// ParseSeed reconstructs a private key from a base64-encoded 32-byte seed, the form
// a dev/staging signing key rides in configuration. A stable seed (rather than a
// per-process key) is what keeps a mandate signed before a restart verifiable
// after it.
func ParseSeed(encoded string) (ed25519.PrivateKey, error) {
	seed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("signer: decode seed: %w", err)
	}
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("signer: seed must be %d bytes, got %d", ed25519.SeedSize, len(seed))
	}
	return ed25519.NewKeyFromSeed(seed), nil
}
