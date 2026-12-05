package billingsync

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// RentalStore lists rented phone numbers and records their monthly usage.
type RentalStore interface {
	ListBillableNumbers(context.Context) ([]storage.BillableNumber, error)
	GetPlanEntitlement(context.Context, string) (storage.PlanEntitlement, error)
	RecordUsage(context.Context, storage.UsageRecord) error
}

var _ RentalStore = (*storage.Store)(nil)

// Rentals meters phone numbers beyond the ones a plan includes, one month at
// a time, charged at the start of each month the number is held. A month's
// measurement has a fixed identity, so repeated passes record it once.
type Rentals struct {
	loop
	store RentalStore
	now   func() time.Time
}

// NewRentals returns the rental meter; call Start to run it. Hourly is plenty:
// a month's charge only has to land sometime during that month.
func NewRentals(store RentalStore, log *slog.Logger) *Rentals {
	r := &Rentals{store: store, now: time.Now}
	r.loop = loop{name: "rentals", interval: time.Hour, timeout: 5 * time.Minute, pass: r.MeterOnce, log: log}
	return r
}

// MeterOnce records the current month for every additional number.
func (r *Rentals) MeterOnce(ctx context.Context) (bool, error) {
	numbers, err := r.store.ListBillableNumbers(ctx)
	if err != nil {
		return false, err
	}
	now := r.now().UTC()
	var (
		failures []error
		org      string
		included int64
		held     int64
	)
	for _, number := range numbers {
		if number.OrgID != org {
			org, held = number.OrgID, 0
			plan, err := r.store.GetPlanEntitlement(ctx, org)
			if err != nil && !errors.Is(err, storage.ErrNotFound) {
				failures = append(failures, err)
				continue
			}
			included = plan.Limits.PermanentUSNumbers
		}
		held++
		// The longest-held numbers are the included ones.
		if held <= included {
			continue
		}
		// Only the months the organization has been enrolled count.
		anchor := number.CreatedAt
		if number.UsageStartedAt.After(anchor) {
			anchor = number.UsageStartedAt
		}
		months := billingplan.MonthsElapsed(anchor, now)
		if months == 0 {
			continue
		}
		period := months - 1
		failures = append(failures, r.store.RecordUsage(ctx, storage.UsageRecord{
			MeasurementID: "number:" + number.ResourceID + ":" + strconv.Itoa(period),
			OperationID:   number.ResourceID,
			OrgID:         number.OrgID,
			Mode:          "live",
			Capability:    "phone.number",
			ActionClass:   "rental",
			Meter:         "additional_us_number_periods",
			Unit:          "month",
			Units:         1,
			At:            billingplan.AddMonths(anchor, period),
		}))
	}
	return false, errors.Join(failures...)
}
