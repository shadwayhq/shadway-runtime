// Package researchbind binds paid research requests to durable, encrypted
// execution receipts and assembles the public-web evidence source.
package researchbind

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/research"
	"github.com/shadwayhq/shadway-runtime/source"
	"github.com/shadwayhq/shadway-runtime/source/exa"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ProviderName is the research provider's stable adapter identity, mirrored
// here so the app can log and gate on it without importing the provider's
// unexported name.
const ProviderName = "research"

// Config is the deployment's research configuration.
type Config struct {
	Store  *storage.Store
	Cipher *secrets.Cipher
	// APIKey is the deployment's Exa key. Required — New fails without it.
	APIKey string
	// BaseURL overrides the Exa endpoint (tests, staged migrations). Empty
	// selects the production endpoint.
	BaseURL string
}

// Binding is the assembled research provider ready to bind, plus the public-web
// evidence source that shares its Exa credential. The capability answers the
// planner's research.* actions; the source answers the resolver's retrievals.
// Both wrap the same vendor key, kept in this one seam.
type Binding struct {
	provider *research.Provider
	channel  shadway.Channel
	web      *exa.Source
}

// New builds the provider and the public-web source from cfg. It fails closed on
// a missing key, the same as either constructor.
func New(cfg Config) (*Binding, error) {
	if cfg.Store == nil || cfg.Cipher == nil {
		return nil, errors.New("researchbind: durable store and cipher required")
	}
	p, err := research.New(research.Config{APIKey: cfg.APIKey, BaseURL: cfg.BaseURL})
	if err != nil {
		return nil, err
	}
	web, err := exa.New(exa.Config{APIKey: cfg.APIKey, BaseURL: cfg.BaseURL})
	if err != nil {
		return nil, err
	}
	return &Binding{provider: p, web: web, channel: &durableChannel{channel: p.Descriptor().Channel, store: cfg.Store, cipher: cfg.Cipher}}, nil
}

// Descriptor returns the provider contract for provider.Bind.
func (b *Binding) Descriptor() provider.Descriptor {
	d := b.provider.Descriptor()
	d.Channel = b.channel
	return d
}

// SourceFactory binds the public-web source kind to Exa. The web source needs no
// per-task credential — it runs on the deployment key captured at construction —
// so the factory ignores the instance and returns the one shared source.
func (b *Binding) SourceFactory() sourcebind.Factory {
	return func(context.Context, source.Instance, string, artifact.Scope) (source.EvidenceSource, error) {
		return b.web, nil
	}
}
