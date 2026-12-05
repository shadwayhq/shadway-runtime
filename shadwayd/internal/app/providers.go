package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/browser"
	"github.com/shadwayhq/shadway-runtime/providers/phone"
	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/browserbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/emailbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/entitlements"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/execution"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mailboxbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mailout"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/phonebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/researchbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/smsbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcecatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// providerGraph is the assembled managed-provider wiring: the provisioner
// registry the resource state machine drives, the channel registry the executor
// runs actions through, and the per-provider bindings that own webhook
// lifecycle. A provider is present only when its key is configured — the same
// fail-closed pattern the model drivers use, so a deployment without a key
// rejects the capability at bind time rather than in the loop.
type providerGraph struct {
	provisioners *provisioning.Registry
	channels     *channel.Registry
	provisioning *provisioning.Service
	email        *emailbind.Binding
	// files opens the job files an email attaches; the artifact store is set
	// on it once it exists.
	files    *mailout.JobFiles
	mailbox  *mailboxbind.Binding
	phone    *phonebind.Binding
	sms      *smsbind.Binding
	browser  *browserbind.Binding
	research *researchbind.Binding
	// sources records the evidence source each active connection exposes.
	sources *sourcecatalog.Catalog
	// sourceAdapters resolves a source instance to its live adapter for the
	// resolver's retrievals. It carries uploads out of the box; a configured
	// vendor registers its kind here when its binding assembles.
	sourceAdapters *sourcebind.Registry
}

// recordSource is the provisioning on-active hook: a connected mailbox is a
// Gmail evidence source, so the catalog records (or re-activates) its
// instance whenever the resource settles active.
func (g *providerGraph) recordSource(ctx context.Context, row storage.ManagedResource) error {
	if row.ResourceType != "email_inbox" {
		return nil
	}
	var attrs struct {
		Address string `json:"address"`
	}
	// Attributes are provider-owned JSON; a missing address only leaves the
	// display name empty.
	_ = json.Unmarshal(row.Attributes, &attrs)
	_, err := g.sources.EnsureConnection(ctx, row.OrgID, row.Mode, source.KindGmail, row.ID, attrs.Address)
	return err
}

