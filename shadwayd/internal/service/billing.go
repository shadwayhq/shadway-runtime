package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

var (
	ErrBillingPermission      = errors.New("service: verified billing administrator required")
	ErrBillingInput           = errors.New("service: invalid billing request")
	ErrBillingUnavailable     = errors.New("service: billing is not configured")
	ErrPaymentMethodRequired  = errors.New("service: a saved payment method is required")
	ErrPaymentPastDue         = errors.New("service: an invoice is unpaid or a charge is disputed")
	ErrPlanChangeScheduled    = errors.New("service: a plan change is already scheduled")
	ErrPurchasesNotIncluded   = errors.New("service: the current plan does not include prepaid purchases")
	ErrBillingNotEnrolled     = errors.New("service: choose a plan first")
	ErrBillingRequestConflict = errors.New("service: idempotency key reused with a different request")
	ErrPlanChangeExpired      = errors.New("service: the plan change was interrupted and expired")
)

// Top-ups are bounded so a mistyped amount cannot charge a card for an
// unreasonable sum; larger purchases go through sales.
const (
	minTopUpCents = 25_00
	maxTopUpCents = 10_000_00
)

// Plan changes stay pending only for the length of one request; a stuck one
// (a crash mid-request) stops blocking new requests after this long. Top-ups
// stay pending until Stripe collects the invoice, so they block longer.
const (
	planChangeWindow = 10 * time.Minute
	topUpWindow      = 24 * time.Hour
)

// Account statuses.
const (
	BillingNotEnrolled = "not_enrolled"
	BillingActive      = "active"
	BillingExhausted   = "exhausted"
	BillingPastDue     = "past_due"
)

// BillingActor is a verified human with billing-management permission acting
// in live mode. Machine API keys never manage billing.
type BillingActor struct {
	OrgID     string
	UserID    string
	Mode      string
	CanManage bool
}

// BillingStore is the persistence the billing service needs.
type BillingStore interface {
	GetOrganization(context.Context, string) (storage.Organization, error)
	EnsureBillingAccount(context.Context, string) (storage.BillingAccount, error)
	GetBillingAccount(context.Context, string) (storage.BillingAccount, error)
	SetBillingStripeCustomer(context.Context, string, string) error
	SetBillingMetronomeCustomer(context.Context, string, string) error
	BindBillingContract(context.Context, string, string, time.Time) error
	RequestBillingSync(context.Context, string) error
	RequestBillingSyncForCustomer(context.Context, string, string) (string, bool, error)
	ClaimBillingCommand(context.Context, string, string, string, json.RawMessage, time.Duration) (storage.BillingCommand, bool, error)
	GetBillingCommand(context.Context, string, string, string) (storage.BillingCommand, error)
	UpdateBillingCommand(context.Context, string, string, json.RawMessage) error
	GetPlanEntitlement(context.Context, string) (storage.PlanEntitlement, error)
	GetScheduledPlan(context.Context, string) (storage.PlanEntitlement, error)
	PublishPlan(context.Context, string, string, billingplan.Name, time.Time, string) error
	SandboxCreditEligible(context.Context, string, string) (bool, error)
	SetBillingPaymentHold(context.Context, string, bool) (string, bool, error)
}

var _ BillingStore = (*storage.Store)(nil)

// Billing runs the customer-facing billing operations. It orchestrates
// Metronome and Stripe; neither it nor Shadway's database computes money.
type Billing struct {
	store    BillingStore
	ledger   billing.Ledger
	payments billing.Payments
	clock    shadway.Clock
}

// BillingAccountView is the account summary the dashboard shows.
type BillingAccountView struct {
	Status        string
	Plan          billingplan.Name
	BalanceCents  string
	PaymentMethod bool
	PeriodEndsAt  *time.Time
	ScheduledPlan billingplan.Name
	ScheduledAt   *time.Time
	SyncedAt      *time.Time
}

// PlanChangeView is the durable outcome of a plan change request.
type PlanChangeView struct {
	ID          string
	Plan        billing.Plan
	Status      string
	EffectiveAt *time.Time
	Error       string
	CreatedAt   time.Time
}

