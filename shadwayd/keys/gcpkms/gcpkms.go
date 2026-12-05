// Package gcpkms wraps protected-data keys with a Google Cloud KMS symmetric
// key. It is one implementation of shadwayd's protectedstore.KeyProvider port,
// isolated in its own module so the Cloud KMS SDK and its gRPC and Google API
// dependencies never enter the service module. Following the same discipline as
// the model modules, the vendor SDK stops at this boundary and the composition
// root selects the provider.
package gcpkms

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"

	kms "cloud.google.com/go/kms/apiv1"
	"cloud.google.com/go/kms/apiv1/kmspb"
	gax "github.com/googleapis/gax-go/v2"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedstore"
)

// crc32cTable is the Castagnoli polynomial table Cloud KMS uses for its
// integrity checksums. Sending and verifying a CRC32C on every call catches a
// data key corrupted in transit, which would otherwise silently produce an
// unopenable value.
var crc32cTable = crc32.MakeTable(crc32.Castagnoli)

// kmsClient is the slice of the Cloud KMS client this provider needs. Narrowing
// it to two calls lets a test drive the provider with a fake instead of a real
// KMS connection. The concrete *kms.KeyManagementClient satisfies it.
type kmsClient interface {
	Encrypt(ctx context.Context, req *kmspb.EncryptRequest, opts ...gax.CallOption) (*kmspb.EncryptResponse, error)
	Decrypt(ctx context.Context, req *kmspb.DecryptRequest, opts ...gax.CallOption) (*kmspb.DecryptResponse, error)
	Close() error
}

// KeyProvider wraps data keys with a Cloud KMS symmetric key. The KEK bytes
// never leave KMS: Wrap sends the data key to KMS and stores the returned
// ciphertext, Unwrap sends the ciphertext back. This is the production provider,
// and unlike the local one it protects both live and test data.
type KeyProvider struct {
	keyName string
	client  kmsClient
}

var _ protectedstore.KeyProvider = (*KeyProvider)(nil)

// New connects to Cloud KMS with Application Default Credentials and binds the
// provider to one crypto key. keyName is the full resource name
// (projects/P/locations/L/keyRings/R/cryptoKeys/K). Call Close on shutdown.
func New(ctx context.Context, keyName string) (*KeyProvider, error) {
	if keyName == "" {
		return nil, errors.New("gcpkms: key name is required")
	}
	client, err := kms.NewKeyManagementClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("gcpkms: connect to cloud kms: %w", err)
	}
	return &KeyProvider{keyName: keyName, client: client}, nil
}

// Close releases the KMS client's gRPC connection.
func (p *KeyProvider) Close() error { return p.client.Close() }

// Wrap sends the data key to KMS for encryption under the configured key. mode is
// unused here: the KMS provider protects both live and test data. The returned
// version is the exact crypto key version KMS used, stored so a rewrap can tell
// whether the primary version has since advanced.
func (p *KeyProvider) Wrap(ctx context.Context, _ string, dek []byte) (protectedstore.WrappedDEK, error) {
	aad := wrapAAD(p.keyName)
	resp, err := p.client.Encrypt(ctx, &kmspb.EncryptRequest{
		Name:                              p.keyName,
		Plaintext:                         dek,
		PlaintextCrc32C:                   checksum(dek),
		AdditionalAuthenticatedData:       aad,
		AdditionalAuthenticatedDataCrc32C: checksum(aad),
	})
	if err != nil {
		return protectedstore.WrappedDEK{}, fmt.Errorf("protectedstore: kms encrypt data key: %w", err)
	}
	// KMS reports whether it received our bytes intact; a false means the request
	// was corrupted in transit, so the ciphertext must not be trusted.
	if !resp.GetVerifiedPlaintextCrc32C() || !resp.GetVerifiedAdditionalAuthenticatedDataCrc32C() {
		return protectedstore.WrappedDEK{}, errors.New("protectedstore: kms did not verify the encrypt request checksum")
	}
	if resp.GetCiphertextCrc32C().GetValue() != int64(crc32.Checksum(resp.GetCiphertext(), crc32cTable)) {
		return protectedstore.WrappedDEK{}, errors.New("protectedstore: kms encrypt response failed its checksum")
	}
	return protectedstore.WrappedDEK{
		Provider:   protectedstore.ProviderGCPKMS,
		KEKID:      p.keyName,
		KEKVersion: resp.GetName(),
		Wrapped:    resp.GetCiphertext(),
	}, nil
}

// Unwrap sends the wrapped data key back to KMS for decryption. KMS finds the
// right key version from the ciphertext itself, so the stored version is for
// audit and rewrap decisions, not for the call.
func (p *KeyProvider) Unwrap(ctx context.Context, w protectedstore.WrappedDEK) ([]byte, error) {
	if w.Provider != protectedstore.ProviderGCPKMS {
		return nil, fmt.Errorf("gcpkms: cannot unwrap key from provider %q", w.Provider)
	}
	if w.KEKID == "" {
		return nil, errors.New("gcpkms: wrapped key has no KEK id")
	}
	// Decrypt against the key recorded with the wrapped DEK, not the currently
	// configured primary. This is what permits safe key-name rotation: old rows
	// remain readable while a background rewrap migrates them.
	aad := wrapAAD(w.KEKID)
	resp, err := p.client.Decrypt(ctx, &kmspb.DecryptRequest{
		Name:                              w.KEKID,
		Ciphertext:                        w.Wrapped,
		CiphertextCrc32C:                  checksum(w.Wrapped),
		AdditionalAuthenticatedData:       aad,
		AdditionalAuthenticatedDataCrc32C: checksum(aad),
	})
	if err != nil {
		return nil, fmt.Errorf("protectedstore: kms decrypt data key: %w", err)
	}
	if resp.GetPlaintextCrc32C().GetValue() != int64(crc32.Checksum(resp.GetPlaintext(), crc32cTable)) {
		return nil, errors.New("protectedstore: kms decrypt response failed its checksum")
	}
	return resp.GetPlaintext(), nil
}

// wrapAAD binds a wrapped data key to the configured key name. It is
// reconstructable from provider config alone, so Unwrap rebuilds it exactly. A
// wrapped DEK cannot be decrypted against a differently named key.
func wrapAAD(keyName string) []byte {
	return []byte("protected-dek-wrap:gcpkms:" + keyName)
}

// checksum computes a CRC32C over b in the wrapper type the KMS API expects.
func checksum(b []byte) *wrapperspb.Int64Value {
	return wrapperspb.Int64(int64(crc32.Checksum(b, crc32cTable)))
}