// buildProviderGraph constructs the managed-provider graph over an already-built
// store and cipher. It is the single composition point for the provider modules,
// shared by the serving path (app.Build) and the operator CLI, so both drive the
// exact same provisioners. The provisioning service is built here too, because
// the phone binding's convergence loop drives it — the one provider whose
// resources are provisioned on demand rather than on entitlement grant.
func buildProviderGraph(cfg config.Config, store *storage.Store, cipher *secrets.Cipher, clock shadway.Clock, logger *slog.Logger) (*providerGraph, error) {
	g := &providerGraph{
		provisioners:   provisioning.NewRegistry(),
		channels:       channel.NewRegistry(),
		sources:        sourcecatalog.New(store, clock, sourcecatalog.Options{}),
		sourceAdapters: sourcebind.New(store),
		files:          mailout.NewJobFiles(store),
	}
	g.provisioning = provisioning.NewService(provisioning.Deps{
		Store: store, Cipher: cipher, Registry: g.provisioners, Clock: clock,
		Logger: logger, WebhookBaseURL: cfg.PublicBaseURL,
		OnActive: g.recordSource,
	})

	if cfg.ResendAPIKey != "" {
		b, err := emailbind.New(emailbind.Deps{
			Store: store, Cipher: cipher, Clock: clock,
			Config: emailbind.Config{
				APIKey:         cfg.ResendAPIKey,
				PlatformDomain: cfg.ResendPlatformDomain,
				WebhookSecret:  cfg.ResendWebhookSecret,
				PublicBaseURL:  cfg.PublicBaseURL,
			},
			Files: g.files.ForEmail(),
		})
		if err != nil {
			return nil, err
		}
		g.email = b
		g.provisioners.Register(emailbind.ResourceType, emailbind.ProviderName, b.Provisioner())
		if err := provider.Bind(g.channels, b.Descriptor()); err != nil {
			return nil, fmt.Errorf("app: bind email provider: %w", err)
		}
	}

	if cfg.ComposioAPIKey != "" {
		people, err := buildPeople(cfg, store)
		if err != nil {
			return nil, err
		}
		b, err := mailboxbind.New(mailboxbind.Deps{
			Store: store,
			Clock: clock,
			Config: mailboxbind.Config{
				APIKey:        cfg.ComposioAPIKey,
				WebhookSecret: cfg.ComposioWebhookSecret,
				AuthConfigIDs: cfg.ComposioAuthConfigIDs,
			},
			OnConnected: mailboxPhotoImporter(people, cfg.ComposioAPIKey, logger),
			Files:       g.files,
		})
		if err != nil {
			return nil, err
		}
		g.mailbox = b
		g.provisioners.Register(mailboxbind.ResourceType, mailboxbind.ProviderName, b.Provisioner())
		if err := provider.Bind(g.channels, b.Descriptor()); err != nil {
			return nil, fmt.Errorf("app: bind mailbox provider: %w", err)
		}
		// A connected Gmail is both the mailbox capability and a mailbox evidence
		// source; the source reads the same connection through the same credential
		// boundary the capability sends through.
		g.sourceAdapters.Register(source.KindGmail, b.SourceFactory(execution.NewResolver(store, cipher)))
	}

	// Phone registers only when BOTH the Retell key and the Telnyx key are
	// present: numbers are bought at Telnyx and driven through Retell, so a
	// partial set cannot place a single call and is a wiring error worth
	// failing on rather than half-registering.
	if cfg.RetellAPIKey != "" && cfg.TelnyxAPIKey != "" {
		b, err := phonebind.New(phonebind.Deps{
			Store: store, Cipher: cipher, Clock: clock, Provisioning: g.provisioning,
			Tools: activatedActionSpecs(cfg), Logger: logger,
			Config: phonebind.Config{
				RetellAPIKey:             cfg.RetellAPIKey,
				VoiceAgentID:             cfg.RetellAgentID,
				VoiceAgentVersion:        cfg.RetellAgentVersion,
				TelnyxAPIKey:             cfg.TelnyxAPIKey,
				TelnyxConnectionID:       cfg.TelnyxConnectionID,
				TelnyxMessagingProfileID: cfg.TelnyxMessagingProfileID,
				SIPTerminationURI:        cfg.SIPTerminationURI,
				SIPUsername:              cfg.SIPUsername,
				SIPPassword:              cfg.SIPPassword,
				PublicBaseURL:            cfg.PublicBaseURL,
			},
		})
		if err != nil {
			return nil, err
		}
		g.phone = b
		g.provisioners.Register(phonebind.ResourceType, phonebind.ProviderName, b.Provisioner())
		if err := provider.Bind(g.channels, b.Descriptor()); err != nil {
			return nil, fmt.Errorf("app: bind phone provider: %w", err)
		}
	} else if cfg.RetellAPIKey != "" {
		logger.Warn("phone provider not registered: Retell and Telnyx must both be configured")
	}

	// SMS needs only the Telnyx key: sends route from the org's ordered numbers
	// (attached to the messaging profile at order time) or an explicit from.
	if cfg.TelnyxAPIKey != "" {
		b, err := smsbind.New(smsbind.Config{
			Store:              store,
			TelnyxAPIKey:       cfg.TelnyxAPIKey,
			MessagingProfileID: cfg.TelnyxMessagingProfileID,
			Logger:             logger,
		})
		if err != nil {
			return nil, err
		}
		g.sms = b
		g.provisioners.Register(smsbind.ResourceType, smsbind.ProviderName, b.Provisioner())
		if err := provider.Bind(g.channels, b.Descriptor()); err != nil {
			return nil, fmt.Errorf("app: bind sms provider: %w", err)
		}
	}

	// Browser is runtime-ephemeral: no provisioner is registered because a
	// vendor session is compute that exists only while a run is being driven,
	// not a managed resource an entitlement grant creates.
	if cfg.SteelAPIKey != "" {
		var driverURL, driverToken string
		if cfg.BrowserDriver == config.BrowserDriverDOM {
			driverURL, driverToken = cfg.BrowserdURL, cfg.BrowserdToken
		}
		b, err := browserbind.New(browserbind.Deps{
			Store: store, Clock: clock,
			Config: browserbind.Config{
				SteelAPIKey:     cfg.SteelAPIKey,
				SteelBaseURL:    cfg.SteelBaseURL,
				DefaultModel:    cfg.BrowserModel,
				MaxSteps:        cfg.BrowserMaxSteps,
				MaxMinutes:      cfg.BrowserMaxMinutes,
				SessionMinutes:  cfg.BrowserSessionMinutes,
				AdvisoryDomains: cfg.BrowserAdvisoryDomain,
				Concurrency:     cfg.BrowserConcurrency,
				PerOrgCap:       entitlements.Addons["browser"].MaxConcurrentRuns,
				DriverURL:       driverURL,
				DriverToken:     driverToken,
			},
		})
		if err != nil {
			return nil, err
		}
		g.browser = b
		if err := provider.Bind(g.channels, b.Descriptor()); err != nil {
			return nil, fmt.Errorf("app: bind browser provider: %w", err)
		}
	}

	// Research is runtime-ephemeral like browser: no provisioner, because an Exa
	// call is compute, not a managed resource an entitlement grant creates.
	if cfg.ExaAPIKey != "" {
		b, err := researchbind.New(researchbind.Config{
			Store: store, Cipher: cipher,
			APIKey:  cfg.ExaAPIKey,
			BaseURL: cfg.ExaBaseURL,
		})
		if err != nil {
			return nil, err
		}
		g.research = b
		if err := provider.Bind(g.channels, b.Descriptor()); err != nil {
			return nil, fmt.Errorf("app: bind research provider: %w", err)
		}
		// The same Exa key that answers research.* actions backs the public-web
		// evidence source the resolver retrieves through.
		g.sourceAdapters.Register(source.KindPublicWeb, b.SourceFactory())
	}

	return g, nil
}

