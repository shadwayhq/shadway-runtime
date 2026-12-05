package app

import (
	"encoding/base64"
	"fmt"
	"log/slog"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connections"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/broker"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/builtin"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/rest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// connectorTick is how often the trigger loop renews subscriptions and polls
// due watches. Each watch keeps its own interval; this only bounds latency.
const connectorTick = 15 * time.Second

// newConnections builds the connections service and its trigger runner. It
// never fails the process for a missing key: a vendor without one reports
// not_configured, and without a usable master key (which seals every
// credential) connections are off and their endpoints say so.
func newConnections(cfg config.Config, store *storage.Store, logger *slog.Logger) (*connections.Service, *connections.Watches, error) {
	key, err := base64.StdEncoding.DecodeString(cfg.WebhookMasterKey)
	if err != nil || len(key) != 32 {
		logger.Warn("connections disabled: SHADWAYD_WEBHOOK_MASTER_KEY is not a base64 32-byte key")
		return nil, nil, nil
	}
	var brokerClient *broker.Client
	if cfg.ComposioAPIKey != "" {
		brokerClient, err = broker.New(broker.Config{APIKey: cfg.ComposioAPIKey, BaseURL: cfg.Connectors.BrokerBaseURL})
		if err != nil {
			return nil, nil, err
		}
	}
	// The registry needs the idempotency store and the service needs the
	// registry, so the store adapter is built from the store directly.
	effects := connections.StoreEffects(store)
	registry, err := builtin.New(builtin.Options{
		Effects: effects, Gates: rest.NewGates(),
		GraphBaseURL: cfg.Connectors.MicrosoftGraphBaseURL, LoginBaseURL: cfg.Connectors.MicrosoftLoginBaseURL,
		GoogleAPIBaseURL: cfg.Connectors.GoogleAPIBaseURL,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("app: connector registry: %w", err)
	}
	svc, err := connections.New(connections.Config{
		Registry: registry, Store: store, MasterKey: key,
		RedirectURL: cfg.ConnectorRedirectURL(), AppBaseURL: cfg.AppBaseURL, HookBaseURL: cfg.PublicBaseURL,
		Providers: map[string]connections.Provider{
			"google":    {ClientID: cfg.Connectors.GoogleClientID, ClientSecret: cfg.Connectors.GoogleClientSecret},
			"microsoft": {ClientID: cfg.Connectors.MicrosoftClientID, ClientSecret: cfg.Connectors.MicrosoftClientSecret, Tenant: cfg.Connectors.MicrosoftTenant},
		},
		Broker: brokerClient, BrokerAuthConfigs: cfg.ComposioAuthConfigIDs,
		Logger: logger,
	})
	if err != nil {
		return nil, nil, err
	}
	return svc, connections.NewWatches(svc, store), nil
}
