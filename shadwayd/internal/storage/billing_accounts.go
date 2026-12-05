package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ErrBillingBusy means another mutation of the same kind is still in flight for
// the organization. Plan changes and top-ups are serialized per organization so
// two concurrent requests cannot both edit the provider contract.
var ErrBillingBusy = errors.New("storage: billing change already in progress")

// BillingAccount maps an organization to its Metronome and Stripe customers and
// caches the provider state that gates new live work. The providers remain the
// source of truth; this row is refreshed by the billing sync worker.
type BillingAccount struct {
	OrgID               string
	MetronomeCustomerID string
	StripeCustomerID    string
	ContractID          string
	UsageStartedAt      time.Time
	// BalanceCents is Metronome's net balance in USD cents as an exact decimal,
	// or empty before the first successful sync.
	BalanceCents  string
	Delinquent    bool
	PaymentHold   bool
	PaymentMethod bool
	PeriodEndsAt  *time.Time
	SyncedAt      *time.Time
	SyncError     string
	UsageBlocked  bool
}

// Enrolled reports whether the organization has a Metronome contract and is
// therefore subject to balance gating and usage export.
func (a BillingAccount) Enrolled() bool { return a.ContractID != "" }

// BillingSyncTarget is one account claimed for a provider refresh.
type BillingSyncTarget struct {
	OrgID               string
	MetronomeCustomerID string
	StripeCustomerID    string
	ContractID          string
}

// BillingSnapshot is the provider state a sync writes back.
type BillingSnapshot struct {
	BalanceCents  string
	Delinquent    bool
	PaymentMethod bool
	PeriodEndsAt  *time.Time
}

// BillingCommand is the durable, idempotent record of a human billing mutation.
type BillingCommand struct {
	ID        string
	OrgID     string
	Kind      string
	State     string
	Request   json.RawMessage
	Result    json.RawMessage
	CreatedAt time.Time
}

// Billing command states used by plan changes and top-ups.
const (
	BillingCommandPending   = "pending"
	BillingCommandSucceeded = "succeeded"
	BillingCommandFailed    = "failed"
)

// EnsureBillingAccount returns the organization's billing row, creating an
// empty one on first use. Provider customers are attached separately so each
// external call can be retried on its own.
func (s *Store) EnsureBillingAccount(ctx context.Context, orgID string) (BillingAccount, error) {
	row, err := s.q.EnsureBillingAccount(ctx, orgID)
	if err != nil {
		return BillingAccount{}, fmt.Errorf("storage: ensure billing account: %w", err)
	}
	return billingAccountFromRow(sqlcgen.GetBillingAccountRow(row)), nil
}

// GetBillingAccount returns ErrNotFound for an organization that never used
// billing, which keeps its pre-billing behavior (no gating, no export).
func (s *Store) GetBillingAccount(ctx context.Context, orgID string) (BillingAccount, error) {
	row, err := s.q.GetBillingAccount(ctx, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return BillingAccount{}, ErrNotFound
	}
	if err != nil {
		return BillingAccount{}, fmt.Errorf("storage: get billing account: %w", err)
	}
	return billingAccountFromRow(row), nil
}

// SetBillingStripeCustomer records the Stripe customer once. A second call
// never replaces an existing mapping.
func (s *Store) SetBillingStripeCustomer(ctx context.Context, orgID, customerID string) error {
	return s.q.SetBillingStripeCustomer(ctx, sqlcgen.SetBillingStripeCustomerParams{OrgID: orgID, StripeCustomerID: &customerID})
}

// SetBillingMetronomeCustomer records the Metronome customer once.
func (s *Store) SetBillingMetronomeCustomer(ctx context.Context, orgID, customerID string) error {
	return s.q.SetBillingMetronomeCustomer(ctx, sqlcgen.SetBillingMetronomeCustomerParams{OrgID: orgID, MetronomeCustomerID: &customerID})
}

// BindBillingContract enrolls the organization: from startedAt its live usage
// is exported and its balance gates new work.
func (s *Store) BindBillingContract(ctx context.Context, orgID, contractID string, startedAt time.Time) error {
	return s.q.BindBillingContract(ctx, sqlcgen.BindBillingContractParams{OrgID: orgID, ContractID: &contractID, UsageStartedAt: startedAt})
}

// RequestBillingSync asks the sync worker to refresh the account promptly.
func (s *Store) RequestBillingSync(ctx context.Context, orgID string) error {
	return s.q.RequestBillingSync(ctx, orgID)
}

// RequestBillingSyncForCustomer resolves a provider customer from a webhook to
// its organization and schedules a refresh. found is false for customers
// Shadway does not map, which webhooks acknowledge and ignore.
func (s *Store) RequestBillingSyncForCustomer(ctx context.Context, provider, customerID string) (string, bool, error) {
	var (
		orgID string
		err   error
	)
	switch provider {
	case "stripe":
		orgID, err = s.q.RequestBillingSyncByStripeCustomer(ctx, &customerID)
	case "metronome":
		orgID, err = s.q.RequestBillingSyncByMetronomeCustomer(ctx, &customerID)
	default:
		return "", false, fmt.Errorf("storage: unknown billing provider %q", provider)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("storage: request billing sync: %w", err)
	}
	return orgID, true, nil
}

