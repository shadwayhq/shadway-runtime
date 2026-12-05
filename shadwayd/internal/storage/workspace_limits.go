package storage

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Guard reasons a spend-bearing effect is denied with when it cannot reserve.
// They are distinct so the ledger and the operator can tell a task that used up
// its own authority from a workspace that used up its month.
const (
	SpendDeniedMandate   = "insufficient_authority"
	SpendDeniedWorkspace = "workspace_monthly_limit"
)

// WorkspaceLimits is a workspace's stored default limits. A nil number means no
// limit of that kind. Money is in minor units of Currency.
type WorkspaceLimits struct {
	Currency            string
	TaskSpendMaximum    *int64
	MonthlySpendMaximum *int64
	TaskActionMaximum   *int32
	UpdatedAt           time.Time
}

var currencyPattern = regexp.MustCompile(`^[a-z]{3}$`)

// WorkspaceLimits returns the organization's stored limits, or ErrNotFound when
// it never saved any.
func (s *Store) WorkspaceLimits(ctx context.Context, orgID string) (WorkspaceLimits, error) {
	row, err := s.q.GetWorkspaceLimits(ctx, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return WorkspaceLimits{}, ErrNotFound
	}
	if err != nil {
		return WorkspaceLimits{}, err
	}
	// Both rows select the same columns, so one converter serves both.
	return row2limits(sqlcgen.PutWorkspaceLimitsRow(row)), nil
}

// PutWorkspaceLimits replaces the organization's limits. The caller validates
// them; the table re-checks the orderings so a bad write cannot land.
func (s *Store) PutWorkspaceLimits(ctx context.Context, orgID, updatedBy string, l WorkspaceLimits) (WorkspaceLimits, error) {
	row, err := s.q.PutWorkspaceLimits(ctx, sqlcgen.PutWorkspaceLimitsParams{
		OrgID: orgID, Currency: l.Currency, TaskSpendMaximum: l.TaskSpendMaximum,
		MonthlySpendMaximum: l.MonthlySpendMaximum, TaskActionMaximum: l.TaskActionMaximum, UpdatedBy: updatedBy,
	})
	if err != nil {
		return WorkspaceLimits{}, err
	}
	return row2limits(row), nil
}

// OrgMonthSpend is the organization's committed plus reserved mandate spend in
// one mode, month and currency. month is any instant in the month.
func (s *Store) OrgMonthSpend(ctx context.Context, orgID, mode string, month time.Time, currency string) (int64, error) {
	spend, err := s.q.GetOrgMonthSpend(ctx, sqlcgen.GetOrgMonthSpendParams{
		OrgID: orgID, Mode: mode, Month: MonthStart(month), Currency: currency,
	})
	if err != nil {
		return 0, fmt.Errorf("storage: read org month spend %s: %w", orgID, err)
	}
	return spend, nil
}

// MonthStart is midnight UTC on the first day of t's UTC calendar month, the
// key org_month_spend rows use.
func MonthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func row2limits(row sqlcgen.PutWorkspaceLimitsRow) WorkspaceLimits {
	return WorkspaceLimits{
		Currency: row.Currency, TaskSpendMaximum: row.TaskSpendMaximum,
		MonthlySpendMaximum: row.MonthlySpendMaximum, TaskActionMaximum: row.TaskActionMaximum, UpdatedAt: row.UpdatedAt,
	}
}

// orgSpendHold is the org_month_spend row one effect's reservation counts
// under. It is stamped on the effect so a settle after the month turns still
// moves the month the money was reserved in.
type orgSpendHold struct {
	month    time.Time
	currency string
}

// reserveSpend reserves amount against the mandate's cap and then against the
// workspace's monthly limit, under the operation lock the caller holds. A
// refusal returns the guard reason and leaves both counters as they were: a
// workspace refusal hands the mandate reservation straight back in the same
// transaction. A nil hold with no reason means the spend has no currency to
// count the workspace month in (the mandate grants no spend), so only the
// mandate counter moved.
func reserveSpend(ctx context.Context, q *sqlcgen.Queries, cur sqlcgen.Operation, amount int64) (*orgSpendHold, string, error) {
	affected, err := q.ReserveMandateSpend(ctx, sqlcgen.ReserveMandateSpendParams{
		MandateID: *cur.MandateID, Amount: amount, MaxSpend: cur.MaxSpendMinor,
	})
	if err != nil {
		return nil, "", fmt.Errorf("storage: reserve mandate spend %s: %w", cur.ID, err)
	}
	if affected == 0 {
		return nil, SpendDeniedMandate, nil
	}
	hold, ok, err := reserveOrgMonthSpend(ctx, q, cur, amount, time.Now())
	if err != nil {
		return nil, "", err
	}
	if !ok {
		if err := q.ReleaseMandateSpend(ctx, sqlcgen.ReleaseMandateSpendParams{MandateID: *cur.MandateID, Amount: amount}); err != nil {
			return nil, "", fmt.Errorf("storage: return mandate spend %s: %w", cur.ID, err)
		}
		return nil, SpendDeniedWorkspace, nil
	}
	return hold, "", nil
}

