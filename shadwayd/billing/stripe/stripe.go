// Package stripe implements billing.Payments over the official Stripe SDK.
//
// Stripe stores the customer's payment method and collects the invoices that
// Metronome creates. Shadway never charges Stripe directly: it creates the
// customer, sends people to Stripe-hosted pages to add or manage a card, and
// reads back whether a card is on file and whether the customer is delinquent.
package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	sdk "github.com/stripe/stripe-go/v86"
	"github.com/stripe/stripe-go/v86/webhook"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing"
)

// Config wires the adapter to a Stripe account.
type Config struct {
	SecretKey string
	// WebhookSecrets verify notifications; list the current secret first and a
	// previous one during rotation.
	WebhookSecrets []string
	// SuccessURL, CancelURL and ReturnURL are dashboard pages Stripe sends the
	// customer back to. They are fixed here, never supplied by API callers, so
	// a hosted session can only return to Shadway.
	SuccessURL string
	CancelURL  string
	ReturnURL  string
	// PortalConfigurationID selects a customer portal configuration; empty uses
	// the account default.
	PortalConfigurationID string
	// BaseURL overrides the API endpoint, for tests.
	BaseURL string
}

// Payments is the Stripe implementation of billing.Payments.
type Payments struct {
	api *sdk.Client
	cfg Config
}

var _ billing.Payments = (*Payments)(nil)

// New validates cfg and returns a Payments.
func New(cfg Config) (*Payments, error) {
	if cfg.SecretKey == "" || cfg.SuccessURL == "" || cfg.CancelURL == "" || cfg.ReturnURL == "" {
		return nil, errors.New("stripe: secret key and return URLs are required")
	}
	var opts []sdk.ClientOption
	if cfg.BaseURL != "" {
		backend := &sdk.BackendConfig{URL: sdk.String(cfg.BaseURL), MaxNetworkRetries: sdk.Int64(0)}
		opts = append(opts, sdk.WithBackends(sdk.NewBackendsWithConfig(backend)))
	}
	return &Payments{api: sdk.NewClient(cfg.SecretKey, opts...), cfg: cfg}, nil
}

// EnsureCustomer creates the Stripe customer. The idempotency key is derived
// from the organization, so a retry within Stripe's 24-hour idempotency window
// returns the same customer; the caller persists the ID before moving on.
func (p *Payments) EnsureCustomer(ctx context.Context, customer billing.Customer) (string, error) {
	params := &sdk.CustomerCreateParams{
		Name:     sdk.String(customer.Name),
		Metadata: map[string]string{"shadway_org_id": customer.OrgID},
	}
	if customer.Email != "" {
		params.Email = sdk.String(customer.Email)
	}
	params.SetIdempotencyKey("shadway:customer:" + customer.OrgID)
	created, err := p.api.V1Customers.Create(ctx, params)
	if err != nil {
		return "", fmt.Errorf("stripe: create customer: %w", err)
	}
	return created.ID, nil
}

// Account reports whether invoices can be charged and whether the customer is
// behind on payment. Stripe Checkout in setup mode attaches a card without
// making it the invoice default, so the first card found is promoted here;
// without a default, Metronome's invoices could not be charged automatically.
func (p *Payments) Account(ctx context.Context, customerID string) (billing.PaymentAccount, error) {
	params := &sdk.CustomerRetrieveParams{}
	params.AddExpand("invoice_settings.default_payment_method")
	customer, err := p.api.V1Customers.Retrieve(ctx, customerID, params)
	if err != nil {
		return billing.PaymentAccount{}, fmt.Errorf("stripe: retrieve customer: %w", err)
	}
	unpaid, err := p.hasFailedInvoice(ctx, customerID)
	if err != nil {
		return billing.PaymentAccount{}, err
	}
	account := billing.PaymentAccount{Delinquent: customer.Delinquent || unpaid}
	if customer.InvoiceSettings != nil && customer.InvoiceSettings.DefaultPaymentMethod != nil {
		account.PaymentMethod = true
		return account, nil
	}
	methods := p.api.V1PaymentMethods.List(ctx, &sdk.PaymentMethodListParams{Customer: sdk.String(customerID)})
	for method, err := range methods.All(ctx) {
		if err != nil {
			return billing.PaymentAccount{}, fmt.Errorf("stripe: list payment methods: %w", err)
		}
		update := &sdk.CustomerUpdateParams{
			InvoiceSettings: &sdk.CustomerUpdateInvoiceSettingsParams{DefaultPaymentMethod: sdk.String(method.ID)},
		}
		if _, err := p.api.V1Customers.Update(ctx, customerID, update); err != nil {
			return billing.PaymentAccount{}, fmt.Errorf("stripe: set default payment method: %w", err)
		}
		account.PaymentMethod = true
		break
	}
	return account, nil
}

