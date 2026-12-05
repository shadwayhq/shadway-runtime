// Package workspacelimits owns a workspace's default limits: the most any one
// task may spend, the most the workspace's tasks may spend in a calendar
// month, and the most actions a task may take. What asks a person first is
// the workspace's rules, which the runtime reads live (see package rules).
//
// The per-task limits are applied to a task's authority before it is compiled
// and signed, so the signed mandate itself carries them and the runtime needs
// no second policy lookup. The monthly limit is enforced where spend is
// reserved (see storage.reserveSpend), because only there is the workspace's
// running total known under a lock.
package workspacelimits

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// DefaultCurrency is the currency of a workspace that never saved limits.
const DefaultCurrency = "usd"

// ErrPermission refuses a change by anyone but a human billing admin.
var ErrPermission = errors.New("workspace limits: authorized human required")

// InputError is an invalid limits document. Param names the offending field and
// Message is safe to show the admin.
type InputError struct {
	Param   string
	Message string
}

func (e *InputError) Error() string { return "workspace limits: " + e.Param + ": " + e.Message }

// LimitError is a task authority the workspace's limits forbid. Param names the
// authority field and Message names the workspace limit, so the caller knows
// it is a workspace setting rather than a malformed request.
type LimitError struct {
	Param   string
	Message string
}

func (e *LimitError) Error() string { return "workspace limits: " + e.Param + ": " + e.Message }

// Limits is a workspace's default limits. The zero value, with Currency set to
// DefaultCurrency, is the default a workspace has before an admin saves any.
// Money is in minor units of Currency.
type Limits struct {
	Currency            string
	TaskSpendMaximum    *int64
	MonthlySpendMaximum *int64
	TaskActionMaximum   *int
	// UpdatedAt is nil until an admin saves limits.
	UpdatedAt *time.Time
}

// Snapshot is the limits with the workspace's live spend in the current month.
type Snapshot struct {
	Limits Limits
	// MonthSpend is committed plus reserved live-mode spend in Limits.Currency
	// since MonthStartsAt.
	MonthSpend    int64
	MonthStartsAt time.Time
}

// Actor is who is changing the limits.
type Actor struct {
	OrgID     string
	UserID    string
	CanManage bool
}

// Store is the persistence the service reads and writes.
type Store interface {
	WorkspaceLimits(ctx context.Context, orgID string) (storage.WorkspaceLimits, error)
	PutWorkspaceLimits(ctx context.Context, orgID, updatedBy string, l storage.WorkspaceLimits) (storage.WorkspaceLimits, error)
	OrgMonthSpend(ctx context.Context, orgID, mode string, month time.Time, currency string) (int64, error)
}

// Config wires a Service.
type Config struct {
	Store Store
	// Now defaults to time.Now.
	Now func() time.Time
}

// Service reads, changes and applies workspace limits.
type Service struct {
	store Store
	now   func() time.Time
}

var currencyPattern = regexp.MustCompile(`^[a-z]{3}$`)