// buildExecutor assembles the production capability executor over this graph's
// channels. A graph with no bound provider has nothing to execute, so it returns
// a nil executor and the worker falls back to the refusing stand-in — a
// deployment with no keys still fails proposed actions honestly.
func (g *providerGraph) buildExecutor(store *storage.Store, artifacts *artifactstore.Store, cipher *secrets.Cipher, clock shadway.Clock, logger *slog.Logger, broker *protectedstore.Broker, policy admission.PolicyProvider, meter *admission.Meter) (agent.Executor, error) {
	if g.email == nil && g.mailbox == nil && g.phone == nil && g.sms == nil && g.browser == nil && g.research == nil {
		return nil, nil
	}
	// The broker materializes a protected disclosure at the execution boundary. It
	// is always built alongside the protected store, so the proxy can place a
	// value at its sink; a channel that never discloses one never calls it.
	proxy, err := channel.NewProxy(
		g.channels, execution.NewResolver(store, cipher),
		channel.WithProtectedMaterializer(broker),
	)
	if err != nil {
		return nil, fmt.Errorf("app: build channel proxy: %w", err)
	}
	// The admission controller folds the platform's rate and capacity limits into
	// the effect-intent transaction. It resolves against the shared effective policy
	// (the platform-default effect rate, tightened by any seeded per-org revision);
	// the store is the authoritative rate mechanism.
	controller := admission.NewController(policy, store)
	exec, err := execution.New(execution.Deps{
		Proxy: proxy, Store: store, Artifacts: ingestorOrNil(artifacts),
		Clock: clock, Logger: logger, Admission: controller, Meter: meter,
	})
	if err != nil {
		return nil, err
	}
	return exec, nil
}

// ingressTranslators returns the ingress translator of each bound provider,
// keyed by the provider name the {provider} path segment carries. A provider
// with no ingress half (no webhook secret configured) contributes nothing, so
// its /ingress path 404s rather than accepting deliveries it cannot verify.
func (g *providerGraph) ingressTranslators() map[string]provider.Translator {
	m := make(map[string]provider.Translator, 2)
	if g.email != nil {
		if d := g.email.Descriptor(); d.Translator != nil {
			m[d.Name] = d.Translator
		}
	}
	if g.mailbox != nil {
		if d := g.mailbox.Descriptor(); d.Translator != nil {
			m[d.Name] = d.Translator
		}
	}
	if g.phone != nil {
		if d := g.phone.Descriptor(); d.Translator != nil {
			m[d.Name] = d.Translator
		}
	}
	return m
}

