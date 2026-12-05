package protectedstore

import (
	"bytes"
	"context"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
)

// blobSchemaVersion is the blob envelope format version, bound into every chunk
// AAD and into the manifest. Bump it only for an incompatible format change.
const blobSchemaVersion = 1

// A blob's plaintext is split into fixed-size chunks, each sealed under the
// blob's data key with AES-256-GCM. Every chunk gets a distinct nonce derived
// from a per-blob random prefix and the chunk index, so no nonce ever repeats
// under one data key without storing a nonce per chunk.
//
// The GCM nonce is 12 bytes: an 8-byte random prefix plus a 4-byte big-endian
// index. The manifest reserves the maximum index (0xFFFFFFFF) for its own nonce,
// so a blob may hold at most maxBlobChunks chunks and the manifest nonce can
// never collide with a chunk nonce.
const (
	noncePrefixBytes = 8
	nonceBytes       = noncePrefixBytes + 4
	manifestNonceIdx = 0xFFFFFFFF
	maxBlobChunks    = manifestNonceIdx // indices 0..maxBlobChunks-1 are chunks
)

// BlobAAD is the identity a blob's manifest is bound to. Like ValueAAD it
// excludes the KEK identity so rewrap never touches blob ciphertext.
type BlobAAD struct {
	Org       string
	Mode      string
	SubjectID string
	BlobID    string
	Kind      protecteddata.Kind
}

// BlobManifest describes an encrypted blob's shape. It is sealed under the blob's
// data key and authenticated before any chunk is read, so a reader knows exactly
// how many chunks of what size it must see. NoncePrefix seeds every chunk nonce
// and is also stored in the clear (a nonce is not secret); the reader checks the
// authenticated copy here against the clear copy so neither can be swapped.
type BlobManifest struct {
	BlobID      string `json:"blob_id"`
	NoncePrefix []byte `json:"nonce_prefix"`
	TotalSize   int64  `json:"total_size"`
	ChunkSize   int    `json:"chunk_size"`
	TotalChunks int    `json:"total_chunks"`
	Schema      int    `json:"schema_version"`
}

// SealedBlob is an encrypted blob: the sealed manifest, the sealed chunks in
// order, the clear nonce prefix the reader needs to open the manifest, and the
// wrapped data key. Each chunk holds only its GCM output; its nonce is derived,
// which is what forces the reader to read chunks in the right order.
type SealedBlob struct {
	Manifest    []byte
	NoncePrefix []byte
	Chunks      [][]byte
	DEK         WrappedDEK
}

// SealBlob encrypts plaintext into chunks of chunkSize bytes under a fresh data
// key that kp wraps. It fails a blob too large to index. plaintext is the
// caller's; SealBlob does not retain it.
func SealBlob(ctx context.Context, kp KeyProvider, aad BlobAAD, chunkSize int, plaintext []byte) (SealedBlob, error) {
	if chunkSize <= 0 {
		return SealedBlob{}, errors.New("protectedstore: blob chunk size must be positive")
	}
	total := (len(plaintext) + chunkSize - 1) / chunkSize
	if total > maxBlobChunks {
		return SealedBlob{}, fmt.Errorf("protectedstore: blob needs %d chunks, max is %d", total, maxBlobChunks)
	}

	dek, err := newDEK()
	if err != nil {
		return SealedBlob{}, err
	}
	defer zero(dek)
	aead, err := newGCM(dek)
	if err != nil {
		return SealedBlob{}, err
	}

	prefix := make([]byte, noncePrefixBytes)
	if _, err := rand.Read(prefix); err != nil {
		return SealedBlob{}, fmt.Errorf("protectedstore: read nonce prefix: %w", err)
	}

	chunks := make([][]byte, 0, total)
	for i := range total {
		start := i * chunkSize
		end := min(start+chunkSize, len(plaintext))
		sealed := aead.Seal(nil, chunkNonce(prefix, uint32(i)), plaintext[start:end], chunkAAD(aad.BlobID, i, total))
		chunks = append(chunks, sealed)
	}

	manifest := BlobManifest{
		BlobID:      aad.BlobID,
		NoncePrefix: prefix,
		TotalSize:   int64(len(plaintext)),
		ChunkSize:   chunkSize,
		TotalChunks: total,
		Schema:      blobSchemaVersion,
	}
	sealedManifest, err := sealManifest(aead, aad, manifest)
	if err != nil {
		return SealedBlob{}, err
	}

	wrapped, err := kp.Wrap(ctx, aad.Mode, dek)
	if err != nil {
		return SealedBlob{}, err
	}
	return SealedBlob{Manifest: sealedManifest, NoncePrefix: prefix, Chunks: chunks, DEK: wrapped}, nil
}

