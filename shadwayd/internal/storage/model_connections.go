package storage

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ModelConnection contains encrypted credentials only. Public callers use the
// metadata projection instead; encrypted_key must never enter an API response.
type ModelConnection struct {
	ID           string
	Vendor       string
	EncryptedKey []byte
	Version      int64
	Status       string
}

func (s *Store) ModelConnection(ctx context.Context, orgID, vendor string) (ModelConnection, error) {
	row, err := s.q.GetModelConnection(ctx, sqlcgen.GetModelConnectionParams{OrgID: orgID, Vendor: vendor})
	if errors.Is(err, pgx.ErrNoRows) {
		return ModelConnection{}, ErrNotFound
	}
	if err != nil {
		return ModelConnection{}, err
	}
	return ModelConnection{ID: row.ID, Vendor: row.Vendor, EncryptedKey: row.EncryptedKey, Version: row.Version, Status: row.Status}, nil
}

// PutModelConnection commits an encrypted rotation and its idempotent result in
// one transaction. fingerprint is a keyed digest, never the plaintext key.
func (s *Store) PutModelConnection(ctx context.Context, orgID, vendor string, encrypted, fingerprint []byte, key string) (sqlcgen.PutModelConnectionRow, error) {
	var result sqlcgen.PutModelConnectionRow
	if len(fingerprint) != 32 || len(encrypted) <= 28 {
		return result, errors.New("storage: invalid encrypted model connection")
	}
	payload, err := json.Marshal(struct {
		Vendor      string `json:"vendor"`
		Fingerprint []byte `json:"fingerprint"`
	}{Vendor: vendor, Fingerprint: fingerprint})
	if err != nil {
		return result, err
	}
	err = s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.LockRecipientOrganization(ctx, orgID); err != nil {
			return err
		}
		command, fresh, err := claimBillingCommand(ctx, q, orgID, "model_connection_put", key, payload)
		if err != nil {
			return err
		}
		if !fresh {
			return json.Unmarshal(command.Result, &result)
		}
		result, err = q.PutModelConnection(ctx, sqlcgen.PutModelConnectionParams{ID: ids.New("mcn"), OrgID: orgID, Vendor: vendor, EncryptedKey: encrypted})
		if err != nil {
			return err
		}
		raw, err := json.Marshal(result)
		if err != nil {
			return err
		}
		return q.CompleteModelConnectionCommand(ctx, sqlcgen.CompleteModelConnectionCommandParams{ID: command.ID, Result: raw})
	})
	return result, err
}

func (s *Store) RevokeModelConnection(ctx context.Context, orgID, id, key string) error {
	payload, err := json.Marshal(struct {
		ID string `json:"id"`
	}{ID: id})
	if err != nil {
		return err
	}
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.LockRecipientOrganization(ctx, orgID); err != nil {
			return err
		}
		command, fresh, err := claimBillingCommand(ctx, q, orgID, "model_connection_revoke", key, payload)
		if err != nil {
			return err
		}
		if !fresh {
			return nil
		}
		if _, err := q.RevokeModelConnection(ctx, sqlcgen.RevokeModelConnectionParams{OrgID: orgID, ID: id}); err != nil {
			return err
		}
		return q.CompleteModelConnectionCommand(ctx, sqlcgen.CompleteModelConnectionCommandParams{ID: command.ID, Result: json.RawMessage(`{}`)})
	})
}

func (s *Store) ListModelConnections(ctx context.Context, orgID string) ([]sqlcgen.ListModelConnectionsRow, error) {
	return s.q.ListModelConnections(ctx, orgID)
}

// MarkModelConnectionUsed records a successful call on one key version. It is a
// no-op when the key was rotated or revoked since, or when a use under a minute
// old is already recorded.
func (s *Store) MarkModelConnectionUsed(ctx context.Context, orgID, id string, version int64, at time.Time) error {
	return s.q.MarkModelConnectionUsed(ctx, sqlcgen.MarkModelConnectionUsedParams{OrgID: orgID, ID: id, Version: version, UsedAt: at})
}

// MarkModelConnectionFailed records the vendor refusing one key version. A
// rotation since then wins: the new key has not failed.
func (s *Store) MarkModelConnectionFailed(ctx context.Context, orgID, id string, version int64, at time.Time, message string) error {
	return s.q.MarkModelConnectionFailed(ctx, sqlcgen.MarkModelConnectionFailedParams{OrgID: orgID, ID: id, Version: version, FailedAt: at, Message: message})
}
