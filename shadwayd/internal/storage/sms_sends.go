package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ClaimSMSSend persists dispatch intent before the provider call. Only a newly
// inserted row may dispatch; an unresolved intent requires reconciliation.
func (s *Store) ClaimSMSSend(ctx context.Context, key, org, mode string, hash []byte) (json.RawMessage, bool, error) {
	n, err := s.q.ClaimSMSSend(ctx, sqlcgen.ClaimSMSSendParams{IdempotencyKey: key, OrgID: org, Mode: mode, RequestHash: hash})
	if err != nil {
		return nil, false, err
	}
	if n == 1 {
		return nil, true, nil
	}
	row, err := s.q.GetSMSSend(ctx, key)
	if err != nil {
		return nil, false, err
	}
	if row.OrgID != org || row.Mode != mode || !bytes.Equal(row.RequestHash, hash) {
		return nil, false, errors.New("storage: SMS idempotency conflict")
	}
	if len(row.Result) > 0 {
		return row.Result, false, nil
	}
	return row.Observation, false, nil
}

// ObserveSMSSend preserves a provider-accepted message identity while its
// segment count is unknown. It does not complete the send or make it billable.
func (s *Store) ObserveSMSSend(ctx context.Context, key, org, mode string, observation json.RawMessage) error {
	if len(observation) == 0 || !json.Valid(observation) {
		return errors.New("storage: invalid SMS send observation")
	}
	n, err := s.q.ObserveSMSSend(ctx, sqlcgen.ObserveSMSSendParams{
		IdempotencyKey: key, OrgID: org, Mode: mode, Observation: observation,
	})
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("storage: SMS send observation already recorded or missing")
	}
	return nil
}

func (s *Store) CompleteSMSSend(ctx context.Context, key, org, mode string, result json.RawMessage) error {
	n, err := s.q.CompleteSMSSend(ctx, sqlcgen.CompleteSMSSendParams{IdempotencyKey: key, OrgID: org, Mode: mode, Result: result})
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("storage: SMS send already completed or missing")
	}
	return nil
}

// OwnsSMSMessage never treats knowledge of a provider ID as tenant authority.
func (s *Store) OwnsSMSMessage(ctx context.Context, orgID, mode, messageID string) (bool, error) {
	if orgID == "" || messageID == "" {
		return false, nil
	}
	return s.q.OwnsSMSMessage(ctx, sqlcgen.OwnsSMSMessageParams{OrgID: orgID, Mode: mode, MessageID: messageID})
}
