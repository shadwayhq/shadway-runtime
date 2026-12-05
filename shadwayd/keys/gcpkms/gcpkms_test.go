package gcpkms

import (
	"bytes"
	"context"
	"hash/crc32"
	"testing"

	"cloud.google.com/go/kms/apiv1/kmspb"
	gax "github.com/googleapis/gax-go/v2"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedstore"
)

// fakeKMS stands in for Cloud KMS. It "encrypts" by prepending a tag so the
// round trip is exercised without a real connection, and it fills in the CRC32C
// fields the provider verifies. version is the crypto key version it reports.
type fakeKMS struct {
	version string
}

const fakeKMSTag = "kms:"

func (f *fakeKMS) Encrypt(_ context.Context, req *kmspb.EncryptRequest, _ ...gax.CallOption) (*kmspb.EncryptResponse, error) {
	ct := append([]byte(fakeKMSTag), req.GetPlaintext()...)
	return &kmspb.EncryptResponse{
		Name:                    f.version,
		Ciphertext:              ct,
		CiphertextCrc32C:        checksum(ct),
		VerifiedPlaintextCrc32C: true,
		VerifiedAdditionalAuthenticatedDataCrc32C: true,
	}, nil
}

func (f *fakeKMS) Decrypt(_ context.Context, req *kmspb.DecryptRequest, _ ...gax.CallOption) (*kmspb.DecryptResponse, error) {
	pt := bytes.TrimPrefix(req.GetCiphertext(), []byte(fakeKMSTag))
	return &kmspb.DecryptResponse{
		Plaintext:       pt,
		PlaintextCrc32C: checksum(pt),
	}, nil
}

func (f *fakeKMS) Close() error { return nil }

func TestGCPKMSProvider_WrapUnwrapRoundTrip(t *testing.T) {
	kp := &KeyProvider{keyName: "projects/p/locations/l/keyRings/r/cryptoKeys/k", client: &fakeKMS{version: "kv1"}}
	ctx := context.Background()
	dek := []byte("0123456789abcdef0123456789abcdef")

	w, err := kp.Wrap(ctx, "live", dek)
	if err != nil {
		t.Fatalf("Wrap: %v", err)
	}
	if w.Provider != protectedstore.ProviderGCPKMS || w.KEKVersion != "kv1" {
		t.Fatalf("wrapped = %+v, want provider gcpkms version kv1", w)
	}
	got, err := kp.Unwrap(ctx, w)
	if err != nil {
		t.Fatalf("Unwrap: %v", err)
	}
	if !bytes.Equal(got, dek) {
		t.Fatalf("Unwrap = %q, want %q", got, dek)
	}
}

// The KMS provider drives the same envelope as the local one, so a value sealed
// through it opens through it. This is what a live deployment relies on.
func TestGCPKMSProvider_SealsValue(t *testing.T) {
	kp := &KeyProvider{keyName: "projects/p/locations/l/keyRings/r/cryptoKeys/k", client: &fakeKMS{version: "kv1"}}
	ctx := context.Background()
	aad := protectedstore.ValueAAD{Org: "org_1", Mode: "live", SubjectID: "sub_1", ValueID: "prv_1", Kind: "ssn"}
	want := []byte("123-45-6789")

	sealed, err := protectedstore.SealValue(ctx, kp, aad, want)
	if err != nil {
		t.Fatalf("SealValue: %v", err)
	}
	got, err := protectedstore.OpenValue(ctx, kp, aad, sealed)
	if err != nil {
		t.Fatalf("OpenValue: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("OpenValue = %q, want %q", got, want)
	}
}

// A corrupted encrypt response must be rejected, not stored as an unopenable
// wrapped key.
func TestGCPKMSProvider_RejectsBadResponseChecksum(t *testing.T) {
	kp := &KeyProvider{keyName: "k", client: badChecksumKMS{}}
	if _, err := kp.Wrap(context.Background(), "test", []byte("dek")); err == nil {
		t.Fatal("Wrap accepted a response with a bad checksum, want failure")
	}
}

// badChecksumKMS returns a ciphertext whose advertised CRC does not match its
// bytes, as a corrupted-in-transit response would.
type badChecksumKMS struct{}

func (badChecksumKMS) Encrypt(_ context.Context, req *kmspb.EncryptRequest, _ ...gax.CallOption) (*kmspb.EncryptResponse, error) {
	return &kmspb.EncryptResponse{
		Name:                    "kv1",
		Ciphertext:              []byte("ciphertext"),
		CiphertextCrc32C:        checksum([]byte("different")),
		VerifiedPlaintextCrc32C: true,
		VerifiedAdditionalAuthenticatedDataCrc32C: true,
	}, nil
}

func (badChecksumKMS) Decrypt(_ context.Context, req *kmspb.DecryptRequest, _ ...gax.CallOption) (*kmspb.DecryptResponse, error) {
	pt := []byte("plaintext")
	return &kmspb.DecryptResponse{Plaintext: pt, PlaintextCrc32C: checksum(pt)}, nil
}

func (badChecksumKMS) Close() error { return nil }

// Guard against an accidental change to the checksum helper: it must match the
// standard Castagnoli CRC32C KMS uses.
func TestChecksum_IsCastagnoli(t *testing.T) {
	got := checksum([]byte("abc")).GetValue()
	want := int64(crc32.Checksum([]byte("abc"), crc32.MakeTable(crc32.Castagnoli)))
	if got != want {
		t.Fatalf("checksum = %d, want %d", got, want)
	}
}
