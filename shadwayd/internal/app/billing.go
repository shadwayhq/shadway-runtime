package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing"
	"github.com/shadwayhq/shadway-runtime/shadwayd/billing/metronome"
	"github.com/shadwayhq/shadway-runtime/shadwayd/billing/stripe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
)

// Provider webhooks are small JSON documents; anything larger is refused
// before signature verification reads it.
const maxWebhookBytes = 1 << 20

// metronomeConfig is the SHADWAYD_METRONOME_CONFIG document.
type metronomeConfig struct {
	RateCardID      string                               `json:"rate_card_id"`
	CreditProductID string                               `json:"credit_product_id"`
	Plans           map[billing.Plan]metronome.PlanTerms `json:"plans"`
}

// newBillingProviders builds the Metronome ledger and Stripe payments. Both
// are nil when billing is not configured, and the rest of the app treats that
// as "billing off": no gating, no export, billing endpoints unavailable.
func newBillingProviders(cfg config.Config) (billing.Ledger, billing.Payments, error) {
	if !cfg.BillingEnabled() {
		return nil, nil, nil
	}
	var mc metronomeConfig
	decoder := json.NewDecoder(bytes.NewBufferString(cfg.MetronomeConfig))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&mc); err != nil {
		return nil, nil, fmt.Errorf("app: decode SHADWAYD_METRONOME_CONFIG: %w", err)
	}
	ledger, err := metronome.New(metronome.Config{
		Token:           cfg.MetronomeBearerToken,
		WebhookSecrets:  []string{cfg.MetronomeWebhookSecret, cfg.MetronomeWebhookPreviousSecret},
		RateCardID:      mc.RateCardID,
		CreditProductID: mc.CreditProductID,
		Plans:           mc.Plans,
		StripeTax:       cfg.BillingStripeTax,
	})
	if err != nil {
		return nil, nil, err
	}
	payments, err := stripe.New(stripe.Config{
		SecretKey:             cfg.StripeSecretKey,
		WebhookSecrets:        []string{cfg.StripeWebhookSecret, cfg.StripeWebhookPreviousSecret},
		SuccessURL:            cfg.BillingReturnURL + "?setup=complete",
		CancelURL:             cfg.BillingReturnURL + "?setup=canceled",
		ReturnURL:             cfg.BillingReturnURL,
		PortalConfigurationID: cfg.BillingPortalConfigurationID,
	})
	if err != nil {
		return nil, nil, err
	}
	return ledger, payments, nil
}

// billingWebhook serves POST /ingress/billing/{provider}. A bad signature is
// a 400 the provider will not retry usefully; any other failure is a 500 so
// the provider redelivers.
func billingWebhook(billingService *service.Billing, provider string, log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBytes))
		if err != nil {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		err = billingService.HandleWebhook(r.Context(), provider, r.Header, body)
		switch {
		case err == nil:
			w.WriteHeader(http.StatusOK)
		case errors.Is(err, billing.ErrInvalidSignature):
			http.Error(w, "invalid webhook signature", http.StatusBadRequest)
		default:
			log.Warn("billing webhook failed", "provider", provider, "error", err)
			http.Error(w, "webhook processing failed", http.StatusInternalServerError)
		}
	})
}
