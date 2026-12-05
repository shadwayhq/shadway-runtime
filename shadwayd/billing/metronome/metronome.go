// Package metronome implements billing.Ledger over the official Metronome SDK.
//
// Each organization gets one Metronome customer (ingest alias = organization
// ID) and one perpetual contract. Plans are terms on that contract: a monthly
// subscription charged in advance plus a recurring credit that follows it.
// Changing plan is a single contract edit that ends the old terms and starts
// the new ones, so prepaid top-ups (commits on the same contract) carry over.
package metronome

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	sdk "github.com/Metronome-Industries/metronome-go/v3"
	"github.com/Metronome-Industries/metronome-go/v3/option"
	"github.com/Metronome-Industries/metronome-go/v3/packages/param"
	"github.com/Metronome-Industries/metronome-go/v3/shared"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing"
)

// usdCents is Metronome's built-in USD (cents) credit type. It is the same ID
// in every Metronome account.
const usdCents = "2714e483-4ff1-48e4-9e25-ac732e8f24f2"

// UsageProductTag marks the usage products that plan credits and purchased
// top-ups may pay for. Without the restriction, credit would also pay the
// plan's own subscription charge.
const UsageProductTag = "shadway-usage"

// Credits are consumed before purchased top-ups: Metronome draws down the
// lowest priority number first.
const (
	creditPriority = 1
	topUpPriority  = 10
)

// Purchased credit does not expire while the organization keeps its contract.
// Metronome requires a finite access window; ten years is effectively open.
const topUpLifetime = 10 * 365 * 24 * time.Hour

// PlanTerms are the Metronome terms for one plan. SubscriptionProductID is
// empty for Sandbox, which has a credit but no charge. The subscription price
// itself comes from the rate card.
type PlanTerms struct {
	SubscriptionProductID string `json:"subscription_product_id,omitempty"`
	CreditCents           int64  `json:"credit_cents"`
}

// Config wires the adapter to a Metronome account.
type Config struct {
	Token string
	// WebhookSecrets verify notifications; list the current secret first and a
	// previous one during rotation.
	WebhookSecrets []string
	RateCardID     string
	// CreditProductID is the product plan credits and top-ups are drawn
	// against. It must be applicable to every usage product on the rate card.
	CreditProductID string
	Plans           map[billing.Plan]PlanTerms
	// StripeTax asks Stripe Tax to calculate tax on Metronome invoices and on
	// top-up payments.
	StripeTax bool
	// BaseURL and HTTPClient override the API endpoint, for tests.
	BaseURL    string
	HTTPClient *http.Client
}

// Ledger is the Metronome implementation of billing.Ledger.
type Ledger struct {
	api  sdk.Client
	cfg  Config
	now  func() time.Time
	sigs verifier
}

var _ billing.Ledger = (*Ledger)(nil)

// New validates cfg and returns a Ledger. The SDK retries transient failures
// itself; every write carries a uniqueness key so those retries are safe.
func New(cfg Config) (*Ledger, error) {
	if cfg.Token == "" || cfg.RateCardID == "" || cfg.CreditProductID == "" {
		return nil, errors.New("metronome: token, rate card and credit product are required")
	}
	for _, plan := range []billing.Plan{billing.PlanSandbox, billing.PlanDeveloper, billing.PlanScale} {
		terms, ok := cfg.Plans[plan]
		if !ok {
			return nil, fmt.Errorf("metronome: plan %q is not configured", plan)
		}
		if terms.CreditCents < 0 || plan.Paid() != (terms.SubscriptionProductID != "") {
			return nil, fmt.Errorf("metronome: plan %q terms are invalid", plan)
		}
		// Sandbox has no subscription, so without a credit every Sandbox
		// organization would start with a zero balance and be blocked at once.
		if plan == billing.PlanSandbox && terms.CreditCents == 0 {
			return nil, errors.New("metronome: the sandbox plan needs a positive credit")
		}
	}
	opts := []option.RequestOption{option.WithBearerToken(cfg.Token), option.WithRequestTimeout(20 * time.Second)}
	if cfg.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(cfg.BaseURL))
	}
	if cfg.HTTPClient != nil {
		opts = append(opts, option.WithHTTPClient(cfg.HTTPClient))
	}
	return &Ledger{api: sdk.NewClient(opts...), cfg: cfg, now: time.Now, sigs: verifier{secrets: cfg.WebhookSecrets}}, nil
}

