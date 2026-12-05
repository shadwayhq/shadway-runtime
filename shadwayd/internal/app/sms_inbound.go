package app

import (
	"fmt"
	"log/slog"
	"net/http"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/smsbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// newSMSInboundHandler builds the Telnyx messaging webhook edge, or returns
// nil when SMS or its webhook key is not configured, leaving the route absent.
// A key that is set but malformed is a wiring error, not a silent downgrade.
func newSMSInboundHandler(cfg config.Config, g *providerGraph, store *storage.Store, clock shadway.Clock, logger *slog.Logger) (http.Handler, error) {
	if g.sms == nil || cfg.TelnyxPublicKey == "" {
		return nil, nil
	}
	verifier, err := smsbind.NewVerifier(cfg.TelnyxPublicKey)
	if err != nil {
		return nil, fmt.Errorf("app: configure SMS webhook: %w", err)
	}
	h, err := smsbind.NewWebhookHandler(verifier, store, clock, logger)
	if err != nil {
		return nil, fmt.Errorf("app: configure SMS webhook: %w", err)
	}
	return h, nil
}