// failedInvoiceScan bounds the open-invoice check. A customer with more
// unpaid invoices than this is past due regardless of which ones are scanned.
const failedInvoiceScan = 20

// hasFailedInvoice reports whether any open invoice has had a failed payment
// attempt. Stripe's customer-level delinquent flag only tracks the latest
// invoice event, so paying a later invoice clears it while an earlier
// subscription charge is still unpaid. A top-up invoice is excluded: a
// declined top-up adds no credit but leaves the plan's own credit usable.
func (p *Payments) hasFailedInvoice(ctx context.Context, customerID string) (bool, error) {
	params := &sdk.InvoiceListParams{Customer: sdk.String(customerID), Status: sdk.String(string(sdk.InvoiceStatusOpen))}
	params.Limit = sdk.Int64(failedInvoiceScan)
	seen := 0
	for invoice, err := range p.api.V1Invoices.List(ctx, params).All(ctx) {
		if err != nil {
			return false, fmt.Errorf("stripe: list open invoices: %w", err)
		}
		if invoice.AttemptCount > 0 && invoice.AmountRemaining > 0 && invoice.Metadata[billing.TopUpMetadataKey] == "" {
			return true, nil
		}
		if seen++; seen >= failedInvoiceScan {
			break
		}
	}
	return false, nil
}

// SetupURL returns a Stripe Checkout page that saves a card for future
// invoices. The billing address is required so Stripe Tax can locate the
// customer.
func (p *Payments) SetupURL(ctx context.Context, customerID string) (string, error) {
	session, err := p.api.V1CheckoutSessions.Create(ctx, &sdk.CheckoutSessionCreateParams{
		Mode:                     sdk.String(string(sdk.CheckoutSessionModeSetup)),
		Customer:                 sdk.String(customerID),
		Currency:                 sdk.String("usd"),
		BillingAddressCollection: sdk.String("required"),
		CustomerUpdate:           &sdk.CheckoutSessionCreateCustomerUpdateParams{Address: sdk.String("auto"), Name: sdk.String("auto")},
		SuccessURL:               sdk.String(p.cfg.SuccessURL),
		CancelURL:                sdk.String(p.cfg.CancelURL),
	})
	if err != nil {
		return "", fmt.Errorf("stripe: create setup session: %w", err)
	}
	return session.URL, nil
}

// PortalURL returns a Stripe customer portal session for updating the card,
// billing details and viewing invoices.
func (p *Payments) PortalURL(ctx context.Context, customerID string) (string, error) {
	params := &sdk.BillingPortalSessionCreateParams{
		Customer:  sdk.String(customerID),
		ReturnURL: sdk.String(p.cfg.ReturnURL),
	}
	if p.cfg.PortalConfigurationID != "" {
		params.Configuration = sdk.String(p.cfg.PortalConfigurationID)
	}
	session, err := p.api.V1BillingPortalSessions.Create(ctx, params)
	if err != nil {
		return "", fmt.Errorf("stripe: create portal session: %w", err)
	}
	return session.URL, nil
}

// topUpLookback bounds the invoice scan for a top-up. Top-ups are reconciled
// within minutes of purchase, so the invoice is always among the newest.
const topUpLookback = 50