// EnsureCustomer creates the customer with the organization ID as its ingest
// alias and Stripe as its invoice collector. Metronome rejects a duplicate
// alias, so a retry after a lost response recovers the existing customer.
func (l *Ledger) EnsureCustomer(ctx context.Context, customer billing.Customer) (string, error) {
	if existing, err := l.findCustomer(ctx, customer.OrgID); err != nil || existing != "" {
		return existing, err
	}
	provider := sdk.V1CustomerNewParamsCustomerBillingProviderConfiguration{
		BillingProvider: "stripe",
		DeliveryMethod:  "direct_to_billing_provider",
		Configuration: map[string]any{
			"stripe_customer_id":       customer.StripeCustomerID,
			"stripe_collection_method": "charge_automatically",
		},
	}
	if l.cfg.StripeTax {
		provider.TaxProvider = "stripe"
	}
	resp, err := l.api.V1.Customers.New(ctx, sdk.V1CustomerNewParams{
		Name:                                  customerName(customer),
		IngestAliases:                         []string{customer.OrgID},
		CustomerBillingProviderConfigurations: []sdk.V1CustomerNewParamsCustomerBillingProviderConfiguration{provider},
	})
	if isConflict(err) {
		existing, findErr := l.findCustomer(ctx, customer.OrgID)
		if findErr == nil && existing != "" {
			return existing, nil
		}
	}
	if err != nil {
		return "", fmt.Errorf("metronome: create customer: %w", err)
	}
	return resp.Data.ID, nil
}

func (l *Ledger) findCustomer(ctx context.Context, orgID string) (string, error) {
	page, err := l.api.V1.Customers.List(ctx, sdk.V1CustomerListParams{IngestAlias: sdk.String(orgID)})
	if err != nil {
		return "", fmt.Errorf("metronome: find customer: %w", err)
	}
	if len(page.Data) == 0 {
		return "", nil
	}
	return page.Data[0].ID, nil
}

// EnsureContract opens the organization's contract on the requested plan.
// The uniqueness key is per organization, so the contract is created at most
// once; a conflict means an earlier attempt succeeded and is recovered.
func (l *Ledger) EnsureContract(ctx context.Context, request billing.ContractRequest) (string, error) {
	terms, ok := l.cfg.Plans[request.Plan]
	if !ok {
		return "", fmt.Errorf("metronome: plan %q is not configured", request.Plan)
	}
	start := request.StartingAt.UTC()
	params := sdk.V1ContractNewParams{
		CustomerID:    request.CustomerID,
		StartingAt:    start,
		RateCardID:    sdk.String(l.cfg.RateCardID),
		Name:          sdk.String("Shadway"),
		UniquenessKey: sdk.String("shadway:contract:" + request.OrgID),
		BillingProviderConfiguration: sdk.V1ContractNewParamsBillingProviderConfiguration{
			BillingProvider: "stripe",
			DeliveryMethod:  "direct_to_billing_provider",
		},
	}
	credit := sdk.V1ContractNewParamsRecurringCredit{
		// A credit tied to a subscription takes its quantity from the seats; a
		// standalone one (Sandbox) must state it.
		AccessAmount:          sdk.V1ContractNewParamsRecurringCreditAccessAmount{CreditTypeID: usdCents, UnitPrice: float64(terms.CreditCents), Quantity: standaloneQuantity(request.Plan)},
		CommitDuration:        sdk.V1ContractNewParamsRecurringCreditCommitDuration{Value: 1, Unit: "PERIODS"},
		Priority:              creditPriority,
		ProductID:             l.cfg.CreditProductID,
		StartingAt:            start,
		Name:                  sdk.String(planName(request.Plan) + " credit"),
		RateType:              "LIST_RATE",
		RecurrenceFrequency:   "MONTHLY",
		ApplicableProductTags: []string{UsageProductTag},
	}
	if request.Plan.Paid() {
		params.Subscriptions = []sdk.V1ContractNewParamsSubscription{{
			CollectionSchedule: "ADVANCE",
			Proration:          sdk.V1ContractNewParamsSubscriptionProration{IsProrated: sdk.Bool(true), InvoiceBehavior: "BILL_IMMEDIATELY"},
			SubscriptionRate:   sdk.V1ContractNewParamsSubscriptionSubscriptionRate{BillingFrequency: "MONTHLY", ProductID: terms.SubscriptionProductID},
			InitialQuantity:    sdk.Float(1),
			StartingAt:         sdk.Time(start),
			Name:               sdk.String(planName(request.Plan)),
			TemporaryID:        sdk.String("plan"),
		}}
		// apply_seat_increase_config is required. Plans have one seat, so its
		// value never matters, but it must be true: the SDK omits a false value
		// as the zero value and Metronome then rejects the request.
		credit.SubscriptionConfig = sdk.V1ContractNewParamsRecurringCreditSubscriptionConfig{
			SubscriptionID:          "plan",
			ApplySeatIncreaseConfig: sdk.V1ContractNewParamsRecurringCreditSubscriptionConfigApplySeatIncreaseConfig{IsProrated: true},
		}
	}
	if terms.CreditCents > 0 && !request.NoCredit {
		params.RecurringCredits = []sdk.V1ContractNewParamsRecurringCredit{credit}
	}
	resp, err := l.api.V1.Contracts.New(ctx, params)
	if isConflict(err) {
		if existing, findErr := l.findContract(ctx, request.CustomerID); findErr == nil && existing != "" {
			return existing, nil
		}
	}
	if err != nil {
		return "", fmt.Errorf("metronome: create contract: %w", err)
	}
	return resp.Data.ID, nil
}

