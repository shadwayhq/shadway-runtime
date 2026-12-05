// Package billing is the port between shadwayd and its commercial providers.
//
// Metronome is the Ledger: it holds each organization's contract, rates usage,
// grants plan credits, sells prepaid top-ups and computes the balance. Stripe is
// Payments: it stores the payment method and collects the invoices Metronome
// sends it. Shadway meters usage, caches the resulting balance to gate new
// work, and never computes money itself.
//
// The vendor SDKs live in the nested modules shadwayd/billing/metronome and
// shadwayd/billing/stripe, so no vendor dependency enters the service module.
package billing

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// Plan is a commercial offering. Its prices and credits live in Metronome;
// its operational limits live in internal/billingplan.
type Plan string

// The self-serve plans. Enterprise contracts are provisioned by hand.
const (
	PlanSandbox   Plan = "sandbox"
	PlanDeveloper Plan = "developer"
	PlanScale     Plan = "scale"
)

// Valid reports whether p is a self-serve plan.
func (p Plan) Valid() bool { return p.rank() > 0 }

// Paid reports whether p carries a subscription charge.
func (p Plan) Paid() bool { return p.rank() > 1 }

// Upgrade reports whether moving from p to next increases the subscription.
// Upgrades take effect at once; downgrades wait for the paid period to end.
func (p Plan) Upgrade(next Plan) bool { return next.rank() > p.rank() }

func (p Plan) rank() int {
	switch p {
	case PlanSandbox:
		return 1
	case PlanDeveloper:
		return 2
	case PlanScale:
		return 3
	default:
		return 0
	}
}

// DashboardView names a Metronome-hosted embeddable view.
type DashboardView string

// Embeddable views Metronome renders for a customer.
const (
	DashboardInvoices DashboardView = "invoices"
	DashboardUsage    DashboardView = "usage"
	DashboardCredits  DashboardView = "credits"
)

// UsageEventType is the Metronome event type of every Shadway usage event.
// Billable metrics select on it and on the "meter" property.
const UsageEventType = "shadway.usage"

// TopUpMetadataKey carries a top-up's ID on the Stripe invoice that collects
// it, so the payment webhook can be matched back to the request.
const TopUpMetadataKey = "shadway_topup_id"

// Payment outcomes of a top-up invoice, from a webhook or a Stripe lookup.
// PaymentPending means Stripe has not settled it either way yet.
const (
	PaymentPaid    = "paid"
	PaymentFailed  = "failed"
	PaymentPending = "pending"
)

// Chargeback hold changes carried by dispute webhooks.
const (
	HoldSet   = "set"
	HoldClear = "clear"
)

var (
	// ErrInvalidSignature means a webhook failed authentication and must be
	// rejected without being processed.
	ErrInvalidSignature = errors.New("billing: invalid webhook signature")
	// ErrPlanChangeScheduled means the contract already has a plan change
	// waiting to take effect; another cannot be layered on top of it.
	ErrPlanChangeScheduled = errors.New("billing: plan change already scheduled")
)

// Customer identifies an organization to a provider. OrgID doubles as the
// idempotency anchor, so retried creation recovers the same customer.
type Customer struct {
	OrgID string
	Name  string
	Email string
	// StripeCustomerID links a Metronome customer to Stripe for collection.
	StripeCustomerID string
}

// ContractRequest opens an organization's single, long-lived contract on Plan.
// Every later plan change and top-up edits this contract, so purchased credit
// survives upgrades and downgrades.
type ContractRequest struct {
	OrgID      string
	CustomerID string
	Plan       Plan
	StartingAt time.Time
	// NoCredit omits the plan's recurring credit. A person's second Sandbox
	// organization gets none, so new organizations do not mint free credit.
	NoCredit bool
}

// PlanChange starts Plan's terms at At and ends the current plan's terms at
// EndAt (At when zero). An upgrade starts the new terms at the current hour so
// its credit is usable at once, and ends the old ones at the next hour: an
// hour-aligned term cannot end before it starts. Key makes the edit
// idempotent at the provider.
type PlanChange struct {
	Key        string
	CustomerID string
	ContractID string
	Plan       Plan
	At         time.Time
	EndAt      time.Time
	// NoCredit omits the new plan's recurring credit; see ContractRequest.
	NoCredit bool
}

// TopUp buys prepaid credit. The credit only becomes spendable once Stripe
// collects the invoice; ID is echoed back on that invoice's webhooks.
type TopUp struct {
	ID          string
	CustomerID  string
	ContractID  string
	AmountCents int64
	At          time.Time
}

// LedgerAccount is the Metronome state that gates new work.
type LedgerAccount struct {
	// BalanceCents is the net USD-cent balance across credits, commits and
	// draft usage, as an exact decimal string.
	BalanceCents string
	// PeriodEndsAt is the end of the current paid subscription period, or nil
	// when no subscription is active (Sandbox).
	PeriodEndsAt *time.Time
	// Scheduled reports a plan change that has not taken effect yet.
	Scheduled bool
}

// PaymentAccount is the Stripe state that gates paid plans.
type PaymentAccount struct {
	PaymentMethod bool
	Delinquent    bool
}

// UsageEvent is one measurement in Metronome's ingest format. TransactionID
// is derived from the immutable usage row so retries deduplicate.
type UsageEvent struct {
	TransactionID string
	CustomerID    string
	EventType     string
	Timestamp     time.Time
	Properties    map[string]any
}

// Event is an authenticated provider webhook reduced to what Shadway acts on.
type Event struct {
	ID         string
	Type       string
	CustomerID string
	// TopUpID and Payment are set for top-up invoice payment events.
	TopUpID string
	Payment string
	// Hold is set for dispute events: HoldSet while a chargeback is open or
	// lost, HoldClear once it is won or was only an inquiry. Disputes name a
	// charge rather than a customer; ChargeID lets the caller resolve it.
	Hold     string
	ChargeID string
}

// Ledger is the rating and contract system (Metronome).
type Ledger interface {
	EnsureCustomer(ctx context.Context, customer Customer) (string, error)
	EnsureContract(ctx context.Context, request ContractRequest) (string, error)
	ChangePlan(ctx context.Context, change PlanChange) error
	BuyCredit(ctx context.Context, topUp TopUp) error
	Account(ctx context.Context, customerID, contractID string) (LedgerAccount, error)
	Ingest(ctx context.Context, events []UsageEvent) error
	DashboardURL(ctx context.Context, customerID string, view DashboardView) (string, error)
	ParseWebhook(header http.Header, body []byte) (Event, error)
}

// Payments is the payment collector (Stripe).
type Payments interface {
	EnsureCustomer(ctx context.Context, customer Customer) (string, error)
	Account(ctx context.Context, customerID string) (PaymentAccount, error)
	SetupURL(ctx context.Context, customerID string) (string, error)
	PortalURL(ctx context.Context, customerID string) (string, error)
	// TopUpStatus looks up the invoice Metronome created for a top-up, for
	// when its payment webhook never arrived.
	TopUpStatus(ctx context.Context, customerID, topUpID string) (string, error)
	// ChargeCustomer resolves the customer a disputed charge belongs to.
	ChargeCustomer(ctx context.Context, chargeID string) (string, error)
	ParseWebhook(header http.Header, body []byte) (Event, error)
}