// reserveOrgMonthSpend counts amount toward the workspace's month in the
// mandate's spend currency. The limit applies only when the workspace's limit
// currency matches: a limit in usd says nothing about a eur budget, and
// converting at reserve time would make the cap move with exchange rates.
func reserveOrgMonthSpend(ctx context.Context, q *sqlcgen.Queries, cur sqlcgen.Operation, amount int64, now time.Time) (*orgSpendHold, bool, error) {
	currency, err := q.GetMandateSpendCurrency(ctx, *cur.MandateID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, fmt.Errorf("storage: read mandate spend currency %s: %w", cur.ID, err)
	}
	currency = strings.ToLower(currency)
	if !currencyPattern.MatchString(currency) {
		return nil, true, nil
	}
	var maximum *int64
	limits, err := q.GetWorkspaceLimits(ctx, cur.OrgID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return nil, false, fmt.Errorf("storage: read workspace limits %s: %w", cur.OrgID, err)
	case limits.Currency == currency:
		maximum = limits.MonthlySpendMaximum
	}
	month := MonthStart(now)
	affected, err := q.ReserveOrgMonthSpend(ctx, sqlcgen.ReserveOrgMonthSpendParams{
		OrgID: cur.OrgID, Mode: cur.Mode, Month: month, Currency: currency, Amount: amount, Maximum: maximum,
	})
	if err != nil {
		return nil, false, fmt.Errorf("storage: reserve org month spend %s: %w", cur.ID, err)
	}
	if affected == 0 {
		return nil, false, nil
	}
	return &orgSpendHold{month: month, currency: currency}, true, nil
}

// stampSpendHold records the hold on the effect it was reserved for.
func stampSpendHold(ctx context.Context, q *sqlcgen.Queries, eff *sqlcgen.OperationEffect, hold *orgSpendHold) error {
	if hold == nil {
		return nil
	}
	if err := q.StampEffectSpendMonth(ctx, sqlcgen.StampEffectSpendMonthParams{
		OperationID: eff.OperationID, EffectIndex: eff.EffectIndex, SpendMonth: &hold.month, SpendCurrency: &hold.currency,
	}); err != nil {
		return fmt.Errorf("storage: stamp effect spend month %s/%d: %w", eff.OperationID, eff.EffectIndex, err)
	}
	eff.SpendMonth, eff.SpendCurrency = &hold.month, &hold.currency
	return nil
}

// settleOrgMonthSpend commits or releases an effect's workspace reservation in
// the month it was reserved in. An effect with no stamped hold never counted
// toward the workspace, so there is nothing to move.
func settleOrgMonthSpend(ctx context.Context, q *sqlcgen.Queries, cur sqlcgen.Operation, eff sqlcgen.OperationEffect, commit bool) error {
	if eff.SpendMonth == nil || eff.SpendCurrency == nil || eff.AmountMinor <= 0 {
		return nil
	}
	var err error
	if commit {
		err = q.CommitOrgMonthSpend(ctx, sqlcgen.CommitOrgMonthSpendParams{
			OrgID: cur.OrgID, Mode: cur.Mode, Month: *eff.SpendMonth, Currency: *eff.SpendCurrency, Amount: eff.AmountMinor,
		})
	} else {
		err = q.ReleaseOrgMonthSpend(ctx, sqlcgen.ReleaseOrgMonthSpendParams{
			OrgID: cur.OrgID, Mode: cur.Mode, Month: *eff.SpendMonth, Currency: *eff.SpendCurrency, Amount: eff.AmountMinor,
		})
	}
	if err != nil {
		return fmt.Errorf("storage: settle org month spend %s/%d: %w", eff.OperationID, eff.EffectIndex, err)
	}
	return nil
}