// OpenBlob verifies a sealed blob and returns its reassembled plaintext. It
// unwraps the data key, opens and checks the manifest, then opens every chunk in
// order. Truncation, a missing, duplicated, reordered, or cross-blob chunk, or
// any tamper fails here. The returned bytes are the plaintext; the caller owns
// them and must not leak them.
func OpenBlob(ctx context.Context, kp KeyProvider, aad BlobAAD, sb SealedBlob) ([]byte, error) {
	dek, err := kp.Unwrap(ctx, sb.DEK)
	if err != nil {
		return nil, err
	}
	defer zero(dek)
	aead, err := newGCM(dek)
	if err != nil {
		return nil, err
	}

	manifest, err := openManifest(aead, aad, sb.NoncePrefix, sb.Manifest)
	if err != nil {
		return nil, err
	}
	if manifest.TotalChunks != len(sb.Chunks) {
		return nil, fmt.Errorf("protectedstore: blob has %d chunks, manifest says %d", len(sb.Chunks), manifest.TotalChunks)
	}

	out := make([]byte, 0, manifest.TotalSize)
	for i, chunk := range sb.Chunks {
		plain, err := aead.Open(nil, chunkNonce(manifest.NoncePrefix, uint32(i)), chunk, chunkAAD(manifest.BlobID, i, manifest.TotalChunks))
		if err != nil {
			return nil, fmt.Errorf("protectedstore: open blob chunk %d: %w", i, err)
		}
		out = append(out, plain...)
	}
	if int64(len(out)) != manifest.TotalSize {
		return nil, fmt.Errorf("protectedstore: blob opened to %d bytes, manifest says %d", len(out), manifest.TotalSize)
	}
	return out, nil
}

// sealManifest seals the manifest under the reserved manifest nonce with the full
// blob identity as AAD, so a manifest cannot be lifted onto another blob.
func sealManifest(aead cipher.AEAD, aad BlobAAD, m BlobManifest) ([]byte, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("protectedstore: marshal blob manifest: %w", err)
	}
	return aead.Seal(nil, chunkNonce(m.NoncePrefix, manifestNonceIdx), raw, aad.manifestAAD()), nil
}

// openManifest opens the manifest with the clear nonce prefix, then verifies its
// authenticated fields agree with the identity and the clear prefix. Opening
// under aad.manifestAAD already binds org, mode, subject, blob id, and kind; the
// extra checks catch a manifest whose own body disagrees with how it was framed.
func openManifest(aead cipher.AEAD, aad BlobAAD, clearPrefix, sealed []byte) (BlobManifest, error) {
	if len(clearPrefix) != noncePrefixBytes {
		return BlobManifest{}, fmt.Errorf("protectedstore: blob nonce prefix must be %d bytes", noncePrefixBytes)
	}
	raw, err := aead.Open(nil, chunkNonce(clearPrefix, manifestNonceIdx), sealed, aad.manifestAAD())
	if err != nil {
		return BlobManifest{}, fmt.Errorf("protectedstore: open blob manifest: %w", err)
	}
	var m BlobManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return BlobManifest{}, fmt.Errorf("protectedstore: unmarshal blob manifest: %w", err)
	}
	if m.Schema != blobSchemaVersion {
		return BlobManifest{}, fmt.Errorf("protectedstore: blob manifest schema %d, want %d", m.Schema, blobSchemaVersion)
	}
	if m.BlobID != aad.BlobID {
		return BlobManifest{}, errors.New("protectedstore: blob manifest id does not match requested blob")
	}
	if !bytes.Equal(m.NoncePrefix, clearPrefix) {
		return BlobManifest{}, errors.New("protectedstore: blob manifest nonce prefix does not match stored prefix")
	}
	return m, nil
}

// chunkNonce builds the 12-byte GCM nonce for a chunk index: the per-blob random
// prefix followed by the 4-byte big-endian index. The reserved index
// manifestNonceIdx yields the manifest's own nonce.
func chunkNonce(prefix []byte, index uint32) []byte {
	nonce := make([]byte, nonceBytes)
	copy(nonce, prefix)
	binary.BigEndian.PutUint32(nonce[noncePrefixBytes:], index)
	return nonce
}

// chunkAAD binds a chunk to its blob, its position, and the total count, so a
// chunk moved to another index, another blob, or a resized blob fails to open.
// The framing is length-prefixed for the same reason ValueAAD.encode is.
func chunkAAD(blobID string, index, totalChunks int) []byte {
	buf := make([]byte, 0, 4+4+len(blobID)+4+4)
	buf = binary.BigEndian.AppendUint32(buf, blobSchemaVersion)
	buf = binary.BigEndian.AppendUint32(buf, uint32(len(blobID)))
	buf = append(buf, blobID...)
	buf = binary.BigEndian.AppendUint32(buf, uint32(index))
	buf = binary.BigEndian.AppendUint32(buf, uint32(totalChunks))
	return buf
}

// manifestAAD binds the manifest to the full blob identity. The trailing role
// token separates it from any value AAD that shares the same field order.
func (a BlobAAD) manifestAAD() []byte {
	fields := []string{a.Org, a.Mode, a.SubjectID, a.BlobID, string(a.Kind), "blob-manifest"}
	buf := make([]byte, 0, 4+len(fields)*4+64)
	buf = binary.BigEndian.AppendUint32(buf, blobSchemaVersion)
	for _, f := range fields {
		buf = binary.BigEndian.AppendUint32(buf, uint32(len(f)))
		buf = append(buf, f...)
	}
	return buf
}
