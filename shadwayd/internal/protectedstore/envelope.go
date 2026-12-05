package protectedstore

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
)

// envelopeSchemaVersion is the value envelope format version. It is bound into
// the AAD so a future format change can never be opened as this one. Bump it only
// for an incompatible envelope change, never for KEK rotation.
const envelopeSchemaVersion = 1

// ValueAAD is the identity a value's ciphertext is cryptographically bound to.
// AES-GCM authenticates it but does not encrypt it: moving a ciphertext to
// another org, mode, subject, value id, or kind makes it fail to open. It
// excludes the KEK identity on purpose, so re-wrapping the data key under a new
// KEK never touches the data ciphertext or this AAD (invariant 8).
type ValueAAD struct {
	Org       string
	Mode      string
	SubjectID string
	ValueID   string
	Kind      protecteddata.Kind
}

// SealedValue is an encrypted value: the AES-GCM ciphertext (nonce||ciphertext)
// and the wrapped data key. The two map onto the values-table ciphertext column
// and the four key columns. The display projection is sealed the same way.
type SealedValue struct {
	Ciphertext []byte
	DEK        WrappedDEK
}

// SealValue encrypts plaintext under a fresh data key that kp wraps. The data key
// protects this one value, then it is zeroed. aad binds the ciphertext to the
// value's identity. plaintext is the caller's; SealValue does not retain it.
func SealValue(ctx context.Context, kp KeyProvider, aad ValueAAD, plaintext []byte) (SealedValue, error) {
	dek, err := newDEK()
	if err != nil {
		return SealedValue{}, err
	}
	defer zero(dek)

	ciphertext, err := gcmSeal(dek, aad.encode(), plaintext)
	if err != nil {
		return SealedValue{}, err
	}
	wrapped, err := kp.Wrap(ctx, aad.Mode, dek)
	if err != nil {
		return SealedValue{}, err
	}
	return SealedValue{Ciphertext: ciphertext, DEK: wrapped}, nil
}

// OpenValue recovers a sealed value's plaintext. It unwraps the data key through
// kp, then opens the ciphertext under the same AAD. A wrong AAD field, a tampered
// ciphertext, or a wrapped key from another value all fail here. The returned
// bytes are the plaintext; the caller owns them and must not leak them.
func OpenValue(ctx context.Context, kp KeyProvider, aad ValueAAD, sv SealedValue) ([]byte, error) {
	dek, err := kp.Unwrap(ctx, sv.DEK)
	if err != nil {
		return nil, err
	}
	defer zero(dek)
	return gcmOpen(dek, aad.encode(), sv.Ciphertext)
}

// RewrapValue re-encrypts a value's data key under to's current KEK, leaving the
// value ciphertext untouched. It unwraps through from, then wraps through to.
// This is the whole of KEK rotation: only the four key columns change. Pass the
// same provider for from and to to rewrap under that provider's current version.
func RewrapValue(ctx context.Context, from, to KeyProvider, mode string, w WrappedDEK) (WrappedDEK, error) {
	dek, err := from.Unwrap(ctx, w)
	if err != nil {
		return WrappedDEK{}, err
	}
	defer zero(dek)
	return to.Wrap(ctx, mode, dek)
}

// encode renders the AAD as a 4-byte schema version followed by each field
// length-prefixed with its 4-byte big-endian length. Length-prefix framing means
// no field boundary can shift into a neighbor, so two different identities can
// never produce the same bytes (for example "ab"+"c" versus "a"+"bc").
func (a ValueAAD) encode() []byte {
	fields := []string{a.Org, a.Mode, a.SubjectID, a.ValueID, string(a.Kind)}
	buf := make([]byte, 0, 4+len(fields)*4+64)
	buf = binary.BigEndian.AppendUint32(buf, envelopeSchemaVersion)
	for _, f := range fields {
		buf = binary.BigEndian.AppendUint32(buf, uint32(len(f)))
		buf = append(buf, f...)
	}
	return buf
}

// gcmSeal encrypts plaintext under key with a fresh random nonce and returns
// nonce||ciphertext. aad is authenticated but not encrypted.
func gcmSeal(key, aad, plaintext []byte) ([]byte, error) {
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("protectedstore: read nonce: %w", err)
	}
	return aead.Seal(nonce, nonce, plaintext, aad), nil
}

// gcmOpen reverses gcmSeal. It fails on truncation, a wrong AAD, or any tamper.
func gcmOpen(key, aad, blob []byte) ([]byte, error) {
	aead, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	ns := aead.NonceSize()
	if len(blob) < ns {
		return nil, errors.New("protectedstore: ciphertext too short to contain a nonce")
	}
	nonce, ciphertext := blob[:ns], blob[ns:]
	plaintext, err := aead.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("protectedstore: open value: %w", err)
	}
	return plaintext, nil
}

// newGCM builds an AES-256-GCM AEAD from a 32-byte key.
func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("protectedstore: build cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("protectedstore: build gcm: %w", err)
	}
	return aead, nil
}

// zero best-effort wipes a data key after use to cut how long it stays in memory.
func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}
