// Package protectedstore is the hosted, isolated repository for protected data:
// the encrypted values and blobs, the key material that protects them, and the
// disclosure broker that is the only path to a plaintext. It is the one package
// allowed to read protected ciphertext.
//
// This file is the key layer. A protected value is sealed under a per-value data
// key (DEK); the DEK is itself encrypted (wrapped) under a key-encryption key
// (KEK) that a KeyProvider owns. Splitting the two lets us rotate the KEK without
// re-encrypting any value: rewrap swaps only the wrapped DEK.
package protectedstore

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
)

// dekBytes is the length of a data key: 32 bytes for AES-256-GCM.
const dekBytes = 32

// Provider ids are stored in the values.key_provider column so an Unwrap picks
// the right provider for a row sealed long ago. ProviderGCPKMS is exported
// because that provider lives in its own module, which has to stamp and check
// the same id; the local one is implemented here and needs no export.
const (
	providerLocal = "local"

	// ProviderGCPKMS is the id a Cloud KMS provider stamps on the keys it wraps.
	ProviderGCPKMS = "gcpkms"
)

// liveMode is the record mode the local provider refuses to protect. A protected
// record carries a mode: "live" for real tenant data, "test" for sandbox data.
const liveMode = "live"

// localKEKID names the single logical KEK the local provider wraps under: the
// deployment master key. Rotation is expressed through the version, not the id.
const localKEKID = "master"

// ErrLocalProviderLive is returned when the local key provider is asked to wrap a
// live-mode value. Live data must be protected by a real KMS, never by the shared
// deployment master key. A single deployment serves both live and test records,
// so this refusal is enforced here per value at wrap time, which is stronger than
// a deployment-wide boot flag.
var ErrLocalProviderLive = errors.New("protectedstore: local key provider refuses live-mode data; configure a KMS provider")

// WrappedDEK is a data key encrypted under a KEK, plus the identity of the KEK
// that wrapped it. The four fields map one-to-one onto the persisted columns
// key_provider, kek_id, kek_version, and wrapped_dek. Rewrap replaces exactly
// these four and nothing else: the value ciphertext and its AAD never name the
// KEK, so rotating the KEK cannot force a value re-encrypt (invariant 8).
type WrappedDEK struct {
	Provider   string `json:"provider"`
	KEKID      string `json:"kek_id"`
	KEKVersion string `json:"kek_version"`
	Wrapped    []byte `json:"wrapped_dek"`
}

// KeyProvider wraps and unwraps per-value data keys under a KEK it owns. The
// provider never sees a protected value, only its data key. Two implementations
// exist: the local provider (the deployment master key, for development and test)
// and the Cloud KMS provider (for production). Wrap takes the record's mode so a
// provider can refuse a mode it must not protect.
type KeyProvider interface {
	// Wrap encrypts dek and returns it with the identity of the KEK that wrapped
	// it. dek is the caller's; Wrap does not retain it.
	Wrap(ctx context.Context, mode string, dek []byte) (WrappedDEK, error)
	// Unwrap recovers the data key from a WrappedDEK this provider produced.
	Unwrap(ctx context.Context, w WrappedDEK) ([]byte, error)
}

// newDEK returns a fresh random data key.
func newDEK() ([]byte, error) {
	dek := make([]byte, dekBytes)
	if _, err := rand.Read(dek); err != nil {
		return nil, fmt.Errorf("protectedstore: read data key: %w", err)
	}
	return dek, nil
}

// localProvider wraps data keys with the deployment master key through
// secrets.Cipher. It is for development and test only and refuses live-mode data.
//
// The keyring holds one Cipher per KEK version so rotation is real and testable:
// seal under the current version, add a new version, rewrap, open under the new
// version. current names the version Wrap uses; ring maps every known version to
// its cipher so Unwrap can open a DEK wrapped under any of them.
type localProvider struct {
	current string
	ring    map[string]*secrets.Cipher
}

var _ KeyProvider = (*localProvider)(nil)

// NewLocalKeyProvider builds a local provider whose current KEK version is
// version, backed by cipher. Production wiring has exactly one version: the
// master key. Rotation tests build the struct directly with more ring entries.
func NewLocalKeyProvider(version string, cipher *secrets.Cipher) KeyProvider {
	return &localProvider{
		current: version,
		ring:    map[string]*secrets.Cipher{version: cipher},
	}
}

func (p *localProvider) Wrap(_ context.Context, mode string, dek []byte) (WrappedDEK, error) {
	if mode == liveMode {
		return WrappedDEK{}, ErrLocalProviderLive
	}
	cipher := p.ring[p.current]
	if cipher == nil {
		return WrappedDEK{}, fmt.Errorf("protectedstore: local KEK version %q missing from keyring", p.current)
	}
	wrapped, err := cipher.SealFor(localWrapPurpose(p.current), dek)
	if err != nil {
		return WrappedDEK{}, fmt.Errorf("protectedstore: wrap data key: %w", err)
	}
	return WrappedDEK{Provider: providerLocal, KEKID: localKEKID, KEKVersion: p.current, Wrapped: wrapped}, nil
}

func (p *localProvider) Unwrap(_ context.Context, w WrappedDEK) ([]byte, error) {
	if w.Provider != providerLocal {
		return nil, fmt.Errorf("protectedstore: local provider cannot unwrap key from provider %q", w.Provider)
	}
	cipher := p.ring[w.KEKVersion]
	if cipher == nil {
		return nil, fmt.Errorf("protectedstore: local KEK version %q is not in the keyring", w.KEKVersion)
	}
	dek, err := cipher.OpenFor(localWrapPurpose(w.KEKVersion), w.Wrapped)
	if err != nil {
		return nil, fmt.Errorf("protectedstore: unwrap data key: %w", err)
	}
	return dek, nil
}

// localWrapPurpose is the domain-separation context binding a wrapped DEK to its
// KEK version. It uses only fields carried in the WrappedDEK, so Unwrap can
// rebuild it exactly. Mode is not part of it: the local provider refuses live
// data outright, so every DEK it wraps is test-mode and binding the mode would
// add nothing while breaking the rebuild.
func localWrapPurpose(version string) string {
	return "protected-dek-wrap:local:" + version
}
