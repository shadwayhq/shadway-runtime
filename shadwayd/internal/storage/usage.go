package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ErrUsageConflict means a measurement identity was reused with different
// contents. The first measurement stands; the caller decides whether the
// second was a harmless re-measure or a bug.
var ErrUsageConflict = errors.New("storage: usage identity reused with different contents")

// UsageRecord is an immutable native measurement; it does not imply a charge.
type UsageRecord struct {
	MeasurementID   string // Optional for legacy action counts; required for additional meters.
	OperationID     string
	SchemaVersion   int32
	Meter           string
	Unit            string
	Dimensions      json.RawMessage
	CredentialOwner string
	EvidenceRef     string
	IntervalStart   *time.Time
	CorrectionOf    string
	OrgID           string
	Mode            string
	MandateID       string
	Capability      string
	ActionClass     string
	Units           int64
	At              time.Time
}

// RecordUsage writes a measurement and its live export intent atomically.
// Identical replays are no-ops; changed contents under one identity are errors.
// Legacy action counts retain their operation ID as the measurement identity.
func (s *Store) RecordUsage(ctx context.Context, u UsageRecord) error {
	return recordUsage(ctx, s.q, u)
}

func recordUsage(ctx context.Context, q *sqlcgen.Queries, u UsageRecord) error {
	if u.OperationID == "" || u.At.IsZero() || u.Units < 0 {
		return errors.New("storage: usage requires operation, occurrence time, and nonnegative quantity")
	}
	if u.Meter == "" {
		u.Meter = "action_count"
	}
	if u.Unit == "" {
		u.Unit = "count"
	}
	if u.SchemaVersion == 0 {
		u.SchemaVersion = 1
	}
	if u.CredentialOwner == "" {
		u.CredentialOwner = "shadway"
	}
	if len(u.Dimensions) == 0 {
		u.Dimensions = json.RawMessage(`{}`)
	}
	key, source := u.MeasurementID, u.OperationID
	if key == "" {
		if u.Meter != "action_count" {
			return errors.New("storage: non-action usage requires measurement id")
		}
		key, source = u.OperationID, ""
	}
	if err := q.RecordUsage(ctx, sqlcgen.RecordUsageParams{
		OperationID:       key,
		SourceOperationID: source, SchemaVersion: u.SchemaVersion, Meter: u.Meter, Unit: u.Unit,
		Dimensions: u.Dimensions, CredentialOwner: u.CredentialOwner, EvidenceRef: u.EvidenceRef,
		IntervalStart: u.IntervalStart, CorrectionOf: strPtr(u.CorrectionOf),
		OrgID:       u.OrgID,
		Mode:        u.Mode,
		MandateID:   strPtr(u.MandateID),
		Capability:  u.Capability,
		ActionClass: u.ActionClass,
		Units:       u.Units,
		At:          u.At,
	}); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && strings.Contains(pgErr.Message, "usage reconciliation conflict") {
			err = ErrUsageConflict
		}
		return fmt.Errorf("storage: record usage %s: %w", u.OperationID, err)
	}
	return nil
}

// SumUsageByMandate returns operational action counts only, never mixed units.
func (s *Store) SumUsageByMandate(ctx context.Context, mandateID string) (int64, error) {
	sum, err := s.q.SumUsageByMandate(ctx, &mandateID)
	if err != nil {
		return 0, fmt.Errorf("storage: sum usage %s: %w", mandateID, err)
	}
	return sum, nil
}