// TopUpView is the durable state of a prepaid purchase.
type TopUpView struct {
	ID          string
	AmountCents int64
	Status      string
	CreatedAt   time.Time
}

// PaymentSessionView is a Stripe-hosted page. Kind is "setup" when no card is
// saved yet and "manage" otherwise.
type PaymentSessionView struct {
	URL  string
	Kind string
}

type planChangeRequest struct {
	Plan billing.Plan `json:"plan"`
}

type planChangeResult struct {
	Status      string     `json:"status"`
	EffectiveAt *time.Time `json:"effective_at,omitempty"`
	Error       string     `json:"error,omitempty"`
}

type topUpRequest struct {
	AmountCents int64 `json:"amount_cents"`
}

// NewBilling returns the billing service. A nil ledger or payments means
// billing is not configured; every operation then returns
// ErrBillingUnavailable, and organizations keep their pre-billing behavior.
func NewBilling(store BillingStore, ledger billing.Ledger, payments billing.Payments, clock shadway.Clock) (*Billing, error) {
	if store == nil || clock == nil {
		return nil, errors.New("service: billing store and clock required")
	}
	return &Billing{store: store, ledger: ledger, payments: payments, clock: clock}, nil
}

// Configured reports whether both providers are wired.
func (s *Billing) Configured() bool { return s.ledger != nil && s.payments != nil }

// PurchaseReady reports whether an organization can be charged for something
// it is about to buy, like a phone number: a saved card and no unpaid
// invoice or chargeback. The cached state answers when it already shows a
// card; otherwise Stripe is asked directly, because a card saved seconds ago
// in Checkout reaches the cache only on the next sync, and one is requested
// so the dashboard's view catches up. Billing that is not configured returns
// ErrBillingUnavailable, which callers treat as nothing to charge.
func (s *Billing) PurchaseReady(ctx context.Context, orgID string) error {
	if !s.Configured() {
		return ErrBillingUnavailable
	}
	account, err := s.store.GetBillingAccount(ctx, orgID)
	if errors.Is(err, storage.ErrNotFound) {
		return ErrPaymentMethodRequired
	}
	if err != nil {
		return err
	}
	if account.Delinquent || account.PaymentHold {
		return ErrPaymentPastDue
	}
	if account.PaymentMethod {
		return nil
	}
	if account.StripeCustomerID == "" {
		return ErrPaymentMethodRequired
	}
	live, err := s.payments.Account(ctx, account.StripeCustomerID)
	if err != nil {
		return err
	}
	if live.Delinquent {
		return ErrPaymentPastDue
	}
	if !live.PaymentMethod {
		return ErrPaymentMethodRequired
	}
	return s.store.RequestBillingSync(ctx, orgID)
}

// Account returns the cached billing state. It never calls a provider, so the
// dashboard can poll it; the sync worker keeps it fresh.
func (s *Billing) Account(ctx context.Context, actor BillingActor) (BillingAccountView, error) {
	if err := billingActorPermission(actor); err != nil {
		return BillingAccountView{}, err
	}
	view := BillingAccountView{Status: BillingNotEnrolled}
	account, err := s.store.GetBillingAccount(ctx, actor.OrgID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return BillingAccountView{}, err
	}
	if err == nil {
		view.BalanceCents, view.PaymentMethod = account.BalanceCents, account.PaymentMethod
		view.PeriodEndsAt, view.SyncedAt = account.PeriodEndsAt, account.SyncedAt
		if account.Enrolled() {
			view.Status = accountStatus(account)
		}
	}
	plan, err := s.store.GetPlanEntitlement(ctx, actor.OrgID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return BillingAccountView{}, err
	}
	view.Plan = plan.Plan
	scheduled, err := s.store.GetScheduledPlan(ctx, actor.OrgID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return BillingAccountView{}, err
	}
	if err == nil {
		view.ScheduledPlan, view.ScheduledAt = scheduled.Plan, &scheduled.EffectiveAt
	}
	return view, nil
}