// Converger returns the phone convergence loop for the API handlers and the
// worker's periodic sweep, or nil when the phone provider is not configured.
func (g *providerGraph) Converger() *phonebind.Converger {
	if g.phone == nil {
		return nil
	}
	return g.phone.Converger()
}

// phonePool returns the number-lifecycle port for the public resource endpoints,
// or nil when the phone provider is not configured.
func (g *providerGraph) phonePool() service.PhoneNumberPool {
	if g.phone == nil {
		return nil
	}
	return g.phone
}

// phoneBinding returns the phone binding for the inbound decision hook, or nil
// when the phone provider is not configured.
func (g *providerGraph) phoneBinding() *phonebind.Binding { return g.phone }

// numberShop adapts the phone binding's search, purchase and profile edits to
// the resources service.
type numberShop struct {
	binding *phonebind.Binding
}

func (n numberShop) SearchNumbers(ctx context.Context, areaCode, locality, kind string) ([]service.PhoneNumberOffer, error) {
	offers, err := n.binding.SearchNumbers(ctx, areaCode, locality, kind)
	if err != nil {
		return nil, err
	}
	out := make([]service.PhoneNumberOffer, len(offers))
	for i, o := range offers {
		out[i] = service.PhoneNumberOffer{E164: o.E164, Locality: o.Locality, Region: o.Region, Type: o.Type}
	}
	return out, nil
}

func (n numberShop) BuyNumber(ctx context.Context, orgID, mode string, p service.PhoneNumberPurchase, quota int) (storage.PhoneNumber, error) {
	return n.binding.BuyNumber(ctx, orgID, mode, phonebind.NumberPurchase{
		E164: p.E164, AreaCode: p.AreaCode, DisplayName: p.DisplayName,
	}, quota)
}

func (n numberShop) UpdateNumber(ctx context.Context, orgID, mode, id string, c service.PhoneNumberChange) (storage.PhoneNumber, error) {
	return n.binding.UpdateNumber(ctx, orgID, mode, id, phonebind.NumberChange{
		DisplayName: c.DisplayName, Default: c.Default, InboundMode: c.InboundMode, Greeting: c.Greeting,
	})
}

// voiceCatalog returns the voices a workspace can choose, or a nil interface
// when the phone provider is not configured.
func (g *providerGraph) voiceCatalog() service.VoiceCatalog {
	if g.phone == nil {
		return nil
	}
	return voiceCatalog{binding: g.phone}
}

// voiceCatalog adapts the phone binding's curated voices to the settings
// service.
type voiceCatalog struct {
	binding *phonebind.Binding
}

func (c voiceCatalog) Voices(ctx context.Context) ([]service.PhoneVoice, error) {
	voices, err := c.binding.Voices(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]service.PhoneVoice, len(voices))
	for i, v := range voices {
		out[i] = service.PhoneVoice{ID: v.ID, Name: v.Name, Gender: v.Gender, Description: v.Description, PreviewURL: v.PreviewURL}
	}
	return out, nil
}

func (voiceCatalog) Known(id string) bool { return phonebind.KnownVoice(id) }

func (voiceCatalog) Default() string { return phonebind.DefaultVoiceID }

// callMonitor returns the live-call controls, or a nil interface (never a typed
// nil) when the phone provider is not configured.
func (g *providerGraph) callMonitor() phone.Monitor {
	if g.phone == nil {
		return nil
	}
	return g.phone.Monitor()
}

// browserViewer returns the live view and replay port, or nil when the browser
// provider is not configured or its backend cannot show sessions.
func (g *providerGraph) browserViewer() browser.Viewer {
	if g.browser == nil {
		return nil
	}
	viewer, _ := g.browser.Sessions().(browser.Viewer)
	return viewer
}

// BuildProvisioningService assembles the managed-resource provisioning service
// with this binary's provider graph — the same graph the serving path builds —
// for the operator CLI. It is the one exported seam so `resources` commands drive
// the identical provisioners production does, never an ad hoc registry.
func BuildProvisioningService(cfg config.Config, store *storage.Store, cipher *secrets.Cipher, clock shadway.Clock, logger *slog.Logger) (*provisioning.Service, error) {
	graph, err := buildProviderGraph(cfg, store, cipher, clock, logger)
	if err != nil {
		return nil, err
	}
	return graph.provisioning, nil
}

