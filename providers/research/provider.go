package research

import (
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/research/internal/exa"
)

// providerName is the provider's stable adapter identity. By the standard it
// equals the capability: the vendor (Exa) is an implementation detail that
// must never leak into recorded identity.
const providerName = "research"

// Config assembles one Provider at the composition root. APIKey is the
// deployment's Exa key — construction-time material, never per-task, never in
// a Result or an event.
type Config struct {
	// APIKey is the deployment's Exa key. Required: research has no per-task
	// BYO-key path, and the provider does not build without a key.
	APIKey string
	// BaseURL overrides the Exa endpoint (tests; staged migrations). Empty
	// selects the production endpoint.
	BaseURL string
}

// Provider is the research capability, assembled: the execute half over the
// Exa client. Construct with [New]; consume with
// provider.Bind(registry, p.Descriptor()).
type Provider struct {
	client *exa.Client
}

// New validates cfg and assembles the provider.
func New(cfg Config) (*Provider, error) {
	client, err := exa.NewClient(exa.Config{APIKey: cfg.APIKey, BaseURL: cfg.BaseURL})
	if err != nil {
		return nil, err
	}
	return &Provider{client: client}, nil
}

// Descriptor returns the provider's full contract for provider.Bind. Research
// has no ingress half. The host must durably deduplicate paid reads: a transport
// timeout can leave provider consumption uncertain even without a remote mutation.
func (p *Provider) Descriptor() provider.Descriptor {
	return provider.Descriptor{
		Name:       providerName,
		Capability: "research",
		Actions:    Actions,
		Channel:    &channel{client: p.client},
	}
}