func accountStatus(account storage.BillingAccount) string {
	switch {
	case account.Delinquent, account.PaymentHold:
		return BillingPastDue
	case account.UsageBlocked:
		return BillingExhausted
	default:
		return BillingActive
	}
}

// ChangePlan enrolls the organization or moves it to plan. The first plan
// opens the Metronome contract. Upgrades take effect at the next hour
// boundary (Metronome terms are hour-aligned) and their operational limits
// apply at once; downgrades take effect when the paid period ends, so a
// customer keeps what they paid for. Replaying key returns the original
// outcome; a request interrupted mid-way resumes where it stopped.
func (s *Billing) ChangePlan(ctx context.Context, actor BillingActor, key string, plan billing.Plan) (PlanChangeView, error) {
	if err := s.ready(actor); err != nil {
		return PlanChangeView{}, err
	}
	if !plan.Valid() || !validKey(key) {
		return PlanChangeView{}, ErrBillingInput
	}
	request, err := json.Marshal(planChangeRequest{Plan: plan})
	if err != nil {
		return PlanChangeView{}, err
	}
	command, fresh, err := s.store.ClaimBillingCommand(ctx, actor.OrgID, "plan_change", key, request, planChangeWindow)
	if err != nil {
		return PlanChangeView{}, billingStoreError(err)
	}
	// An interrupted change stops blocking other requests after the window, so a
	// newer change may have run since. Resuming this one now could apply a
	// stale plan over it; expire it instead.
	if !fresh && command.State == storage.BillingCommandPending && s.clock.Now().Sub(command.CreatedAt) > planChangeWindow {
		if err := s.finish(ctx, command.ID, storage.BillingCommandFailed, planChangeResult{Status: "failed", Error: "expired"}); err != nil {
			return PlanChangeView{}, err
		}
		return PlanChangeView{}, ErrPlanChangeExpired
	}
	if command.State != storage.BillingCommandPending {
		view, err := planChangeView(command)
		if err != nil {
			return PlanChangeView{}, err
		}
		// A replay answers exactly as the original request did.
		if rejected := planChangeRejection(view.Error); rejected != nil {
			return PlanChangeView{}, rejected
		}
		return view, nil
	}
	result, err := s.applyPlanChange(ctx, actor, command, plan)
	if err != nil {
		var rejected *rejection
		if !errors.As(err, &rejected) {
			// Provider or database failure: leave the command pending so a retry
			// with the same key resumes. Every provider write is idempotent.
			return PlanChangeView{}, err
		}
		result = planChangeResult{Status: "failed", Error: rejected.code}
		if err := s.finish(ctx, command.ID, storage.BillingCommandFailed, result); err != nil {
			return PlanChangeView{}, err
		}
		return PlanChangeView{}, rejected.err
	}
	if err := s.finish(ctx, command.ID, storage.BillingCommandSucceeded, result); err != nil {
		return PlanChangeView{}, err
	}
	command.State, command.Result = storage.BillingCommandSucceeded, mustJSON(result)
	return planChangeView(command)
}