func (l *Ledger) findContract(ctx context.Context, customerID string) (string, error) {
	resp, err := l.api.V2.Contracts.List(ctx, sdk.V2ContractListParams{CustomerID: customerID})
	if err != nil {
		return "", fmt.Errorf("metronome: list contracts: %w", err)
	}
	for _, contract := range resp.Data {
		if contract.ArchivedAt.IsZero() {
			return contract.ID, nil
		}
	}
	return "", nil
}

// ChangePlan ends every plan subscription and plan credit active at change.At
// and starts the target plan's terms at the same instant, in one edit. A plan
// term that starts in the future means a change is already scheduled; layering
// a second one would leave overlapping subscriptions, so it is refused.
func (l *Ledger) ChangePlan(ctx context.Context, change billing.PlanChange) error {
	terms, ok := l.cfg.Plans[change.Plan]
	if !ok {
		return fmt.Errorf("metronome: plan %q is not configured", change.Plan)
	}
	contract, err := l.contract(ctx, change.CustomerID, change.ContractID)
	if err != nil {
		return err
	}
	at, endAt := change.At.UTC(), change.At.UTC()
	if !change.EndAt.IsZero() {
		endAt = change.EndAt.UTC()
	}
	edit := sdk.V2ContractEditParams{
		CustomerID:    change.CustomerID,
		ContractID:    change.ContractID,
		UniquenessKey: sdk.String("shadway:plan:" + change.Key),
	}
	// Only a plan change creates the target plan's terms starting exactly at
	// its boundary. Finding them means this change, or a replay of it, already
	// landed; return success so the caller can finish its local bookkeeping.
	if l.applied(contract, change.Plan, at) {
		return nil
	}
	now := l.now()
	for _, sub := range contract.Subscriptions {
		if !l.planProduct(sub.SubscriptionRate.Product.ID) || endedBy(sub.EndingBefore, endAt) {
			continue
		}
		if sub.StartingAt.After(now) {
			return billing.ErrPlanChangeScheduled
		}
		edit.UpdateSubscriptions = append(edit.UpdateSubscriptions, sdk.V2ContractEditParamsUpdateSubscription{
			SubscriptionID: sub.ID, EndingBefore: sdk.Time(endAt),
		})
	}
	for _, credit := range contract.RecurringCredits {
		if credit.Product.ID != l.cfg.CreditProductID || endedBy(credit.EndingBefore, endAt) {
			continue
		}
		if credit.StartingAt.After(now) {
			return billing.ErrPlanChangeScheduled
		}
		edit.UpdateRecurringCredits = append(edit.UpdateRecurringCredits, sdk.V2ContractEditParamsUpdateRecurringCredit{
			RecurringCreditID: credit.ID, EndingBefore: sdk.Time(endAt),
		})
	}
	credit := sdk.V2ContractEditParamsAddRecurringCredit{
		AccessAmount:          sdk.V2ContractEditParamsAddRecurringCreditAccessAmount{CreditTypeID: usdCents, UnitPrice: float64(terms.CreditCents), Quantity: standaloneQuantity(change.Plan)},
		CommitDuration:        sdk.V2ContractEditParamsAddRecurringCreditCommitDuration{Value: 1, Unit: "PERIODS"},
		Priority:              creditPriority,
		ProductID:             l.cfg.CreditProductID,
		StartingAt:            at,
		Name:                  sdk.String(planName(change.Plan) + " credit"),
		RateType:              "LIST_RATE",
		RecurrenceFrequency:   "MONTHLY",
		ApplicableProductTags: []string{UsageProductTag},
	}
	if change.Plan.Paid() {
		edit.AddSubscriptions = []sdk.V2ContractEditParamsAddSubscription{{
			CollectionSchedule: "ADVANCE",
			Proration:          sdk.V2ContractEditParamsAddSubscriptionProration{IsProrated: sdk.Bool(true), InvoiceBehavior: "BILL_IMMEDIATELY"},
			SubscriptionRate:   sdk.V2ContractEditParamsAddSubscriptionSubscriptionRate{BillingFrequency: "MONTHLY", ProductID: terms.SubscriptionProductID},
			InitialQuantity:    sdk.Float(1),
			StartingAt:         sdk.Time(at),
			Name:               sdk.String(planName(change.Plan)),
			TemporaryID:        sdk.String("plan"),
		}}
		credit.SubscriptionConfig = sdk.V2ContractEditParamsAddRecurringCreditSubscriptionConfig{
			SubscriptionID:          "plan",
			ApplySeatIncreaseConfig: sdk.V2ContractEditParamsAddRecurringCreditSubscriptionConfigApplySeatIncreaseConfig{IsProrated: true},
		}
	}
	if terms.CreditCents > 0 && !change.NoCredit {
		edit.AddRecurringCredits = []sdk.V2ContractEditParamsAddRecurringCredit{credit}
	}
	// A creditless Sandbox change leaves nothing to detect once applied: on a
	// replay every old term is already ended and nothing is added.
	if len(edit.UpdateSubscriptions)+len(edit.UpdateRecurringCredits)+len(edit.AddSubscriptions)+len(edit.AddRecurringCredits) == 0 {
		return nil
	}
	_, err = l.api.V2.Contracts.Edit(ctx, edit)
	if err == nil {
		return nil
	}
	if !isConflict(err) {
		return fmt.Errorf("metronome: change plan: %w", err)
	}
	// The uniqueness key belongs to this change alone, so a conflict normally
	// means an earlier attempt landed. Confirm it before the caller records the
	// new plan locally; any other conflict must not look like success.
	contract, err = l.contract(ctx, change.CustomerID, change.ContractID)
	if err != nil {
		return err
	}
	if !l.landed(contract, change) {
		return ErrUnconfirmedEdit
	}
	return nil
}

