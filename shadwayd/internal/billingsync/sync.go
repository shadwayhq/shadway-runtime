package billingsync

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// SyncStore is the account cache the syncer refreshes.
type SyncStore interface {
	ClaimBillingSyncs(context.Context, int32) ([]storage.BillingSyncTarget, error)
	RecordBillingSync(context.Context, string, storage.BillingSnapshot) error
	RecordBillingBalance(context.Context, string, storage.BillingSnapshot, string) error
	RecordBillingSyncFailure(context.Context, string, string) error
	ListPendingTopUps(context.Context, string) ([]string, error)
	UpdateBillingCommand(context.Context, string, string, json.RawMessage) error
}

var _ SyncStore = (*storage.Store)(nil)

// Syncer copies each account's balance, paid period, card-on-file and
// delinquency from Metronome and Stripe into billing_accounts. That cached
// row is what gates live work, so admission never waits on a provider call.
type Syncer struct {
	loop
	store    SyncStore
	ledger   billing.Ledger
	payments billing.Payments
	log      *slog.Logger
}

// NewSyncer returns a syncer; call Start to run it.
func NewSyncer(store SyncStore, ledger billing.Ledger, payments billing.Payments, log *slog.Logger) *Syncer {
	s := &Syncer{store: store, ledger: ledger, payments: payments, log: log}
	s.loop = loop{name: "sync", interval: 2 * time.Second, timeout: 90 * time.Second, pass: s.SyncOnce, log: log}
	return s
}

// SyncOnce refreshes up to ten due accounts. A provider failure on one
// account is recorded on that account and does not stop the others; its last
// good snapshot keeps gating until the next successful read.
func (s *Syncer) SyncOnce(ctx context.Context) (bool, error) {
	targets, err := s.store.ClaimBillingSyncs(ctx, 10)
	if err != nil || len(targets) == 0 {
		return false, err
	}
	var failures []error
	for _, target := range targets {
		snapshot, stripeErr, err := s.read(ctx, target)
		// Write the outcome even if the pass deadline expired mid-read, so the
		// lease is released and the retry is scheduled.
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		switch {
		case err != nil:
			s.log.Warn("billing sync failed", "org", target.OrgID, "reason", codeMetronome, "error", err)
			failures = append(failures, s.store.RecordBillingSyncFailure(writeCtx, target.OrgID, codeMetronome))
		case stripeErr != nil:
			s.log.Warn("billing sync kept the balance without Stripe", "org", target.OrgID, "reason", codeStripe, "error", stripeErr)
			failures = append(failures, s.store.RecordBillingBalance(writeCtx, target.OrgID, snapshot, codeStripe))
		default:
			failures = append(failures, s.store.RecordBillingSync(writeCtx, target.OrgID, snapshot))
		}
		cancel()
	}
	return len(targets) == 10, errors.Join(failures...)
}

// Sanitized sync error codes stored on the account.
const (
	codeMetronome = "metronome_unavailable"
	codeStripe    = "stripe_unavailable"
)

// read returns the account's snapshot. Metronome owns the balance, so its
// failure fails the read (err). A Stripe failure does not: it is returned as
// stripeErr alongside a snapshot whose balance is fresh and whose card and
// delinquency flags must not be written, so one flaky provider never freezes
// the other's state.
func (s *Syncer) read(ctx context.Context, target storage.BillingSyncTarget) (snapshot storage.BillingSnapshot, stripeErr, err error) {
	// Settle top-ups first, so a payment whose webhook was lost is reflected
	// in the balance read that follows.
	if target.StripeCustomerID != "" {
		stripeErr = s.settleTopUps(ctx, target)
	}
	ledger, err := s.ledger.Account(ctx, target.MetronomeCustomerID, target.ContractID)
	if err != nil {
		return storage.BillingSnapshot{}, nil, err
	}
	snapshot = storage.BillingSnapshot{BalanceCents: ledger.BalanceCents, PeriodEndsAt: ledger.PeriodEndsAt}
	if target.StripeCustomerID != "" {
		payment, err := s.payments.Account(ctx, target.StripeCustomerID)
		if err != nil {
			return snapshot, errors.Join(stripeErr, err), nil
		}
		snapshot.PaymentMethod, snapshot.Delinquent = payment.PaymentMethod, payment.Delinquent
	}
	return snapshot, stripeErr, nil
}

// settleTopUps resolves top-ups still pending after their grace period from
// the Stripe invoice itself, for when the payment webhook never arrived. One
// top-up Stripe cannot answer for does not hold up the others.
func (s *Syncer) settleTopUps(ctx context.Context, target storage.BillingSyncTarget) error {
	pending, err := s.store.ListPendingTopUps(ctx, target.OrgID)
	if err != nil {
		return err
	}
	var failures []error
	for _, id := range pending {
		status, err := s.payments.TopUpStatus(ctx, target.StripeCustomerID, id)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		state := ""
		switch status {
		case billing.PaymentPaid:
			state = storage.BillingCommandSucceeded
		case billing.PaymentFailed:
			state = storage.BillingCommandFailed
		default:
			continue
		}
		result, err := json.Marshal(map[string]string{"payment": status})
		if err != nil {
			return err
		}
		if err := s.store.UpdateBillingCommand(ctx, id, state, result); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// StopStore finds live operations that belong to blocked organizations.
type StopStore interface {
	ListBlockedLiveOperations(context.Context, int32) ([]string, error)
}

var _ StopStore = (*storage.Store)(nil)

// OperationCanceler requests a durable stop through the operation service,
// which owns provider teardown (hanging up calls, closing browser sessions).
type OperationCanceler interface {
	Cancel(context.Context, string) (storage.Operation, error)
}

// StopSweep cancels in-flight live operations once an organization's balance
// is exhausted or its payment has failed. Planning is already paused at the
// next wake by the controller; this reaches operations whose parent task is
// waiting and would otherwise keep a phone call or browser session running.
type StopSweep struct {
	loop
	store      StopStore
	operations OperationCanceler
}

// NewStopSweep returns a sweep; call Start to run it.
func NewStopSweep(store StopStore, operations OperationCanceler, log *slog.Logger) *StopSweep {
	s := &StopSweep{store: store, operations: operations}
	s.loop = loop{name: "stop", interval: 5 * time.Second, timeout: 30 * time.Second, pass: s.SweepOnce, log: log}
	return s
}

// SweepOnce requests cancellation for up to 100 operations.
func (s *StopSweep) SweepOnce(ctx context.Context) (bool, error) {
	ids, err := s.store.ListBlockedLiveOperations(ctx, 100)
	if err != nil {
		return false, err
	}
	var failures []error
	for _, id := range ids {
		if _, err := s.operations.Cancel(ctx, id); err != nil && !errors.Is(err, storage.ErrNotFound) {
			failures = append(failures, err)
		}
	}
	return len(ids) == 100 && len(failures) == 0, errors.Join(failures...)
}