// TopUpStatus finds the invoice carrying the top-up's metadata among the
// customer's newest invoices. A paid invoice means the credit was released;
// a voided or uncollectible one means it never will be.
func (p *Payments) TopUpStatus(ctx context.Context, customerID, topUpID string) (string, error) {
	params := &sdk.InvoiceListParams{Customer: sdk.String(customerID)}
	params.Limit = sdk.Int64(topUpLookback)
	seen := 0
	for invoice, err := range p.api.V1Invoices.List(ctx, params).All(ctx) {
		if err != nil {
			return "", fmt.Errorf("stripe: list invoices: %w", err)
		}
		if invoice.Metadata[billing.TopUpMetadataKey] == topUpID {
			switch invoice.Status {
			case sdk.InvoiceStatusPaid:
				return billing.PaymentPaid, nil
			case sdk.InvoiceStatusVoid, sdk.InvoiceStatusUncollectible:
				return billing.PaymentFailed, nil
			default:
				return billing.PaymentPending, nil
			}
		}
		if seen++; seen >= topUpLookback {
			break
		}
	}
	return billing.PaymentPending, nil
}

// ChargeCustomer resolves the customer that owns a charge. Dispute events
// carry only the charge.
func (p *Payments) ChargeCustomer(ctx context.Context, chargeID string) (string, error) {
	charge, err := p.api.V1Charges.Retrieve(ctx, chargeID, nil)
	if err != nil {
		return "", fmt.Errorf("stripe: retrieve charge: %w", err)
	}
	if charge.Customer == nil {
		return "", nil
	}
	return charge.Customer.ID, nil
}

// ParseWebhook authenticates a Stripe event and extracts the customer it
// concerns, plus the top-up outcome for top-up invoices. API version drift is
// tolerated because only a few stable fields are read.
func (p *Payments) ParseWebhook(header http.Header, body []byte) (billing.Event, error) {
	signature := header.Get("Stripe-Signature")
	var (
		event sdk.Event
		err   error
	)
	for _, secret := range p.cfg.WebhookSecrets {
		if secret == "" {
			continue
		}
		event, err = webhook.ConstructEventWithOptions(body, signature, secret, webhook.ConstructEventOptions{
			Tolerance: 5 * time.Minute, IgnoreAPIVersionMismatch: true,
		})
		if err == nil {
			return eventFromStripe(event)
		}
	}
	return billing.Event{}, billing.ErrInvalidSignature
}

func eventFromStripe(event sdk.Event) (billing.Event, error) {
	out := billing.Event{ID: event.ID, Type: string(event.Type)}
	if event.Data == nil {
		return out, nil
	}
	var object struct {
		ID       string            `json:"id"`
		Object   string            `json:"object"`
		Customer json.RawMessage   `json:"customer"`
		Charge   json.RawMessage   `json:"charge"`
		Status   string            `json:"status"`
		Metadata map[string]string `json:"metadata"`
	}
	if err := json.Unmarshal(event.Data.Raw, &object); err != nil {
		return billing.Event{}, fmt.Errorf("stripe: decode event object: %w", err)
	}
	if object.Object == "customer" {
		out.CustomerID = object.ID
	} else {
		out.CustomerID = expandableID(object.Customer)
	}
	if object.Object == "dispute" {
		out.ChargeID = expandableID(object.Charge)
		// An inquiry (warning_*) is not a chargeback; only a formal dispute
		// that is open or lost withholds the money and pauses work.
		switch object.Status {
		case "needs_response", "under_review", "lost":
			out.Hold = billing.HoldSet
		default:
			out.Hold = billing.HoldClear
		}
	}
	if object.Object == "invoice" {
		out.TopUpID = object.Metadata[billing.TopUpMetadataKey]
		switch event.Type {
		case "invoice.paid":
			out.Payment = billing.PaymentPaid
		case "invoice.payment_failed":
			out.Payment = billing.PaymentFailed
		}
	}
	return out, nil
}

// expandableID reads a Stripe reference that is either an ID string or an
// expanded object.
func expandableID(raw json.RawMessage) string {
	var id string
	if json.Unmarshal(raw, &id) == nil {
		return id
	}
	var object struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &object) == nil {
		return object.ID
	}
	return ""
}
