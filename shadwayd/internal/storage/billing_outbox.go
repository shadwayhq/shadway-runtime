package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ErrBillingLeaseLost means a stale worker must not change delivery state.
var ErrBillingLeaseLost = errors.New("storage: billing export lease lost")

// Outbox terminal states.
const (
	BillingExportDelivered = "delivered"
	BillingExportSkipped   = "skipped"
)

// BillingExportBatch is a leased set of live measurements. Every settle call
// must pass the batch's lease token so a worker whose lease expired cannot
// overwrite a newer worker's outcome.
type BillingExportBatch struct {
	LeaseToken string
	Items      []BillingExport
}

// BillingExport is one immutable measurement with its organization's billing
// mapping at lease time. CustomerID and ContractID are empty for organizations
// that are not enrolled.
type BillingExport struct {
	UsageID         string
	OrgID           string
	MandateID       string
	Meter           string
	Unit            string
	Units           int64
	At              time.Time
	Dimensions      map[string]json.RawMessage
	CredentialOwner string
	CorrectionOf    string
	CustomerID      string
	ContractID      string
	UsageStartedAt  *time.Time
}

// LeaseBillingExports leases up to limit pending measurements for one minute.
// Multiple workers scale through SKIP LOCKED without sharing memory.
func (s *Store) LeaseBillingExports(ctx context.Context, limit int32) (BillingExportBatch, error) {
	if limit < 1 || limit > 100 {
		return BillingExportBatch{}, errors.New("storage: billing export batch must be 1..100")
	}
	if err := s.q.QuarantineOldBillingExports(ctx); err != nil {
		return BillingExportBatch{}, fmt.Errorf("storage: quarantine billing exports: %w", err)
	}
	token := ids.New("ble")
	rows, err := s.q.LeaseBillingExports(ctx, sqlcgen.LeaseBillingExportsParams{BatchSize: limit, LeaseToken: &token})
	if err != nil {
		return BillingExportBatch{}, fmt.Errorf("storage: lease billing exports: %w", err)
	}
	batch := BillingExportBatch{LeaseToken: token, Items: make([]BillingExport, 0, len(rows))}
	for _, row := range rows {
		var dimensions map[string]json.RawMessage
		if err := json.Unmarshal(row.Dimensions, &dimensions); err != nil {
			return BillingExportBatch{}, fmt.Errorf("storage: decode usage dimensions %s: %w", row.OperationID, err)
		}
		batch.Items = append(batch.Items, BillingExport{
			UsageID: row.OperationID, OrgID: row.OrgID, MandateID: derefStr(row.MandateID),
			Meter: row.Meter, Unit: row.Unit, Units: row.Units, At: row.At,
			Dimensions: dimensions, CredentialOwner: row.CredentialOwner,
			CorrectionOf: derefStr(row.CorrectionOf), CustomerID: derefStr(row.MetronomeCustomerID),
			ContractID: derefStr(row.ContractID), UsageStartedAt: row.UsageStartedAt,
		})
	}
	return batch, nil
}

// SettleBillingExports moves usageIDs to a terminal state with a short reason.
func (s *Store) SettleBillingExports(ctx context.Context, token, state, reason string, usageIDs []string) error {
	if len(usageIDs) == 0 {
		return nil
	}
	n, err := s.q.SettleBillingExports(ctx, sqlcgen.SettleBillingExportsParams{
		State: state, Reason: reason, UsageIds: usageIDs, LeaseToken: &token,
	})
	if err != nil {
		return fmt.Errorf("storage: settle billing exports: %w", err)
	}
	if n != int64(len(usageIDs)) {
		return ErrBillingLeaseLost
	}
	return nil
}

// RetryBillingExports releases usageIDs for another attempt with exponential
// backoff capped at one hour. reason must be a sanitized code, never a
// provider response body.
func (s *Store) RetryBillingExports(ctx context.Context, token, reason string, usageIDs []string) error {
	if len(usageIDs) == 0 {
		return nil
	}
	n, err := s.q.RetryBillingExports(ctx, sqlcgen.RetryBillingExportsParams{
		Reason: reason, UsageIds: usageIDs, LeaseToken: &token,
	})
	if err != nil {
		return fmt.Errorf("storage: retry billing exports: %w", err)
	}
	if n != int64(len(usageIDs)) {
		return ErrBillingLeaseLost
	}
	return nil
}

// MarkBillingUsageExported tells the sync worker these organizations have new
// rated usage, so their balance is re-read within minutes.
func (s *Store) MarkBillingUsageExported(ctx context.Context, orgIDs []string) error {
	if len(orgIDs) == 0 {
		return nil
	}
	return s.q.MarkBillingUsageExported(ctx, orgIDs)
}