// ErrUnconfirmedEdit means Metronome refused an edit as a conflict but the
// contract does not show it applied, so the plan change did not happen.
var ErrUnconfirmedEdit = errors.New("metronome: conflicting edit left the plan unchanged")

// landed reports whether change is reflected in the contract: the target
// plan's terms start at the boundary, or, for a Sandbox change without
// credit (which adds nothing), no plan term remains active past it.
func (l *Ledger) landed(contract shared.ContractV2, change billing.PlanChange) bool {
	at := change.At.UTC()
	if !change.NoCredit || change.Plan.Paid() {
		return l.applied(contract, change.Plan, at)
	}
	if !change.EndAt.IsZero() {
		at = change.EndAt.UTC()
	}
	for _, sub := range contract.Subscriptions {
		if l.planProduct(sub.SubscriptionRate.Product.ID) && !endedBy(sub.EndingBefore, at) {
			return false
		}
	}
	for _, credit := range contract.RecurringCredits {
		if credit.Product.ID == l.cfg.CreditProductID && !endedBy(credit.EndingBefore, at) {
			return false
		}
	}
	return true
}

// BuyCredit adds a payment-gated prepaid commit. Metronome invoices it
// through Stripe and releases the balance only once the invoice is paid. The
// top-up ID rides on the Stripe invoice metadata so the payment webhook can
// be matched back to the request.
func (l *Ledger) BuyCredit(ctx context.Context, topUp billing.TopUp) error {
	start := topUp.At.UTC().Truncate(time.Hour)
	gate := sdk.V2ContractEditParamsAddCommitPaymentGateConfig{
		PaymentGateType: "STRIPE",
		StripeConfig: sdk.V2ContractEditParamsAddCommitPaymentGateConfigStripeConfig{
			PaymentType:     "INVOICE",
			InvoiceMetadata: map[string]string{billing.TopUpMetadataKey: topUp.ID},
		},
		TaxType: "NONE",
	}
	if l.cfg.StripeTax {
		gate.TaxType = "STRIPE"
	}
	amount := float64(topUp.AmountCents)
	_, err := l.api.V2.Contracts.Edit(ctx, sdk.V2ContractEditParams{
		CustomerID:    topUp.CustomerID,
		ContractID:    topUp.ContractID,
		UniquenessKey: sdk.String("shadway:topup:" + topUp.ID),
		AddCommits: []sdk.V2ContractEditParamsAddCommit{{
			Type:                  "PREPAID",
			ProductID:             l.cfg.CreditProductID,
			ApplicableProductTags: []string{UsageProductTag},
			Name:                  sdk.String("Prepaid credit"),
			Priority:              sdk.Float(topUpPriority),
			RateType:              "LIST_RATE",
			AccessSchedule: sdk.V2ContractEditParamsAddCommitAccessSchedule{
				CreditTypeID: sdk.String(usdCents),
				ScheduleItems: []sdk.V2ContractEditParamsAddCommitAccessScheduleScheduleItem{{
					Amount: amount, StartingAt: start, EndingBefore: start.Add(topUpLifetime),
				}},
			},
			InvoiceSchedule: sdk.V2ContractEditParamsAddCommitInvoiceSchedule{
				CreditTypeID: sdk.String(usdCents),
				ScheduleItems: []sdk.V2ContractEditParamsAddCommitInvoiceScheduleScheduleItem{{
					Timestamp: start, Amount: sdk.Float(amount),
				}},
			},
			PaymentGateConfig: gate,
		}},
	})
	if err != nil && !isConflict(err) {
		return fmt.Errorf("metronome: buy credit: %w", err)
	}
	return nil
}

