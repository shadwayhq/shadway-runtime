package runtimeadapt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ApprovalInputs resolves encrypted one-shot human values at the last possible
// execution boundary and removes them after the provider call returns.
type ApprovalInputs struct {
	store  *storage.Store
	cipher *secrets.Cipher
	clock  shadway.Clock
}

var _ channel.EphemeralInputResolver = (*ApprovalInputs)(nil)

// NewApprovalInputs builds the hosted ephemeral input resolver.
func NewApprovalInputs(
	store *storage.Store,
	cipher *secrets.Cipher,
	clock shadway.Clock,
) *ApprovalInputs {
	return &ApprovalInputs{store: store, cipher: cipher, clock: clock}
}

// ResolveEphemeral authenticates, decrypts, and decodes one input. Tenant scope
// comes from the approval row and is authenticated as AEAD associated data.
func (r *ApprovalInputs) ResolveEphemeral(ctx context.Context, ref string) (map[string]string, error) {
	input, err := r.store.GetApprovalInput(ctx, ref)
	if err != nil {
		return nil, err
	}
	if !r.clock.Now().UTC().Before(input.ExpiresAt) {
		if err := r.store.DeleteApprovalInput(ctx, ref); err != nil {
			return nil, errors.Join(errors.New("runtimeadapt: approval input expired"), err)
		}
		return nil, errors.New("runtimeadapt: approval input expired")
	}
	plaintext, err := r.cipher.OpenFor(
		secrets.ApprovalInputPurpose(input.OrgID, input.Mode, input.ApprovalID),
		input.Ciphertext,
	)
	if err != nil {
		return nil, fmt.Errorf("runtimeadapt: decrypt approval input: %w", err)
	}
	defer clear(plaintext)
	var values map[string]string
	if err := json.Unmarshal(plaintext, &values); err != nil {
		return nil, fmt.Errorf("runtimeadapt: decode approval input: %w", err)
	}
	if values == nil {
		return nil, errors.New("runtimeadapt: approval input is empty")
	}
	return values, nil
}

// DeleteEphemeral removes an input after its provider call has returned.
func (r *ApprovalInputs) DeleteEphemeral(ctx context.Context, ref string) error {
	return r.store.DeleteApprovalInput(ctx, ref)
}
