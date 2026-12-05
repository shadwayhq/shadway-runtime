package protectedstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"testing"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
)

func blobAAD(id string) BlobAAD {
	return BlobAAD{
		Org:       "org_1",
		Mode:      "test",
		SubjectID: "sub_1",
		BlobID:    id,
		Kind:      protecteddata.KindDocument,
	}
}

// randBytes returns n random bytes for a blob body.
func randBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("read random: %v", err)
	}
	return b
}

func TestSealOpenBlob_RoundTrip(t *testing.T) {
	kp := NewLocalKeyProvider("v1", newTestCipher(t))
	ctx := context.Background()
	cases := []struct {
		name string
		size int
	}{
		{"empty", 0},
		{"partial chunk", 100},
		{"exact one chunk", 256},
		{"many chunks with remainder", 256*5 + 7},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := randBytes(t, tc.size)
			sealed, err := SealBlob(ctx, kp, blobAAD("blob_1"), 256, want)
			if err != nil {
				t.Fatalf("SealBlob: %v", err)
			}
			got, err := OpenBlob(ctx, kp, blobAAD("blob_1"), sealed)
			if err != nil {
				t.Fatalf("OpenBlob: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("OpenBlob returned %d bytes, want %d, equal=false", len(got), len(want))
			}
		})
	}
}

// Dropping the last chunk (truncation) must fail: the manifest's chunk count no
// longer matches what is present.
func TestOpenBlob_TruncationFails(t *testing.T) {
	kp := NewLocalKeyProvider("v1", newTestCipher(t))
	ctx := context.Background()
	sealed, err := SealBlob(ctx, kp, blobAAD("blob_1"), 256, randBytes(t, 256*4))
	if err != nil {
		t.Fatalf("SealBlob: %v", err)
	}
	sealed.Chunks = sealed.Chunks[:len(sealed.Chunks)-1]
	if _, err := OpenBlob(ctx, kp, blobAAD("blob_1"), sealed); err == nil {
		t.Fatal("OpenBlob on truncated blob succeeded, want failure")
	}
}

// Swapping two chunks must fail: each chunk is bound to its index through both
// its nonce and its AAD, so a chunk read at the wrong position does not open.
func TestOpenBlob_ReorderFails(t *testing.T) {
	kp := NewLocalKeyProvider("v1", newTestCipher(t))
	ctx := context.Background()
	sealed, err := SealBlob(ctx, kp, blobAAD("blob_1"), 256, randBytes(t, 256*4))
	if err != nil {
		t.Fatalf("SealBlob: %v", err)
	}
	sealed.Chunks[0], sealed.Chunks[1] = sealed.Chunks[1], sealed.Chunks[0]
	if _, err := OpenBlob(ctx, kp, blobAAD("blob_1"), sealed); err == nil {
		t.Fatal("OpenBlob on reordered chunks succeeded, want failure")
	}
}

// Duplicating a chunk over another position must fail for the same reason as a
// reorder: the duplicate carries the wrong index binding for its new slot.
func TestOpenBlob_DuplicateChunkFails(t *testing.T) {
	kp := NewLocalKeyProvider("v1", newTestCipher(t))
	ctx := context.Background()
	sealed, err := SealBlob(ctx, kp, blobAAD("blob_1"), 256, randBytes(t, 256*4))
	if err != nil {
		t.Fatalf("SealBlob: %v", err)
	}
	sealed.Chunks[2] = sealed.Chunks[0]
	if _, err := OpenBlob(ctx, kp, blobAAD("blob_1"), sealed); err == nil {
		t.Fatal("OpenBlob on duplicated chunk succeeded, want failure")
	}
}

// A chunk lifted from another blob must fail: it was sealed under a different
// data key and a different blob id, so it does not open here.
func TestOpenBlob_CrossBlobSubstitutionFails(t *testing.T) {
	kp := NewLocalKeyProvider("v1", newTestCipher(t))
	ctx := context.Background()
	a, err := SealBlob(ctx, kp, blobAAD("blob_a"), 256, randBytes(t, 256*4))
	if err != nil {
		t.Fatalf("SealBlob a: %v", err)
	}
	b, err := SealBlob(ctx, kp, blobAAD("blob_b"), 256, randBytes(t, 256*4))
	if err != nil {
		t.Fatalf("SealBlob b: %v", err)
	}
	a.Chunks[1] = b.Chunks[1]
	if _, err := OpenBlob(ctx, kp, blobAAD("blob_a"), a); err == nil {
		t.Fatal("OpenBlob on cross-blob chunk succeeded, want failure")
	}
}

// A manifest lifted from another blob must fail: it is bound to the full identity
// and sealed under the other blob's data key.
func TestOpenBlob_SwappedManifestFails(t *testing.T) {
	kp := NewLocalKeyProvider("v1", newTestCipher(t))
	ctx := context.Background()
	a, err := SealBlob(ctx, kp, blobAAD("blob_a"), 256, randBytes(t, 256*4))
	if err != nil {
		t.Fatalf("SealBlob a: %v", err)
	}
	b, err := SealBlob(ctx, kp, blobAAD("blob_b"), 256, randBytes(t, 256*4))
	if err != nil {
		t.Fatalf("SealBlob b: %v", err)
	}
	a.Manifest, a.NoncePrefix = b.Manifest, b.NoncePrefix
	if _, err := OpenBlob(ctx, kp, blobAAD("blob_a"), a); err == nil {
		t.Fatal("OpenBlob with a swapped manifest succeeded, want failure")
	}
}

// Opening under the wrong blob identity must fail even with the right bytes: the
// manifest AAD binds org, mode, subject, blob id, and kind.
func TestOpenBlob_WrongIdentityFails(t *testing.T) {
	kp := NewLocalKeyProvider("v1", newTestCipher(t))
	ctx := context.Background()
	sealed, err := SealBlob(ctx, kp, blobAAD("blob_1"), 256, randBytes(t, 256*4))
	if err != nil {
		t.Fatalf("SealBlob: %v", err)
	}
	wrong := blobAAD("blob_1")
	wrong.SubjectID = "sub_2"
	if _, err := OpenBlob(ctx, kp, wrong, sealed); err == nil {
		t.Fatal("OpenBlob under wrong subject succeeded, want failure")
	}
}