// New builds the service. The store is required: a limits service that cannot
// read the limits would fail open.
func New(cfg Config) (*Service, error) {
	if cfg.Store == nil {
		return nil, errors.New("workspace limits: store required")
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Service{store: cfg.Store, now: now}, nil
}

// Limits returns the organization's limits, or the defaults when it never saved
// any.
func (s *Service) Limits(ctx context.Context, orgID string) (Limits, error) {
	stored, err := s.store.WorkspaceLimits(ctx, orgID)
	if errors.Is(err, storage.ErrNotFound) {
		return Limits{Currency: DefaultCurrency}, nil
	}
	if err != nil {
		return Limits{}, fmt.Errorf("workspace limits: read: %w", err)
	}
	return fromStorage(stored), nil
}

// Snapshot returns the limits and the current month's live spend.
func (s *Service) Snapshot(ctx context.Context, orgID string) (Snapshot, error) {
	l, err := s.Limits(ctx, orgID)
	if err != nil {
		return Snapshot{}, err
	}
	return s.snapshot(ctx, orgID, l)
}

// Update validates and replaces the organization's limits.
func (s *Service) Update(ctx context.Context, actor Actor, l Limits) (Snapshot, error) {
	if actor.OrgID == "" || actor.UserID == "" || !actor.CanManage {
		return Snapshot{}, ErrPermission
	}
	if err := Validate(l); err != nil {
		return Snapshot{}, err
	}
	stored, err := s.store.PutWorkspaceLimits(ctx, actor.OrgID, actor.UserID, toStorage(l))
	if err != nil {
		return Snapshot{}, fmt.Errorf("workspace limits: write: %w", err)
	}
	return s.snapshot(ctx, actor.OrgID, fromStorage(stored))
}

// ConstrainAuthority applies the organization's limits to a task authority.
// The mandate service calls it before compiling every created, configured or
// amended authority.
func (s *Service) ConstrainAuthority(ctx context.Context, orgID string, a gen.Authority) (gen.Authority, error) {
	l, err := s.Limits(ctx, orgID)
	if err != nil {
		return gen.Authority{}, err
	}
	return l.Constrain(a)
}

func (s *Service) snapshot(ctx context.Context, orgID string, l Limits) (Snapshot, error) {
	month := storage.MonthStart(s.now())
	spend, err := s.store.OrgMonthSpend(ctx, orgID, "live", month, l.Currency)
	if err != nil {
		return Snapshot{}, fmt.Errorf("workspace limits: read month spend: %w", err)
	}
	return Snapshot{Limits: l, MonthSpend: spend, MonthStartsAt: month}, nil
}

// Validate reports the first rule l breaks.
func Validate(l Limits) error {
	if !currencyPattern.MatchString(l.Currency) {
		return &InputError{Param: "currency", Message: "currency must be a lowercase three-letter ISO 4217 code, such as usd."}
	}
	for _, f := range []struct {
		param string
		value *int64
	}{
		{"task_spend_maximum", l.TaskSpendMaximum},
		{"monthly_spend_maximum", l.MonthlySpendMaximum},
	} {
		if f.value != nil && *f.value < 1 {
			return &InputError{Param: f.param, Message: f.param + " must be at least 1, or null for no limit."}
		}
	}
	if l.TaskActionMaximum != nil && (*l.TaskActionMaximum < 1 || *l.TaskActionMaximum > math.MaxInt32) {
		return &InputError{Param: "task_action_maximum", Message: "task_action_maximum must be between 1 and 2147483647, or null for no limit."}
	}
	if l.TaskSpendMaximum != nil && l.MonthlySpendMaximum != nil && *l.TaskSpendMaximum > *l.MonthlySpendMaximum {
		return &InputError{Param: "task_spend_maximum", Message: "task_spend_maximum can't be more than monthly_spend_maximum."}
	}
	return nil
}

// Constrain returns a with the limits applied. It rejects spend the limits
// forbid and tightens everything else, so a caller that never heard of the
// workspace's limits (a thread's Start sets no action cap) still gets a task
// within them. It never modifies a's referenced values.
func (l Limits) Constrain(a gen.Authority) (gen.Authority, error) {
	if a.Spend != nil {
		spend, err := l.constrainSpend(*a.Spend)
		if err != nil {
			return gen.Authority{}, err
		}
		a.Spend = &spend
	}
	if l.TaskActionMaximum != nil && (a.MaximumActions == nil || *a.MaximumActions > *l.TaskActionMaximum) {
		maximum := *l.TaskActionMaximum
		a.MaximumActions = &maximum
	}
	return a, nil
}

// constrainSpend applies the money limits to a task's spend authority. Spend
// in another currency is refused whenever any money limit is set: the limits
// cannot be compared across currencies, and letting it through would let a
// task step around every one of them.
func (l Limits) constrainSpend(spend gen.SpendAuthority) (gen.SpendAuthority, error) {
	if l.TaskSpendMaximum == nil && l.MonthlySpendMaximum == nil {
		return spend, nil
	}
	if strings.ToLower(spend.Maximum.Currency) != l.Currency {
		return gen.SpendAuthority{}, &LimitError{
			Param:   "authority.spend.maximum",
			Message: fmt.Sprintf("The workspace limits spend in %s, so a task can't spend in %s.", strings.ToUpper(l.Currency), strings.ToUpper(spend.Maximum.Currency)),
		}
	}
	if l.TaskSpendMaximum != nil && spend.Maximum.Amount > *l.TaskSpendMaximum {
		return gen.SpendAuthority{}, &LimitError{
			Param:   "authority.spend.maximum",
			Message: fmt.Sprintf("Spend above the workspace limit of %s per task.", FormatMoney(*l.TaskSpendMaximum, l.Currency)),
		}
	}
	return spend, nil
}

// FormatMoney renders minor units for a message: $50.00 for usd, 50.00 EUR
// otherwise. It assumes two minor digits, which holds for every currency a
// workspace spends in today.
func FormatMoney(minor int64, currency string) string {
	sign := ""
	if minor < 0 {
		sign, minor = "-", -minor
	}
	amount := fmt.Sprintf("%d.%02d", minor/100, minor%100)
	if currency == "usd" {
		return sign + "$" + amount
	}
	return sign + amount + " " + strings.ToUpper(currency)
}

func fromStorage(l storage.WorkspaceLimits) Limits {
	updated := l.UpdatedAt
	out := Limits{
		Currency: l.Currency, TaskSpendMaximum: l.TaskSpendMaximum,
		MonthlySpendMaximum: l.MonthlySpendMaximum, UpdatedAt: &updated,
	}
	if l.TaskActionMaximum != nil {
		maximum := int(*l.TaskActionMaximum)
		out.TaskActionMaximum = &maximum
	}
	return out
}

func toStorage(l Limits) storage.WorkspaceLimits {
	out := storage.WorkspaceLimits{
		Currency: l.Currency, TaskSpendMaximum: l.TaskSpendMaximum,
		MonthlySpendMaximum: l.MonthlySpendMaximum,
	}
	if l.TaskActionMaximum != nil {
		// Validate bounds it to int32.
		maximum := int32(*l.TaskActionMaximum)
		out.TaskActionMaximum = &maximum
	}
	return out
}