// Account reads the net balance, including usage on draft invoices, and the
// current paid period. Draft usage matters: gating on finalized invoices only
// would let an account spend a whole month past zero.
func (l *Ledger) Account(ctx context.Context, customerID, contractID string) (billing.LedgerAccount, error) {
	balance, err := l.api.V1.Contracts.GetNetBalance(ctx, sdk.V1ContractGetNetBalanceParams{
		CustomerID:           customerID,
		CreditTypeID:         sdk.String(usdCents),
		InvoiceInclusionMode: "FINALIZED_AND_DRAFT",
	})
	if err != nil {
		return billing.LedgerAccount{}, fmt.Errorf("metronome: net balance: %w", err)
	}
	account := billing.LedgerAccount{BalanceCents: strconv.FormatFloat(balance.Data.Balance, 'f', -1, 64)}
	if contractID == "" {
		return account, nil
	}
	contract, err := l.contract(ctx, customerID, contractID)
	if err != nil {
		return billing.LedgerAccount{}, err
	}
	now := l.now()
	for _, sub := range contract.Subscriptions {
		if !l.planProduct(sub.SubscriptionRate.Product.ID) {
			continue
		}
		if sub.StartingAt.After(now) {
			account.Scheduled = true
			continue
		}
		if endedBy(sub.EndingBefore, now) {
			continue
		}
		if end := sub.BillingPeriods.Current.EndingBefore; !end.IsZero() {
			end = end.UTC()
			account.PeriodEndsAt = &end
		}
	}
	for _, credit := range contract.RecurringCredits {
		if credit.Product.ID == l.cfg.CreditProductID && credit.StartingAt.After(now) {
			account.Scheduled = true
		}
	}
	return account, nil
}

