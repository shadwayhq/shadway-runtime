// Package builtin composes the connector registry this service offers: the
// Microsoft 365 and Google Workspace adapters and the coming-soon listings.
// It is the one place that names every connector package.
package builtin

import (
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/calendar"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/comingsoon"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/drive"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/excel"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/gmail"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/msgraph"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/outlook"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/rest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/sharepoint"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/sheets"
)

// Options configure the adapters.
type Options struct {
	// Effects is the store-claimed idempotency floor every write uses.
	Effects connectors.Effects
	// Gates paces requests per connection across all adapters.
	Gates *rest.Gates
	// Microsoft addresses; empty selects the public cloud.
	GraphBaseURL string
	LoginBaseURL string
	// GoogleAPIBaseURL replaces every Google API host when set.
	GoogleAPIBaseURL string
}

// New returns the registry.
func New(opts Options) (*connectors.StaticRegistry, error) {
	return connectors.NewRegistry(adapters(opts), listings())
}

func adapters(opts Options) []connectors.Connector {
	ms := msgraph.Options{BaseURL: opts.GraphBaseURL, LoginURL: opts.LoginBaseURL, Effects: opts.Effects, Gates: opts.Gates}
	g := google.Options{APIBaseURL: opts.GoogleAPIBaseURL, Effects: opts.Effects, Gates: opts.Gates}
	return []connectors.Connector{
		excel.New(ms),
		sharepoint.New(ms),
		outlook.New(ms),
		sheets.New(g),
		drive.New(g),
		gmail.New(g),
		calendar.New(g),
	}
}

func listings() []connectors.Manifest { return comingsoon.All() }