// ClaimBillingSyncs leases up to limit due accounts for two minutes. Several
// workers can run concurrently; SKIP LOCKED keeps them on disjoint accounts.
func (s *Store) ClaimBillingSyncs(ctx context.Context, limit int32) ([]BillingSyncTarget, error) {
	rows, err := s.q.ClaimDueBillingSyncs(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: claim billing syncs: %w", err)
	}
	out := make([]BillingSyncTarget, 0, len(rows))
	for _, row := range rows {
		out = append(out, BillingSyncTarget{
			OrgID:               row.OrgID,
			MetronomeCustomerID: derefStr(row.MetronomeCustomerID),
			StripeCustomerID:    derefStr(row.StripeCustomerID),
			ContractID:          derefStr(row.ContractID),
		})
	}
	return out, nil
}

// RecordBillingSync stores a successful refresh and releases the lease.
func (s *Store) RecordBillingSync(ctx context.Context, orgID string, snap BillingSnapshot) error {
	return s.q.RecordBillingSync(ctx, sqlcgen.RecordBillingSyncParams{
		OrgID: orgID, BalanceCents: strPtr(snap.BalanceCents), Delinquent: snap.Delinquent,
		PaymentMethod: snap.PaymentMethod, PeriodEndsAt: snap.PeriodEndsAt,
	})
}

// RecordBillingBalance saves the balance and period from snap while keeping the
// last good card and delinquency flags, records code as the sync error, and
// schedules a full retry in a minute. Use it when only Stripe failed.
func (s *Store) RecordBillingBalance(ctx context.Context, orgID string, snap BillingSnapshot, code string) error {
	return s.q.RecordBillingBalance(ctx, sqlcgen.RecordBillingBalanceParams{
		OrgID: orgID, BalanceCents: strPtr(snap.BalanceCents), PeriodEndsAt: snap.PeriodEndsAt, SyncError: code,
	})
}

// BillingPausedMandate identifies a mandate a billing block paused.
type BillingPausedMandate struct {
	ID    string
	OrgID string
	Mode  string
}

// ListBillingResumableMandates returns up to limit mandates that a billing
// block paused and whose organization is no longer blocked.
func (s *Store) ListBillingResumableMandates(ctx context.Context, limit int32) ([]BillingPausedMandate, error) {
	rows, err := s.q.ListBillingResumableMandates(ctx, limit)
	if err != nil {
		return nil, err
	}
	out := make([]BillingPausedMandate, 0, len(rows))
	for _, row := range rows {
		out = append(out, BillingPausedMandate{ID: row.ID, OrgID: row.OrgID, Mode: row.Mode})
	}
	return out, nil
}

// RecordBillingSyncFailure keeps the last good snapshot, records a sanitized
// code and schedules a retry in a minute.
func (s *Store) RecordBillingSyncFailure(ctx context.Context, orgID, code string) error {
	return s.q.RecordBillingSyncFailure(ctx, sqlcgen.RecordBillingSyncFailureParams{OrgID: orgID, SyncError: code})
}

// ListBlockedLiveOperations returns live operations of blocked organizations
// that have not been asked to stop yet.
func (s *Store) ListBlockedLiveOperations(ctx context.Context, limit int32) ([]string, error) {
	return s.q.ListBlockedLiveOperations(ctx, limit)
}

// ClaimBillingCommand records a human billing mutation under its idempotency
// key. A replay of the same key returns the original command with fresh=false;
// the same key with a different request is ErrBillingCommandConflict. When
// another command of the same kind was started within window and is still
// pending, a new key is refused with ErrBillingBusy.
func (s *Store) ClaimBillingCommand(ctx context.Context, orgID, kind, key string, request json.RawMessage, window time.Duration) (BillingCommand, bool, error) {
	var (
		out   BillingCommand
		fresh bool
	)
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.LockBillingAccount(ctx, orgID); err != nil {
			return err
		}
		id := billingCommandID(orgID, kind, key)
		if existing, err := q.GetBillingCommand(ctx, id); err == nil {
			hash, err := billingRequestHash(request)
			if err != nil {
				return err
			}
			if existing.RequestHash != hash {
				return ErrBillingCommandConflict
			}
			out = billingCommandFromRow(existing)
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		busy, err := q.CountRecentPendingBillingCommands(ctx, sqlcgen.CountRecentPendingBillingCommandsParams{
			OrgID: &orgID, Kind: kind, WindowSeconds: int64(window / time.Second),
		})
		if err != nil {
			return err
		}
		if busy > 0 {
			return ErrBillingBusy
		}
		row, inserted, err := claimBillingCommand(ctx, q, orgID, kind, key, request)
		if err != nil {
			return err
		}
		out, fresh = billingCommandFromRow(row), inserted
		return nil
	})
	if err != nil {
		return BillingCommand{}, false, fmt.Errorf("storage: claim billing command: %w", err)
	}
	return out, fresh, nil
}

