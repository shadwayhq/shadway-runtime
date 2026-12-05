package storage

import (
	"bytes"
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

var ErrProviderReceiptConflict = errors.New("storage: provider receipt identity conflict")

type ProviderReceipt struct {
	OrgID      string
	Mode       string
	Ciphertext []byte
	Fresh      bool
}

// ClaimResearchReceipt permits only the first physical metered read. An existing
// claim without a result is uncertainty, never permission to repeat the request.
func (s *Store) ClaimResearchReceipt(ctx context.Context, operationID, action string, hash []byte) (ProviderReceipt, error) {
	if operationID == "" || len(hash) != 32 || (action != "research.search" && action != "research.deep_search" && action != "research.find" && action != "research.read") {
		return ProviderReceipt{}, ErrProviderReceiptConflict
	}
	var result ProviderReceipt
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.LockEffectProviderReceipt(ctx, operationID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if row.Action != action {
			return ErrProviderReceiptConflict
		}
		result = ProviderReceipt{OrgID: row.OrgID, Mode: row.Mode, Ciphertext: append([]byte(nil), row.ProviderResultCipher...)}
		if len(row.ProviderRequestHash) > 0 {
			if !bytes.Equal(row.ProviderRequestHash, hash) {
				return ErrProviderReceiptConflict
			}
			return nil
		}
		if row.State != IntentClaimed && row.State != IntentExecuted {
			return nil
		}
		if err := q.ClaimEffectProviderReceipt(ctx, sqlcgen.ClaimEffectProviderReceiptParams{OperationID: operationID, ProviderRequestHash: hash}); err != nil {
			return err
		}
		result.Fresh = true
		return nil
	})
	if err != nil {
		return ProviderReceipt{}, err
	}
	return result, nil
}

func (s *Store) CompleteResearchReceipt(ctx context.Context, operationID string, hash, ciphertext []byte) error {
	if len(hash) != 32 || len(ciphertext) <= 28 {
		return ErrProviderReceiptConflict
	}
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.LockEffectProviderReceipt(ctx, operationID)
		if err != nil {
			return err
		}
		if !bytes.Equal(row.ProviderRequestHash, hash) {
			return ErrProviderReceiptConflict
		}
		if len(row.ProviderResultCipher) > 0 {
			if !bytes.Equal(row.ProviderResultCipher, ciphertext) {
				return ErrProviderReceiptConflict
			}
			return nil
		}
		n, err := q.CompleteEffectProviderReceipt(ctx, sqlcgen.CompleteEffectProviderReceiptParams{OperationID: operationID, ProviderRequestHash: hash, ProviderResultCipher: ciphertext})
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrProviderReceiptConflict
		}
		return nil
	})
}