func (s *Billing) applyPlanChange(ctx context.Context, actor BillingActor, command storage.BillingCommand, plan billing.Plan) (planChangeResult, error) {
	account, err := s.ensureCustomers(ctx, actor.OrgID)
	if err != nil {
		return planChangeResult{}, err
	}
	if plan.Paid() {
		payment, err := s.payments.Account(ctx, account.StripeCustomerID)
		if err != nil {
			return planChangeResult{}, err
		}
		if !payment.PaymentMethod {
			return planChangeResult{}, reject("payment_method_required", ErrPaymentMethodRequired)
		}
	}
	now := s.clock.Now().UTC()
	version := "plan_" + command.ID
	if !account.Enrolled() {
		noCredit, err := s.withoutSandboxCredit(ctx, actor, plan)
		if err != nil {
			return planChangeResult{}, err
		}
		start := now.Truncate(time.Hour)
		contractID, err := s.ledger.EnsureContract(ctx, billing.ContractRequest{
			OrgID: actor.OrgID, CustomerID: account.MetronomeCustomerID, Plan: plan, StartingAt: start, NoCredit: noCredit,
		})
		if err != nil {
			return planChangeResult{}, err
		}
		// Publish the plan before binding the contract: binding is what marks the
		// organization enrolled, so a retry after a crash in between takes the
		// enrollment path again instead of editing the new contract.
		if err := s.store.PublishPlan(ctx, actor.OrgID, version, billingplan.Name(plan), command.CreatedAt, actor.UserID); err != nil {
			return planChangeResult{}, err
		}
		// Usage is billed from enrollment, not from the hour-aligned contract
		// start, so nothing consumed before the customer chose a plan is charged.
		if err := s.store.BindBillingContract(ctx, actor.OrgID, contractID, now); err != nil {
			return planChangeResult{}, err
		}
		return planChangeResult{Status: "completed", EffectiveAt: &command.CreatedAt}, nil
	}

	// A scheduled downgrade cannot be layered on or silently undone; the
	// customer waits for it to take effect.
	if _, err := s.store.GetScheduledPlan(ctx, actor.OrgID); err == nil {
		return planChangeResult{}, reject("plan_change_scheduled", ErrPlanChangeScheduled)
	} else if !errors.Is(err, storage.ErrNotFound) {
		return planChangeResult{}, err
	}
	current, err := s.store.GetPlanEntitlement(ctx, actor.OrgID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return planChangeResult{}, err
	}
	if billing.Plan(current.Plan) == plan {
		return planChangeResult{Status: "completed", EffectiveAt: &current.EffectiveAt}, nil
	}
	ledger, err := s.ledger.Account(ctx, account.MetronomeCustomerID, account.ContractID)
	if err != nil {
		return planChangeResult{}, err
	}
	upgrade := billing.Plan(current.Plan).Upgrade(plan)
	// Terms are hour-aligned. An upgrade's terms start at the current hour so
	// its credit is usable at once; ending the old terms at that same instant
	// would give a plan started this hour a zero-length term, so they end at
	// the next hour instead. The overlap is at most an hour of prorated terms.
	at := command.CreatedAt.UTC().Truncate(time.Hour)
	endAt := at.Add(time.Hour)
	if !upgrade {
		at = endAt
		if ledger.PeriodEndsAt != nil && ledger.PeriodEndsAt.After(now) {
			at, endAt = *ledger.PeriodEndsAt, *ledger.PeriodEndsAt
		}
	}
	noCredit, err := s.withoutSandboxCredit(ctx, actor, plan)
	if err != nil {
		return planChangeResult{}, err
	}
	change := billing.PlanChange{Key: command.ID, CustomerID: account.MetronomeCustomerID, ContractID: account.ContractID, Plan: plan, At: at, EndAt: endAt, NoCredit: noCredit}
	if err := s.ledger.ChangePlan(ctx, change); err != nil {
		if errors.Is(err, billing.ErrPlanChangeScheduled) {
			return planChangeResult{}, reject("plan_change_scheduled", ErrPlanChangeScheduled)
		}
		return planChangeResult{}, err
	}
	// Upgraded limits apply immediately: the customer is already paying for
	// the new plan from the next hour.
	effective := at
	if upgrade {
		effective = command.CreatedAt
	}
	if err := s.store.PublishPlan(ctx, actor.OrgID, version, billingplan.Name(plan), effective, actor.UserID); err != nil {
		return planChangeResult{}, err
	}
	if err := s.store.RequestBillingSync(ctx, actor.OrgID); err != nil {
		return planChangeResult{}, err
	}
	status := "completed"
	if effective.After(now) {
		status = "scheduled"
	}
	return planChangeResult{Status: status, EffectiveAt: &effective}, nil
}

// GetPlanChange returns a plan change by ID.
func (s *Billing) GetPlanChange(ctx context.Context, actor BillingActor, id string) (PlanChangeView, error) {
	if err := billingActorPermission(actor); err != nil {
		return PlanChangeView{}, err
	}
	command, err := s.store.GetBillingCommand(ctx, actor.OrgID, "plan_change", id)
	if err != nil {
		return PlanChangeView{}, err
	}
	return planChangeView(command)
}

