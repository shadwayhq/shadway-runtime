package storage

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// PhoneCompletion is Retell's final native measurement, attached to the call
// record that proves tenant ownership. Missing fields are reconciled later; a
// callback arrival time must never stand in for a call's actual interval.
type PhoneCompletion struct {
	StartTimestampMillis int64
	EndTimestampMillis   int64
	DurationMillis       int64
	CostCents            *string
}

// RecordPhoneCompletion stores one connected-duration measurement and an
// explicitly unknown provider cost in the same transaction. Replays with the
// same facts are no-ops; changed final facts require an append-only correction.
func (s *Store) RecordPhoneCompletion(ctx context.Context, call PhoneCall, op Operation, completion PhoneCompletion) error {
	if call.OperationID == "" || call.ProviderCallID == "" || call.OrgID == "" ||
		op.ID != call.RootOperationID || op.OrgID != call.OrgID || op.Mode != call.Mode ||
		completion.StartTimestampMillis <= 0 || completion.EndTimestampMillis <= 0 ||
		completion.EndTimestampMillis < completion.StartTimestampMillis || completion.DurationMillis < 0 ||
		completion.DurationMillis > completion.EndTimestampMillis-completion.StartTimestampMillis {
		return errors.New("storage: invalid phone completion")
	}
	start := time.UnixMilli(completion.StartTimestampMillis).UTC()
	end := time.UnixMilli(completion.EndTimestampMillis).UTC()
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if completion.DurationMillis > 0 {
			if err := recordUsage(ctx, q, UsageRecord{
				MeasurementID: "phone:" + call.ProviderCallID + ":connected",
				OperationID:   call.OperationID, OrgID: call.OrgID, Mode: call.Mode,
				MandateID: op.MandateID, Meter: "phone_connected_milliseconds", Unit: "millisecond",
				Units: completion.DurationMillis, At: end, IntervalStart: &start,
				EvidenceRef: "phone://call/" + call.ProviderCallID,
			}); err != nil {
				return fmt.Errorf("storage: phone duration: %w", err)
			}
		}
		baseID := "phone:" + call.ProviderCallID + ":retell"
		base := ProviderCost{
			ComponentID: baseID,
			OperationID: call.OperationID, OrgID: call.OrgID, Mode: call.Mode,
			Provider: "retell", Kind: "phone_call", Currency: "USD", Unknown: true,
			OccurredAt: end,
		}
		if err := recordProviderCost(ctx, q, base); err != nil {
			return fmt.Errorf("storage: phone provider cost: %w", err)
		}
		if completion.CostCents != nil {
			amount, err := centsToUSD(*completion.CostCents)
			if err != nil {
				return fmt.Errorf("storage: phone provider cost: %w", err)
			}
			base.ComponentID = baseID + ":final"
			base.CorrectionOf = baseID
			base.Unknown = false
			base.AmountDecimal = amount
			if err := recordProviderCost(ctx, q, base); err != nil {
				return fmt.Errorf("storage: phone provider cost correction: %w", err)
			}
		}
		return nil
	})
}

// centsToUSD shifts an exact nonnegative decimal by two places. Avoid floats:
// Retell may report fractional cents smaller than a microdollar.
func centsToUSD(cents string) (string, error) {
	if cents == "" || strings.TrimSpace(cents) != cents || strings.HasPrefix(cents, "-") {
		return "", errors.New("invalid Retell cost")
	}
	cents = strings.TrimPrefix(cents, "+")
	parts := strings.Split(cents, ".")
	if len(parts) > 2 || len(parts[0]) == 0 || (len(parts) == 2 && len(parts[1]) == 0) {
		return "", errors.New("invalid Retell cost")
	}
	for _, part := range parts {
		for _, digit := range part {
			if digit < '0' || digit > '9' {
				return "", errors.New("invalid Retell cost")
			}
		}
	}
	digits := strings.Join(parts, "")
	places := 2
	if len(parts) == 2 {
		places += len(parts[1])
	}
	if len(digits) <= places {
		digits = strings.Repeat("0", places-len(digits)+1) + digits
	}
	whole := strings.TrimLeft(digits[:len(digits)-places], "0")
	if whole == "" {
		whole = "0"
	}
	fraction := strings.TrimRight(digits[len(digits)-places:], "0")
	if fraction == "" {
		return whole, nil
	}
	return whole + "." + fraction, nil
}
