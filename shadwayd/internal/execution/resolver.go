package execution

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Resolver is the credential boundary for managed resources: it turns a grant's
// credential ref into the sealed credential the channel receives for one call. It
// is the only component that opens a managed resource's credential ciphertext at
// execution time, and it never logs or returns the plaintext beyond the outcome.
type Resolver struct {
	store  *storage.Store
	cipher *secrets.Cipher
}

var _ channel.Resolver = (*Resolver)(nil)

// NewResolver binds the resolver to the store and cipher.
func NewResolver(store *storage.Store, cipher *secrets.Cipher) *Resolver {
	return &Resolver{store: store, cipher: cipher}
}

// sealedCredentials is the on-disk shape a provisioner sealed into a resource's
// credential ciphertext. Ref is the provider handle (a packed sender or account);
// Secret is an optional BYO key, empty when the provider's platform key is used.
// shadway.Credentials keeps Secret out of JSON, so the wire shape lives here.
type sealedCredentials struct {
	Ref    string `json:"ref"`
	Secret string `json:"secret,omitempty"`
}

// Resolve implements channel.Resolver. It scopes the lookup to the tenant named
// in the ref and opens the credential under that resource's sealing purpose.
//
// It deliberately does NOT require the resource to be active. Liveness is the
// admission gate's job — a fresh effect is refused there when the entitlement is
// suspended — and this resolver also serves already-authorized replays, including
// finalizing an effect that dispatched just before its entitlement was suspended.
// Requiring active here would strand exactly that recovery. It requires only that
// the resource exists in the tenant and carries a credential; a released resource
// (credential cleared) or an unknown id is a hard error.
func (r *Resolver) Resolve(ctx context.Context, ref string) (shadway.Credentials, error) {
	cr, err := parseCredentialRef(ref)
	if err != nil {
		return shadway.Credentials{}, err
	}
	row, err := r.store.GetManagedResource(ctx, cr.ResourceID, cr.OrgID, cr.Mode)
	if err != nil {
		return shadway.Credentials{}, fmt.Errorf("execution: resolve credential for %s: %w", cr.ResourceID, err)
	}
	if len(row.CredentialsCiphertext) == 0 {
		return shadway.Credentials{}, fmt.Errorf("execution: resource %s carries no credential (status %s)", cr.ResourceID, row.Status)
	}
	plaintext, err := r.cipher.OpenFor(secrets.ManagedResourcePurpose(cr.OrgID, cr.Mode, cr.ResourceID, "credentials"), row.CredentialsCiphertext)
	if err != nil {
		return shadway.Credentials{}, fmt.Errorf("execution: open credential for %s: %w", cr.ResourceID, err)
	}
	var sealed sealedCredentials
	if err := json.Unmarshal(plaintext, &sealed); err != nil {
		return shadway.Credentials{}, fmt.Errorf("execution: decode credential for %s: %w", cr.ResourceID, err)
	}
	return shadway.Credentials{Ref: sealed.Ref, Secret: sealed.Secret}, nil
}