// TopUp buys prepaid credit on a paid plan. Metronome invoices it through
// Stripe; the credit is spendable, and the top-up "paid", only once Stripe
// collects. Only one top-up can be awaiting payment at a time.
func (s *Billing) TopUp(ctx context.Context, actor BillingActor, key string, amountCents int64) (TopUpView, error) {
	if err := s.ready(actor); err != nil {
		return TopUpView{}, err
	}
	if !validKey(key) || amountCents < minTopUpCents || amountCents > maxTopUpCents {
		return TopUpView{}, ErrBillingInput
	}
	account, err := s.store.GetBillingAccount(ctx, actor.OrgID)
	if errors.Is(err, storage.ErrNotFound) || (err == nil && !account.Enrolled()) {
		return TopUpView{}, ErrBillingNotEnrolled
	}
	if err != nil {
		return TopUpView{}, err
	}
	plan, err := s.store.GetPlanEntitlement(ctx, actor.OrgID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return TopUpView{}, err
	}
	if !plan.Limits.Purchases {
		return TopUpView{}, ErrPurchasesNotIncluded
	}
	request, err := json.Marshal(topUpRequest{AmountCents: amountCents})
	if err != nil {
		return TopUpView{}, err
	}
	command, _, err := s.store.ClaimBillingCommand(ctx, actor.OrgID, "topup", key, request, topUpWindow)
	if err != nil {
		return TopUpView{}, billingStoreError(err)
	}
	if command.State == storage.BillingCommandPending {
		payment, err := s.payments.Account(ctx, account.StripeCustomerID)
		if err != nil {
			return TopUpView{}, err
		}
		if !payment.PaymentMethod {
			if err := s.finish(ctx, command.ID, storage.BillingCommandFailed, map[string]string{"error": "payment_method_required"}); err != nil {
				return TopUpView{}, err
			}
			return TopUpView{}, ErrPaymentMethodRequired
		}
		// Resending a pending top-up is safe: the uniqueness key makes a
		// duplicate edit a no-op at Metronome.
		if err := s.ledger.BuyCredit(ctx, billing.TopUp{
			ID: command.ID, CustomerID: account.MetronomeCustomerID, ContractID: account.ContractID,
			AmountCents: amountCents, At: command.CreatedAt,
		}); err != nil {
			return TopUpView{}, err
		}
	}
	return topUpView(command)
}

// GetTopUp returns a top-up by ID.
func (s *Billing) GetTopUp(ctx context.Context, actor BillingActor, id string) (TopUpView, error) {
	if err := billingActorPermission(actor); err != nil {
		return TopUpView{}, err
	}
	command, err := s.store.GetBillingCommand(ctx, actor.OrgID, "topup", id)
	if err != nil {
		return TopUpView{}, err
	}
	return topUpView(command)
}

// PaymentSession returns a Stripe-hosted page: Checkout to save a first card,
// or the customer portal once one is on file. Creating the session also
// creates the billing customers, so it is the first call a new organization
// makes before choosing a paid plan.
func (s *Billing) PaymentSession(ctx context.Context, actor BillingActor) (PaymentSessionView, error) {
	if err := s.ready(actor); err != nil {
		return PaymentSessionView{}, err
	}
	account, err := s.ensureCustomers(ctx, actor.OrgID)
	if err != nil {
		return PaymentSessionView{}, err
	}
	payment, err := s.payments.Account(ctx, account.StripeCustomerID)
	if err != nil {
		return PaymentSessionView{}, err
	}
	// The customer is about to change payment details; re-read soon after.
	if err := s.store.RequestBillingSync(ctx, actor.OrgID); err != nil {
		return PaymentSessionView{}, err
	}
	if !payment.PaymentMethod {
		url, err := s.payments.SetupURL(ctx, account.StripeCustomerID)
		return PaymentSessionView{URL: url, Kind: "setup"}, err
	}
	url, err := s.payments.PortalURL(ctx, account.StripeCustomerID)
	return PaymentSessionView{URL: url, Kind: "manage"}, err
}