// GetBillingCommand returns ErrNotFound for another organization's command, so
// IDs never leak across tenants.
func (s *Store) GetBillingCommand(ctx context.Context, orgID, kind, id string) (BillingCommand, error) {
	row, err := s.q.GetBillingCommand(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && (derefStr(row.OrgID) != orgID || row.Kind != kind)) {
		return BillingCommand{}, ErrNotFound
	}
	if err != nil {
		return BillingCommand{}, fmt.Errorf("storage: get billing command: %w", err)
	}
	return billingCommandFromRow(row), nil
}

// UpdateBillingCommand moves a command to state with result. A succeeded
// command is final; a failed one may still succeed if a late payment lands.
func (s *Store) UpdateBillingCommand(ctx context.Context, id, state string, result json.RawMessage) error {
	return s.q.UpdateBillingCommand(ctx, sqlcgen.UpdateBillingCommandParams{ID: id, State: state, Result: result})
}

func billingAccountFromRow(row sqlcgen.GetBillingAccountRow) BillingAccount {
	return BillingAccount{
		OrgID:               row.OrgID,
		MetronomeCustomerID: derefStr(row.MetronomeCustomerID),
		StripeCustomerID:    derefStr(row.StripeCustomerID),
		ContractID:          derefStr(row.ContractID),
		UsageStartedAt:      row.UsageStartedAt,
		BalanceCents:        row.BalanceCents,
		Delinquent:          row.Delinquent,
		PaymentHold:         row.PaymentHold,
		PaymentMethod:       row.PaymentMethod,
		PeriodEndsAt:        row.PeriodEndsAt,
		SyncedAt:            row.SyncedAt,
		SyncError:           row.SyncError,
		UsageBlocked:        row.UsageBlocked,
	}
}

func billingCommandFromRow(row sqlcgen.BillingCommand) BillingCommand {
	return BillingCommand{
		ID: row.ID, OrgID: derefStr(row.OrgID), Kind: row.Kind, State: row.State,
		Request: row.Request, Result: row.Result, CreatedAt: row.CreatedAt,
	}
}

// BillableNumber is one active live phone number of an enrolled organization.
type BillableNumber struct {
	ResourceID     string
	OrgID          string
	CreatedAt      time.Time
	UsageStartedAt time.Time
}

// SetBillingPaymentHold sets or clears the chargeback hold for a Stripe
// customer. found is false for customers Shadway does not map.
func (s *Store) SetBillingPaymentHold(ctx context.Context, stripeCustomerID string, hold bool) (string, bool, error) {
	orgID, err := s.q.SetBillingPaymentHold(ctx, sqlcgen.SetBillingPaymentHoldParams{StripeCustomerID: &stripeCustomerID, PaymentHold: hold})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("storage: set payment hold: %w", err)
	}
	return orgID, true, nil
}

// ListPendingTopUps returns top-ups still awaiting payment after a short grace
// period, oldest first.
func (s *Store) ListPendingTopUps(ctx context.Context, orgID string) ([]string, error) {
	return s.q.ListPendingTopUps(ctx, &orgID)
}

// ListBillableNumbers returns active live phone numbers of enrolled
// organizations, grouped by organization and oldest first.
func (s *Store) ListBillableNumbers(ctx context.Context) ([]BillableNumber, error) {
	rows, err := s.q.ListBillableNumbers(ctx)
	if err != nil {
		return nil, fmt.Errorf("storage: list billable numbers: %w", err)
	}
	out := make([]BillableNumber, 0, len(rows))
	for _, row := range rows {
		out = append(out, BillableNumber{ResourceID: row.ID, OrgID: row.OrgID, CreatedAt: row.CreatedAt, UsageStartedAt: row.UsageStartedAt})
	}
	return out, nil
}

// SandboxCreditEligible reports whether orgID may receive the Sandbox
// promotional credit: only the first organization a verified person puts on
// Sandbox does, so creating more organizations does not mint more free
// credit. The first call for a new person records orgID as that organization.
func (s *Store) SandboxCreditEligible(ctx context.Context, orgID, verifiedOwnerID string) (bool, error) {
	if orgID == "" || verifiedOwnerID == "" {
		return false, errors.New("storage: organization and verified owner required")
	}
	var eligible bool
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		owner := sandboxOwnerHash(verifiedOwnerID)
		if err := q.LockSandboxOwner(ctx, owner); err != nil {
			return err
		}
		anchor, err := sandboxAnchorInTx(ctx, q, owner, orgID)
		if err != nil {
			return err
		}
		eligible = anchor.orgID == "" || anchor.orgID == orgID
		return nil
	})
	return eligible, err
}