// SyncManagedCatalog upserts the built-in capabilities for the configured
// managed providers into a tenant's catalog and enables the milestone's
// activated actions. It is idempotent and runs on entitlement grant, so a
// tenant's catalog reflects exactly what its granted add-ons can execute.
func SyncManagedCatalog(ctx context.Context, cfg config.Config, store *storage.Store, orgID, mode string) error {
	specs := managedCapabilitySpecs(cfg)
	if len(specs) == 0 {
		return nil
	}
	return service.SyncManagedCapabilities(ctx, store, orgID, mode, specs)
}

// syncEntitledCatalogs runs SyncManagedCatalog for every tenant with an active
// add-on. A catalog is otherwise synced only when an add-on is granted, so a
// provider configured after a workspace signed up (phone, turned on for
// production after its first workspaces) never reached that workspace's
// catalog, and the chat told people it couldn't call. Each sync is idempotent;
// one tenant failing is logged and the rest still sync, and boot never waits on
// a failure.
func syncEntitledCatalogs(ctx context.Context, cfg config.Config, store *storage.Store, logger *slog.Logger) {
	if len(managedCapabilitySpecs(cfg)) == 0 {
		return
	}
	tenants, err := store.EntitledTenants(ctx)
	if err != nil {
		logger.WarnContext(ctx, "sync managed catalogs: list tenants", "err", err)
		return
	}
	for _, t := range tenants {
		if err := SyncManagedCatalog(ctx, cfg, store, t.OrgID, t.Mode); err != nil {
			logger.WarnContext(ctx, "sync managed catalog", "org", t.OrgID, "mode", t.Mode, "err", err)
		}
	}
}

// admissionAddons resolves the add-ons every workspace gets: mailbox when
// SHADWAYD_ADMISSION_GRANT_MAILBOX is on, then SHADWAYD_ADMISSION_ADDONS. An
// add-on that provisions a resource at grant (email's sender, sms's) is
// refused, because admission grants in the database without provisioning. One
// this deployment has no provider for is dropped, so the chat never offers a
// service that can't run.
func admissionAddons(cfg config.Config, available func(string) bool, logger *slog.Logger) ([]string, error) {
	var out []string
	if cfg.AdmissionGrantMailbox {
		out = append(out, "mailbox")
	}
	for _, name := range cfg.AdmissionAddons {
		addon, ok := entitlements.Addons[name]
		switch {
		case !ok:
			return nil, fmt.Errorf("SHADWAYD_ADMISSION_ADDONS: unknown add-on %q", name)
		case addon.ProvisioningMode == entitlements.ModeSingletonAuto:
			return nil, fmt.Errorf("SHADWAYD_ADMISSION_ADDONS: %q provisions a resource when granted; grant it with shadwayd entitlements grant", name)
		case slices.Contains(out, name):
		case !available(name):
			logger.Warn("admission add-on has no provider in this deployment; not granting it", "addon", name)
		default:
			out = append(out, name)
		}
	}
	return out, nil
}

// grantAdmissionAddons gives every workspace the admission add-ons it has
// never held. Without it, an add-on added to the admission list (or a provider
// configured later) reached only workspaces admitted afterwards: production's
// first workspaces held only mailbox, so the chat refused to call or browse.
// A failure is logged and never blocks boot.
func grantAdmissionAddons(ctx context.Context, store *storage.Store, addons []string, logger *slog.Logger) {
	changed, err := store.GrantMissingAdmissionAddons(ctx, addons)
	if err != nil {
		logger.WarnContext(ctx, "grant admission add-ons", "err", err)
	}
	if len(changed) > 0 {
		logger.InfoContext(ctx, "granted admission add-ons to existing workspaces", "workspaces", len(changed), "addons", addons)
	}
}

// activatedActionSpecs flattens the managed catalog into the action specs whose
// execution is enabled this milestone — the universe a live call's tool manifest is
// offered from. Only activated actions can actually run, so advertising the rest
// would invite invocations the pipeline then denies.
func activatedActionSpecs(cfg config.Config) []shadway.ActionSpec {
	var specs []shadway.ActionSpec
	for _, managed := range managedCapabilitySpecs(cfg) {
		for _, name := range managed.Activate {
			if spec, ok := managed.Vocabulary.Spec(name); ok {
				specs = append(specs, spec)
			}
		}
	}
	return specs
}