// DashboardURL returns an embeddable Metronome view of the organization's
// invoices, usage or credits.
func (s *Billing) DashboardURL(ctx context.Context, actor BillingActor, view billing.DashboardView) (string, error) {
	if err := s.ready(actor); err != nil {
		return "", err
	}
	switch view {
	case billing.DashboardInvoices, billing.DashboardUsage, billing.DashboardCredits:
	default:
		return "", ErrBillingInput
	}
	account, err := s.store.GetBillingAccount(ctx, actor.OrgID)
	if errors.Is(err, storage.ErrNotFound) || (err == nil && account.MetronomeCustomerID == "") {
		return "", ErrBillingNotEnrolled
	}
	if err != nil {
		return "", err
	}
	return s.ledger.DashboardURL(ctx, account.MetronomeCustomerID, view)
}

// HandleWebhook authenticates a provider notification and acts on it. It
// records top-up payment outcomes and otherwise schedules an account refresh;
// balances are always re-read from the provider, never taken from the event.
func (s *Billing) HandleWebhook(ctx context.Context, provider string, header http.Header, body []byte) error {
	var (
		event billing.Event
		err   error
	)
	switch {
	case provider == "stripe" && s.payments != nil:
		event, err = s.payments.ParseWebhook(header, body)
	case provider == "metronome" && s.ledger != nil:
		event, err = s.ledger.ParseWebhook(header, body)
	default:
		return ErrBillingUnavailable
	}
	if err != nil {
		return err
	}
	if event.TopUpID != "" && event.Payment != "" {
		state := storage.BillingCommandSucceeded
		if event.Payment == billing.PaymentFailed {
			state = storage.BillingCommandFailed
		}
		if err := s.store.UpdateBillingCommand(ctx, event.TopUpID, state, mustJSON(map[string]string{"payment": event.Payment})); err != nil {
			return err
		}
	}
	if provider == "stripe" && event.Hold != "" {
		customer := event.CustomerID
		if customer == "" && event.ChargeID != "" {
			if customer, err = s.payments.ChargeCustomer(ctx, event.ChargeID); err != nil {
				return err
			}
		}
		if customer != "" {
			if _, _, err := s.store.SetBillingPaymentHold(ctx, customer, event.Hold == billing.HoldSet); err != nil {
				return err
			}
		}
		return nil
	}
	if event.CustomerID == "" {
		return nil
	}
	_, _, err = s.store.RequestBillingSyncForCustomer(ctx, provider, event.CustomerID)
	return err
}

// withoutSandboxCredit reports whether plan's promotional credit must be
// withheld: Sandbox credit goes only to the first organization a person puts
// on Sandbox. Operational Sandbox quotas are already shared per person.
func (s *Billing) withoutSandboxCredit(ctx context.Context, actor BillingActor, plan billing.Plan) (bool, error) {
	if plan != billing.PlanSandbox {
		return false, nil
	}
	eligible, err := s.store.SandboxCreditEligible(ctx, actor.OrgID, actor.UserID)
	return !eligible, err
}

// ensureCustomers creates the Stripe customer, then the Metronome customer
// linked to it, persisting each ID before the next call so a retry never
// creates a second customer.
func (s *Billing) ensureCustomers(ctx context.Context, orgID string) (storage.BillingAccount, error) {
	account, err := s.store.EnsureBillingAccount(ctx, orgID)
	if err != nil {
		return storage.BillingAccount{}, err
	}
	if account.StripeCustomerID != "" && account.MetronomeCustomerID != "" {
		return account, nil
	}
	org, err := s.store.GetOrganization(ctx, orgID)
	if err != nil {
		return storage.BillingAccount{}, err
	}
	customer := billing.Customer{OrgID: orgID, Name: org.Name, StripeCustomerID: account.StripeCustomerID}
	if customer.StripeCustomerID == "" {
		id, err := s.payments.EnsureCustomer(ctx, customer)
		if err != nil {
			return storage.BillingAccount{}, err
		}
		if err := s.store.SetBillingStripeCustomer(ctx, orgID, id); err != nil {
			return storage.BillingAccount{}, err
		}
		account.StripeCustomerID, customer.StripeCustomerID = id, id
	}
	if account.MetronomeCustomerID == "" {
		id, err := s.ledger.EnsureCustomer(ctx, customer)
		if err != nil {
			return storage.BillingAccount{}, err
		}
		if err := s.store.SetBillingMetronomeCustomer(ctx, orgID, id); err != nil {
			return storage.BillingAccount{}, err
		}
		account.MetronomeCustomerID = id
	}
	return account, nil
}

