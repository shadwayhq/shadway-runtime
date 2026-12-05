package app

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/actionsbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/author"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connections"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/judge"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// bindRecipes makes custom actions runnable: it binds the one recipe channel
// as the registry's fallback, so any action no first-party channel claims is
// placed as a recipe firing when the task may use a published recipe under
// that name, and builds the driver the operation runner runs those firings
// with.
//
// Connected apps come from the connections service. Without it (no master
// key on this deployment) a step that needs an app stops its firing as not
// configured, in plain language, rather than doing anything less safe.
func bindRecipes(store *storage.Store, conns *connections.Service, channels *channel.Registry, clock shadway.Clock, logger *slog.Logger) (*recipebind.Driver, error) {
	if err := channels.BindFallback(recipebind.NewChannel(store)); err != nil {
		return nil, fmt.Errorf("app: bind recipe channel: %w", err)
	}
	// The actions a job finds while it runs, and the apps' own tools, are
	// searched, added and run through the actions capability.
	var apps map[string]recipebind.AppTool
	if conns != nil {
		var err error
		if apps, err = recipebind.AppTools(conns.Registry()); err != nil {
			// A tool whose graph a manifest bug broke is left out; the rest
			// are offered.
			logger.Error("app: some app tools are unavailable", "error", err)
		}
	}
	actions := actionsbind.NewChannel(store, nil, clock, apps)
	if err := channels.Bind(actionsbind.Capability, actions, channel.WithActions(actionsbind.Vocabulary)); err != nil {
		return nil, fmt.Errorf("app: bind actions channel: %w", err)
	}
	store.SetToolProvider(actions.AppTools)
	deps := recipebind.Deps{Store: store, Clock: clock, Logger: logger}
	// Website steps run as the browser run a job would start; without the
	// browser provider they stop as not configured.
	if ch, ok := channels.Lookup(shadway.Action{Name: browser.ActionRun}.Capability()); ok {
		deps.Children = recipebind.WebsiteRuns(ch, store)
	}
	if conns != nil {
		deps.Connectors = recipebind.Connectors(conns.Registry())
		deps.Facts = recipebind.Facts(conns.Registry())
		deps.Connections = recipebind.Connections(conns, store)
		deps.Checker = connectionChecker{svc: conns}
	}
	driver, err := recipebind.NewDriver(deps)
	if err != nil {
		return nil, fmt.Errorf("app: build recipe driver: %w", err)
	}
	return driver, nil
}

// recipesService is the API's recipe use-cases for a deployment whose worker
// runs the recipe driver, so a published recipe is available to run. With
// connected apps, publishing stamps each step with what its app operation
// does and refuses operations the app does not offer.
func recipesService(store *storage.Store, conns *connections.Service, clock shadway.Clock, extra ...service.RecipesOption) *service.Recipes {
	opts := append([]service.RecipesOption{service.WithRecipeRuntime()}, extra...)
	if conns != nil {
		opts = append(opts, service.WithRecipeConnectors(recipebind.Connectors(conns.Registry()), recipebind.Facts(conns.Registry())))
	}
	return service.NewRecipes(store, clock, opts...)
}

// authorDrivers run the author: the actions jobs ask Shadway to make, and
// the changes people ask for. The author model writes them and answers the
// quality questions too: whether a whole graph is one reusable task its
// description states honestly is a reading a strong model does better than
// the browser step classifier. Without a model or connected apps there is
// nothing to write actions with, and each request fails as not set up.
func authorDrivers(store *storage.Store, conns *connections.Service, registry *modeldriver.Registry, model string, clock shadway.Clock) ([]operation.LoopDriver, error) {
	if conns == nil || model == "" {
		return []operation.LoopDriver{actionsbind.NewMakeDriver(store, nil), author.NewChangeDriver(nil)}, nil
	}
	a, err := author.New(author.Deps{
		Store: store, Recipes: recipesService(store, conns, clock), Models: registry, Model: model,
		Judge: &judge.ModelJudge{Registry: registry, Model: model},
		Apps:  author.AppsFrom(conns.Registry(), store),
	})
	if err != nil {
		return nil, fmt.Errorf("app: build the action author: %w", err)
	}
	return []operation.LoopDriver{actionsbind.NewMakeDriver(store, a), author.NewChangeDriver(a)}, nil
}

// connectionChecker runs the connections service's read-only test for an
// action's first-use checks: the credentials open, the app answers, and the
// permissions the app needs were granted.
type connectionChecker struct{ svc *connections.Service }

func (c connectionChecker) CheckConnection(ctx context.Context, orgID, mode, connectionID string) (bool, string, error) {
	res, err := c.svc.Test(ctx, connections.Actor{OrgID: orgID, Mode: mode}, connectionID)
	if err != nil {
		return false, "", err
	}
	return res.OK, res.Message, nil
}

// foundActionsTTL is how long a process trusts its last sync of a
// workspace before syncing it again.
const foundActionsTTL = 5 * time.Minute

// foundActions registers the actions capability in a workspace's catalog, so
// a job with apps can be granted it. It is idempotent: an unchanged
// vocabulary is a no-op.
//
// Every job launch calls it, and even a no-op sync is a dozen statements in
// series. The vocabulary is compiled into this binary and nothing else turns
// these capabilities off today, so a process skips a workspace it synced
// within foundActionsTTL. The TTL bounds how long a catalog changed some
// other way stays wrong.
type foundActions struct {
	store *storage.Store
	// now is the clock the TTL reads; nil means time.Now.
	now func() time.Time
	// synced maps "org|mode" to when this process last synced it.
	synced sync.Map
}

func (f *foundActions) Ensure(ctx context.Context, orgID, mode string) error {
	now := time.Now
	if f.now != nil {
		now = f.now
	}
	key := orgID + "|" + mode
	if at, ok := f.synced.Load(key); ok {
		if synced, ok := at.(time.Time); ok && now().Sub(synced) < foundActionsTTL {
			return nil
		}
	}
	if err := service.SyncManagedCapabilities(ctx, f.store, orgID, mode, []service.ManagedCapabilitySpec{
		{Vocabulary: actionsbind.Vocabulary, Activate: append(slices.Clone(actionsbind.Granted), actionsbind.Always...)},
	}); err != nil {
		return err
	}
	f.synced.Store(key, now())
	return nil
}