// managedCapabilitySpecs gathers the catalog contributions of every configured
// managed provider. A provider with no key contributes nothing — its
// capabilities are not cataloged, matching the fail-closed bind rule.
func managedCapabilitySpecs(cfg config.Config) []service.ManagedCapabilitySpec {
	var specs []service.ManagedCapabilitySpec
	if cfg.ResendAPIKey != "" {
		specs = append(specs, service.ManagedCapabilitySpec{
			Vocabulary: emailbind.Vocabulary(), Activate: emailbind.ManagedActions(),
		})
	}
	if cfg.ComposioAPIKey != "" {
		specs = append(specs, service.ManagedCapabilitySpec{
			Vocabulary: mailboxbind.Vocabulary(), Activate: mailboxbind.ManagedActions(),
		})
	}
	if cfg.RetellAPIKey != "" && cfg.TelnyxAPIKey != "" {
		specs = append(specs, service.ManagedCapabilitySpec{
			Vocabulary: phonebind.Vocabulary(), Activate: phonebind.ManagedActions(),
		})
	}
	if cfg.TelnyxAPIKey != "" {
		specs = append(specs, service.ManagedCapabilitySpec{
			Vocabulary: smsbind.Vocabulary(), Activate: smsbind.ManagedActions(),
		})
	}
	if cfg.SteelAPIKey != "" {
		specs = append(specs, service.ManagedCapabilitySpec{
			Vocabulary: browserbind.Vocabulary(), Activate: browserbind.ManagedActions(),
		})
	}
	return specs
}

// ensureWebhookEndpoints reconciles each configured provider's platform webhook
// endpoint. It runs at worker startup (and on entitlement activation), so
// inbound deliveries reach this deployment without a manual dashboard step. A
// reconcile failure is returned; the caller logs and continues, since the
// endpoint converges on the next startup or grant.
func (g *providerGraph) ensureWebhookEndpoints(ctx context.Context) error {
	if g.email == nil {
		return nil
	}
	return g.email.EnsureWebhookEndpoint(ctx)
}

// shadwayAddressPlan labels the grant, as admission's own grants are
// labeled, so an operator can tell it from a sold plan.
const shadwayAddressPlan = "admission"

// grantShadwayAddress gives a workspace Shadway's own sending address, so a
// job whose owner has no inbox connected can still email. The grant
// provisions the address, so it goes through the entitlement service rather
// than the admission list. A workspace that holds or held it is left alone,
// so taking it away sticks.
func grantShadwayAddress(ctx context.Context, ents *entitlements.Service, store *storage.Store, orgID string, logger *slog.Logger) {
	_, err := store.GetEntitlement(ctx, orgID, "live", "email")
	if err == nil {
		return
	}
	if !errors.Is(err, storage.ErrNotFound) {
		logger.WarnContext(ctx, "read email add-on", "workspace_id", orgID, "err", err)
		return
	}
	if _, _, err := ents.Grant(ctx, orgID, "live", "email", shadwayAddressPlan, nil); err != nil {
		logger.WarnContext(ctx, "grant Shadway's address", "workspace_id", orgID, "err", err)
	}
}

// grantShadwayAddresses backfills Shadway's address to every workspace
// admitted before it was granted at sign-up. A failure is logged and never
// blocks boot.
func grantShadwayAddresses(ctx context.Context, ents *entitlements.Service, store *storage.Store, logger *slog.Logger) {
	orgs, err := store.OrganizationIDs(ctx)
	if err != nil {
		logger.WarnContext(ctx, "list workspaces for Shadway's address", "err", err)
		return
	}
	for _, org := range orgs {
		grantShadwayAddress(ctx, ents, store, org, logger)
	}
}

// receivedReader reads replies Resend received, or nil without the email
// binding. The nil is untyped so the reply reader sees no reader at all.
func (g *providerGraph) receivedReader() receivedReader {
	if g == nil || g.email == nil {
		return nil
	}
	return g.email
}