// Ingest sends up to 100 events. Metronome deduplicates on transaction ID,
// so resending a batch after a timeout never double-counts.
func (l *Ledger) Ingest(ctx context.Context, events []billing.UsageEvent) error {
	if len(events) == 0 {
		return nil
	}
	if len(events) > 100 {
		return errors.New("metronome: ingest batch exceeds 100 events")
	}
	usage := make([]sdk.V1UsageIngestParamsUsage, 0, len(events))
	for _, event := range events {
		usage = append(usage, sdk.V1UsageIngestParamsUsage{
			TransactionID: event.TransactionID,
			CustomerID:    event.CustomerID,
			EventType:     event.EventType,
			Timestamp:     event.Timestamp.UTC().Format(time.RFC3339Nano),
			Properties:    event.Properties,
		})
	}
	if err := l.api.V1.Usage.Ingest(ctx, sdk.V1UsageIngestParams{Usage: usage}); err != nil {
		return fmt.Errorf("metronome: ingest: %w", err)
	}
	return nil
}

// DashboardURL returns a short-lived URL for a Metronome-hosted view of the
// customer's invoices, usage or credits, for embedding in the dashboard.
func (l *Ledger) DashboardURL(ctx context.Context, customerID string, view billing.DashboardView) (string, error) {
	dashboard := sdk.V1DashboardGetEmbeddableURLParamsDashboard(view)
	if view == billing.DashboardCredits {
		dashboard = "commits_and_credits"
	}
	resp, err := l.api.V1.Dashboards.GetEmbeddableURL(ctx, sdk.V1DashboardGetEmbeddableURLParams{
		CustomerID: customerID, Dashboard: dashboard,
	})
	if err != nil {
		return "", fmt.Errorf("metronome: dashboard url: %w", err)
	}
	return resp.Data.URL, nil
}

func (l *Ledger) contract(ctx context.Context, customerID, contractID string) (shared.ContractV2, error) {
	resp, err := l.api.V2.Contracts.Get(ctx, sdk.V2ContractGetParams{CustomerID: customerID, ContractID: contractID})
	if err != nil {
		return shared.ContractV2{}, fmt.Errorf("metronome: get contract: %w", err)
	}
	return resp.Data, nil
}

func (l *Ledger) planProduct(productID string) bool {
	for _, terms := range l.cfg.Plans {
		if terms.SubscriptionProductID != "" && terms.SubscriptionProductID == productID {
			return true
		}
	}
	return false
}

// applied reports whether the contract already carries plan's terms
// starting at at: its subscription for a paid plan, or for Sandbox its credit
// with no plan subscription starting alongside it.
func (l *Ledger) applied(contract shared.ContractV2, plan billing.Plan, at time.Time) bool {
	terms := l.cfg.Plans[plan]
	subscriptionAt := ""
	for _, sub := range contract.Subscriptions {
		if l.planProduct(sub.SubscriptionRate.Product.ID) && sub.StartingAt.Equal(at) {
			subscriptionAt = sub.SubscriptionRate.Product.ID
		}
	}
	if plan.Paid() {
		return subscriptionAt == terms.SubscriptionProductID
	}
	if subscriptionAt != "" {
		return false
	}
	for _, credit := range contract.RecurringCredits {
		if credit.Product.ID == l.cfg.CreditProductID && credit.StartingAt.Equal(at) &&
			credit.AccessAmount.UnitPrice == float64(terms.CreditCents) {
			return true
		}
	}
	return false
}

// standaloneQuantity is the credit quantity for plans without a subscription.
func standaloneQuantity(plan billing.Plan) param.Opt[float64] {
	if plan.Paid() {
		return param.Opt[float64]{}
	}
	return sdk.Float(1)
}

// endedBy reports whether a term with the given end is already over at t.
// Metronome returns the zero time for open-ended terms.
func endedBy(end time.Time, t time.Time) bool {
	return !end.IsZero() && !end.After(t)
}

func isConflict(err error) bool {
	var apiErr *sdk.Error
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict
}

func customerName(customer billing.Customer) string {
	if customer.Name != "" {
		return customer.Name
	}
	return customer.OrgID
}

func planName(plan billing.Plan) string {
	switch plan {
	case billing.PlanDeveloper:
		return "Developer"
	case billing.PlanScale:
		return "Scale"
	default:
		return "Sandbox"
	}
}