func (s *Billing) ready(actor BillingActor) error {
	if err := billingActorPermission(actor); err != nil {
		return err
	}
	if !s.Configured() {
		return ErrBillingUnavailable
	}
	return nil
}

func (s *Billing) finish(ctx context.Context, id, state string, result any) error {
	return s.store.UpdateBillingCommand(ctx, id, state, mustJSON(result))
}

// rejection is a business refusal that is final for its idempotency key, as
// opposed to a transient failure that a retry should resume.
type rejection struct {
	code string
	err  error
}

func (r *rejection) Error() string { return r.err.Error() }
func (r *rejection) Unwrap() error { return r.err }

func reject(code string, err error) error { return &rejection{code: code, err: err} }

func planChangeRejection(code string) error {
	switch code {
	case "payment_method_required":
		return ErrPaymentMethodRequired
	case "plan_change_scheduled":
		return ErrPlanChangeScheduled
	case "expired":
		return ErrPlanChangeExpired
	default:
		return nil
	}
}

func planChangeView(command storage.BillingCommand) (PlanChangeView, error) {
	var request planChangeRequest
	if err := json.Unmarshal(command.Request, &request); err != nil {
		return PlanChangeView{}, fmt.Errorf("service: decode plan change: %w", err)
	}
	view := PlanChangeView{ID: command.ID, Plan: request.Plan, Status: "pending", CreatedAt: command.CreatedAt}
	if len(command.Result) > 0 {
		var result planChangeResult
		if err := json.Unmarshal(command.Result, &result); err != nil {
			return PlanChangeView{}, fmt.Errorf("service: decode plan change result: %w", err)
		}
		view.Status, view.EffectiveAt, view.Error = result.Status, result.EffectiveAt, result.Error
	}
	return view, nil
}

func topUpView(command storage.BillingCommand) (TopUpView, error) {
	var request topUpRequest
	if err := json.Unmarshal(command.Request, &request); err != nil {
		return TopUpView{}, fmt.Errorf("service: decode top-up: %w", err)
	}
	status := "pending"
	switch command.State {
	case storage.BillingCommandSucceeded:
		status = "paid"
	case storage.BillingCommandFailed:
		status = "failed"
	}
	return TopUpView{ID: command.ID, AmountCents: request.AmountCents, Status: status, CreatedAt: command.CreatedAt}, nil
}

func billingStoreError(err error) error {
	switch {
	case errors.Is(err, storage.ErrBillingCommandConflict):
		return ErrBillingRequestConflict
	case errors.Is(err, storage.ErrBillingBusy):
		return storage.ErrBillingBusy
	default:
		return err
	}
}

func billingActorPermission(actor BillingActor) error {
	if actor.OrgID == "" || actor.UserID == "" || !actor.CanManage {
		return ErrBillingPermission
	}
	if actor.Mode != "live" {
		return ErrLiveModeRequired
	}
	return nil
}

func validKey(key string) bool { return len(key) >= 8 && len(key) <= 255 }

// FormatCents renders a USD-cent decimal string as dollars with at least two
// decimal places, exactly.
func FormatCents(cents string) (string, bool) {
	value, ok := new(big.Rat).SetString(cents)
	if !ok {
		return "", false
	}
	return value.Quo(value, big.NewRat(100, 1)).FloatString(2), true
}

func mustJSON(value any) json.RawMessage {
	raw, err := json.Marshal(value)
	if err != nil {
		// Only fixed, locally defined result types reach here.
		return json.RawMessage(`{}`)
	}
	return raw
}
