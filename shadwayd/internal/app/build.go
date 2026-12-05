package app

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/protecteddata"
	"github.com/shadwayhq/shadway-runtime/providers/phone"

	clerkauth "github.com/shadwayhq/shadway-runtime/shadwayd/auth/clerk"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/actionsbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	accessadmission "github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/middleware"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingsync"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/browserbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/browserproxy"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	connsvc "github.com/shadwayhq/shadway-runtime/shadwayd/internal/connections"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/discovery"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/entitlements"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/epistemic"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/inbound"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ingressadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ingresshttp"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ingressinbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mailout"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/needview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/notify"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/phonebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/provisioning"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/release"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rulecheck"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rulehold"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signals"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signer"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/smsbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcecatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/threads"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/verifier"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/webhookdelivery"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/worker"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workgate"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workspacelimits"
	"github.com/shadwayhq/shadway-runtime/shadwayd/keys/gcpkms"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"
)

// App is the assembled service: the HTTP handler (when this process serves the API)
// and the durable worker (when it runs the loop), sharing one store. It is built by
// Build and driven by the command's serve loop.
type App struct {
	workGate     *workgate.Gate
	cfg          config.Config
	store        *storage.Store
	artifacts    *artifactstore.Store
	evidence     *epistemic.Writer
	handler      http.Handler
	closeStreams func()
	// streamWaker fans LISTEN/NOTIFY wakes out to open streams; nil in
	// worker-only mode or when its listener could not connect.
	streamWaker *streamWaker
	// wakeOutbox reaches the workers from an API-only process; control is the
	// worker's side of that channel. Exactly one is set, by run mode.
	wakeOutbox *wakeOutbox
	control    *controlPlane
	// ingressDrainer routes held webhook deliveries; worker side only.
	ingressDrainer *ingressinbox.Drainer
	worker         *worker.Worker
	// systemReadyPool is a tiny pool to the DBOS system database, used only by
	// /readyz. A worker whose system database is unreachable is not ready even when
	// the application database is fine. Non-nil only when the worker runs.
	systemReadyPool   *pgxpool.Pool
	mandateStarter    *mandateStarter
	maintenance       *maintenance
	billingExporter   *billingsync.Exporter
	billingSyncer     *billingsync.Syncer
	billingStop       *billingsync.StopSweep
	billingResume     *billingsync.ResumeSweep
	billingRentals    *billingsync.Rentals
	webhookDispatcher *webhookdelivery.Dispatcher
	notifier          *notify.Dispatcher
	approvalLoop      *notify.ApprovalLoop
	inboundRouter     *inbound.Router
	smsReconciler     *smsbind.Reconciler
	reconciler        *provisioning.Reconciler
	phoneSweeper      *phonebind.Sweeper
	recordingKeeper   *phonebind.RecordingKeeper
	// frames is the replay frames bucket (nil keeps none); frameKeeper ages
	// frames out with the worker.
	frames           objectstore.Store
	frameKeeper      *browserbind.FrameKeeper
	browserRunner    *browserbind.Runner
	classifier       classifier
	operationRunner  *operation.Runner
	operationSink    ingress.OperationSink
	operations       *operation.Service
	invocationRunner *operation.InvocationRunner
	liveRelease      *phonebind.LiveRelease
	browserProxy     *browserproxy.Proxy
	providers        *providerGraph
	// recipeDriver runs custom actions and automations on the operation
	// runner, alongside the provider drivers.
	recipeDriver *recipebind.Driver
	// requestDriver runs a job's requests for more reach: it asks a person
	// and signs the amendment they approve.
	requestDriver *actionsbind.RequestDriver
	// authorDrivers make the actions jobs ask for and the changes people ask
	// for.
	authorDrivers []operation.LoopDriver
	// holdDriver sends a job's message or call once the rule that stopped it
	// allows it.
	holdDriver *rulehold.Driver
	// mailDriver sends a job's scheduled emails when their time comes.
	mailDriver *mailout.Driver
	// mail is the email layer; inbound delivery events and replies update its
	// record.
	mail *mailout.Outbox
	// threads runs chat for the API. Its narrator starts with the app and its
	// running replies are interrupted at Stop. Nil when the process does not
	// serve the API.
	threads *threads.Service
	// discovery runs first-run reads in the API process, next to the
	// routes that start them.
	discovery *discovery.Service
	// keyProvider wraps and unwraps protected-data data keys. It is built and
	// validated at boot so a misconfigured KMS fails startup, not the first
	// disclosure. keyProviderClose is non-nil only for the gcpkms provider.
	keyProvider      protectedstore.KeyProvider
	keyProviderClose func() error
	// protectedStore is the isolated protected-data repository, opened on its own
	// pool. It backs the capture API and the per-task inventory. Always built (its
	// DSN falls back to the app database for a single-owner dev database), so it is
	// closed here on shutdown.
	protectedStore *protectedstore.Store
	// protectedBroker authorizes and materializes disclosures over protectedStore.
	// It is the resolver's authority for a protected param's reader set and the
	// execution boundary's source of the value. Built whenever protectedStore is.
	protectedBroker *protectedstore.Broker

	// meter accrues per-plane admission verdicts and provider-breaker state for
	// observability. It is shared by every admission call site and dumped
	// periodically by the wake service. Nil-safe throughout.
	meter *admission.Meter

	// admissionPolicy is the shared effective-policy provider every admission plane
	// resolves against: the platform-default envelope tightened by any seeded per-org
	// revision. Held so the wake service can drop a cache entry on a policy-change
	// signal (see the database-backed resolver's Invalidate).
	admissionPolicy admission.PolicyProvider

	log *slog.Logger

	// connections and connectorWatches back the Connections API and the
	// connector trigger loop; connectorLoop runs only with the worker.
	connections      *connsvc.Service
	connectorWatches *connsvc.Watches
	connectorLoop    *connsvc.Loop
}

// Build wires the whole service for the configured run mode. The model registry is
// passed in — the composition root registers the vendor drivers it ships, keeping
// their SDK dependencies out of every package but the command's — and becomes both
// the create path's model gate and the loop's driver source.
//
// The graph is constructed but NOT started; call Start once it is fully built, so a
// worker's recovery never races an unfinished wiring.
func Build(ctx context.Context, cfg config.Config, registry *modeldriver.Registry, guard protecteddata.Guard, logger *slog.Logger) (*App, error) {
	store, err := storage.NewWithPool(ctx, cfg.AppDatabaseURL, storage.PoolOptions{
		MaxConns: cfg.AppPoolSize(), MinConns: cfg.AppDBMinConns,
		MaxConnIdleTime: cfg.DBMaxConnIdleTime, MaxConnLifetime: cfg.DBMaxConnLifetime,
	})
	if err != nil {
		return nil, fmt.Errorf("app: open store: %w", err)
	}
	// Install the leak boundary before any write path is reachable. Every durable
	// sink on the store scans against it; the model drivers are wrapped separately
	// at the command's registry.
	store.UseGuard(guard)
	// Emit operation-need lifecycle events to the outbox, so the app is pushed when a
	// live operation raises a need it must answer and when one resolves.
	store.UseNeedEventProjector(needview.EventData)
	app := &App{cfg: cfg, store: store, log: logger}
	// Every loop that claims new work asks this first, so once a deploy names
	// a newer version this runtime finishes what it holds and takes no more.
	app.workGate = workgate.New(store, cfg.AppVersion, logger)

	// One meter, shared by every admission plane, so an operator reads all four
	// boundaries from one snapshot. It is soft and nil-safe, never part of a decision.
	meter := admission.NewMeter()
	app.meter = meter

	// One effective-policy provider serves every admission plane. It compiles the
	// platform-default envelope (the compute, effect, and edge ceilings) and, per
	// org and mode, tightens it with any seeded revision the database-backed
	// resolver returns; with no revision an org clears the platform defaults. The
	// same provider backs the compute, effect, and edge controllers below, so all
	// four planes read one coherent policy.
	admissionPolicy := buildAdmissionPolicy(cfg, store, systemClock{})
	app.admissionPolicy = admissionPolicy

	// Compute admission: every model call the registry serves is admitted against
	// the platform's per-org inference rate before it reaches a vendor. Every
	// inference site threads the task's tenant identity, so a call reaching the
	// decorator without one fails closed (computeFailClosed). See
	// docs/ADMISSION-DEPLOY.md.
	computeCtrl := admission.NewController(admissionPolicy, store).WithMeter(meter)

	// Provider circuit breaker: a soft, per-instance shield in front of each vendor's
	// credentials. It is disabled by default (a zero failure threshold yields a nil
	// registry whose methods are no-ops) and opts in through SHADWAYD_PROVIDER_BREAKER_*.
	// The compute chokepoint is the one provider call this composition root controls
	// today; the effect-side call and per-credential-account keying are activation
	// follow-ups. See docs/ADMISSION-DEPLOY.md.
	breaker := admission.NewBreakerRegistry(admission.BreakerConfig{
		FailureThreshold: cfg.Provider.BreakerFailureThreshold,
		BaseCooldown:     cfg.Provider.BreakerBaseCooldown,
		MaxCooldown:      cfg.Provider.BreakerMaxCooldown,
		Jitter:           cfg.Provider.BreakerJitter,
	}, time.Now, nil)
	admit := breakerAdmit(breaker, meter, computeAdmitFunc(computeCtrl, systemClock{}, computeFailClosed))

	connections, err := newModelConnections(cfg, store, guard)
	if err != nil {
		store.Close()
		return nil, err
	}
	connections.UseLogger(logger)
	managedVendors := managedModelVendors(registry)
	if err := enableCustomerModelVendors(cfg, registry); err != nil {
		store.Close()
		return nil, err
	}
	modelPolicies, err := newModelPolicies(store, managedVendors)
	if err != nil {
		store.Close()
		return nil, err
	}
	// Outermost runs first: admission, then the workspace model policy, then
	// credential selection, so a refused model never decrypts a key and a
	// customer-keys-only workspace never reaches the managed key.
	registry = modeldriver.SelectCredentials(registry, connections.Select)
	registry = modeldriver.EnforcePolicy(registry, modelPolicies.Check)
	registry = modeldriver.AdmitRegistry(registry, admit, breakerObserve(breaker, meter))
	app.classifier = newClassifier(cfg, registry, admit, breakerObserve(breaker, meter), logger)
	if cfg.ServesAPI() {
		if err := checkThreadModels(cfg, registry, logger); err != nil {
			store.Close()
			return nil, err
		}
	}

	sig, err := buildSigner(cfg)
	if err != nil {
		store.Close()
		return nil, err
	}
	var clock systemClock
	workspaceLimits, err := workspacelimits.New(workspacelimits.Config{Store: store, Now: clock.Now})
	if err != nil {
		store.Close()
		return nil, err
	}
	cipher, err := buildCipher(cfg)
	if err != nil {
		store.Close()
		return nil, err
	}

	keyProvider, keyProviderClose, err := buildKeyProvider(ctx, cfg, cipher)
	if err != nil {
		store.Close()
		return nil, err
	}
	app.keyProvider, app.keyProviderClose = keyProvider, keyProviderClose

	// The protected store opens its own pool as the protected role. Its DSN is the
	// dedicated protected database when configured, and falls back to the app
	// database for a single-owner dev/test setup (the boot probe already refused a
	// shared role under the live gcpkms provider). It is built before the worker so
	// the inventory port can bind it.
	protectedDSN := cfg.ProtectedDatabaseURL
	if protectedDSN == "" {
		protectedDSN = cfg.AppDatabaseURL
	}
	protectedStore, err := protectedstore.NewStore(ctx, protectedDSN, keyProvider, clock.Now)
	if err != nil {
		if keyProviderClose != nil {
			_ = keyProviderClose()
		}
		store.Close()
		return nil, fmt.Errorf("app: open protected store: %w", err)
	}
	app.protectedStore = protectedStore

	// The disclosure broker shares the isolated store and the same guard instance
	// the durable-sink and firewall boundaries use, so a value it materializes is
	// fingerprinted and recognized if it later escapes into a durable surface. The
	// guard is the concrete protected guard only when the plane is active; a nil
	// guard (the no-op boundary) leaves the broker's fingerprint backstop off, and
	// the structural guarantee stands regardless.
	brokerGuard, _ := guard.(*protectedstore.Guard)
	app.protectedBroker = protectedstore.NewBroker(protectedStore, brokerGuard)

	// The provider graph is constructed here, after the store and cipher exist —
	// the provisioners and channel bindings both need them, which is why the graph
	// cannot be a dependency-free value passed in by the command.
	graph, err := buildProviderGraph(cfg, store, cipher, clock, logger)
	if err != nil {
		store.Close()
		return nil, err
	}
	if app.connections, app.connectorWatches, err = newConnections(cfg, store, logger); err != nil {
		store.Close()
		return nil, err
	}
	app.providers = graph
	if graph != nil && graph.sms != nil {
		graph.sms.SetJudge(app.classifier.judge)
	}
	if app.recipeDriver, err = bindRecipes(store, app.connections, graph.channels, clock, logger); err != nil {
		store.Close()
		return nil, err
	}

	// The phone driver delivers an answered mid-call input need back into the live
	// call, opening the sealed value under the cipher. It is independent of the
	// invocation runtime, so it is wired here where the graph and cipher both exist.
	if graph.phone != nil {
		graph.phone.OperationDriver().SetInputDelivery(phonebind.NewLiveInputDelivery(store, cipher))
	}

	// The artifact store is shared by the executor (capability results), the
	// ingress recorder (inbound attachments), and the API (reads). Nil when no
	// object store is configured; each consumer then refuses artifact work.
	artifacts, err := BuildArtifactStore(cfg, store, clock)
	if err != nil {
		store.Close()
		return nil, err
	}
	app.artifacts = artifacts
	if artifacts != nil {
		graph.files.SetArtifacts(artifacts)
	}
	people, err := buildPeople(cfg, store)
	if err != nil {
		store.Close()
		return nil, err
	}
	// Call recordings live in the same bucket as artifacts, under their own
	// prefix; nil when no bucket is configured.
	recordings, err := BuildObjectStore(cfg)
	if err != nil {
		store.Close()
		return nil, err
	}
	app.frames, err = BuildFramesStore(cfg)
	if err != nil {
		store.Close()
		return nil, err
	}
	// The evidence writer is the one write path for evidence spans. Ingress
	// cites every received message through it.
	app.evidence = epistemic.NewWriter(store, excerpterOrNil(artifacts))

	admittedAddons, err := admissionAddons(cfg, func(addon string) bool {
		_, ok := graph.channels.Lookup(addon)
		return ok
	}, logger)
	if err != nil {
		store.Close()
		return nil, err
	}
	// The email layer also reads delivery events and replies and describes
	// emails to the API, which an API-only process does too. A worker
	// replaces it with one that sends.
	app.mail = mailout.New(nil, store, cipher, clock).WithFiles(graph.files).WithReader(newReplyReader(cfg.ComposioAPIKey, store, cipher, graph.receivedReader()))
	if cfg.RunsWorker() {
		// Grants first, so the catalog sync below covers what they added.
		grantAdmissionAddons(ctx, store, admittedAddons, logger)
		syncEntitledCatalogs(ctx, cfg, store, logger)
		// An approved reach request is a mandate amendment in the approver's
		// name. Starting runs and the creation-time model and capability
		// checks are not part of amending; sources are resolved because a
		// job's authority may carry them.
		amender := service.NewMandates(store, sig, registry, nil, clock,
			sourcecatalog.New(store, clock, sourcecatalog.Options{}), nil)
		app.requestDriver = actionsbind.NewRequestDriver(store, amender)
		if app.authorDrivers, err = authorDrivers(store, app.connections, registry, authorModel(cfg, registry), clock); err != nil {
			store.Close()
			return nil, err
		}
		disclosure := protectedbind.NewDisclosure(protectedStore, app.protectedBroker)
		executor, err := graph.buildExecutor(store, artifacts, cipher, clock, logger, app.protectedBroker, admissionPolicy, meter)
		if err != nil {
			store.Close()
			return nil, err
		}
		// A job's own messages and calls pass the workspace's rules on the way
		// out: one a rule asks about, or holds until an allowed hour, waits in
		// an operation the job works beside.
		if executor != nil {
			// Inside the rules: every email is recorded and waits a short time
			// so a person can edit or stop it, then leaves paced and signed
			// (docs/EMAIL.md). An email a rule held passes through here once a
			// person approves it.
			app.mail = mailout.New(executor, store, cipher, clock).WithFiles(graph.files).WithReader(newReplyReader(cfg.ComposioAPIKey, store, cipher, graph.receivedReader()))
			app.mailDriver = mailout.NewDriver(app.mail)
			executor = app.mail
			app.holdDriver = rulehold.NewDriver(store, executor)
			executor = rulehold.New(executor, store, rulecheck.New(store), clock)
		}
		w, err := worker.New(ctx, cfg, worker.Deps{
			Store: store, Signer: sig, Cipher: cipher, Registry: registry, Clock: clock, Logger: logger,
			Meter:              meter,
			PolicyInvalidate:   policyInvalidatorOf(admissionPolicy),
			Executor:           executor,
			Artifacts:          artifacts,
			Sources:            graph.sourceAdapters,
			ProtectedInventory: protectedbind.NewInventory(store, protectedStore),
			Disclosure:         disclosure,
			Judge:              app.classifier.judge,
		})
		if err != nil {
			store.Close()
			return nil, err
		}
		app.worker = w
		// Lazy pool (it does not dial until first use) so a system database that is
		// down at boot does not block startup; /readyz then reports not-ready until
		// it recovers. It only pings, so one connection is all it may hold.
		sysConfig, err := pgxpool.ParseConfig(cfg.SystemDatabaseURL)
		if err != nil {
			store.Close()
			return nil, fmt.Errorf("app: parse system database URL: %w", err)
		}
		sysConfig.MaxConns = 1
		sysPool, err := pgxpool.NewWithConfig(ctx, sysConfig)
		if err != nil {
			store.Close()
			return nil, fmt.Errorf("app: open system readiness pool: %w", err)
		}
		app.systemReadyPool = sysPool
		app.mandateStarter = newMandateStarter(store, w.Starter(), app.workGate, logger)
		// The reconciler shares the worker's lifecycle: managed-resource repair
		// is background work, and a deployment that runs no worker runs none.
		app.reconciler = provisioning.NewReconciler(graph.provisioning, provisioning.ReconcilerConfig{})
		// The phone convergence sweep shares the worker's lifecycle: it drives the
		// pool's drain/quarantine/reuse transitions in the background, and a
		// deployment that runs no worker (and no phone provider) runs none.
		if conv := graph.Converger(); conv != nil {
			app.phoneSweeper = phonebind.NewSweeper(conv, 0, logger)
		}
		// Recordings are copied and aged out in the background with the
		// worker; a deployment without the phone provider has none to keep.
		if graph.phone != nil {
			app.recordingKeeper = phonebind.NewRecordingKeeper(store, recordings, clock, logger)
			app.recordingKeeper.SetVendor(graph.phone.CallRecords())
		}
		// Replay frames age out with the worker, whether or not this
		// deployment still browses.
		if app.frames != nil {
			app.frameKeeper = browserbind.NewFrameKeeper(store, app.frames, clock, logger)
		}
		// The browser runner shares the worker's lifecycle: it drives leased
		// browser runs in the background and wakes their tasks through the same
		// scheduler the ingress waker uses. A deployment with no Steel key (no
		// browser binding) runs none.
		if b := graph.browser; b != nil {
			if err := app.buildBrowserRunner(b, store, sig, registry, clock, logger, disclosure, guard); err != nil {
				store.Close()
				return nil, err
			}
		} else {
			// No browser, but event-mode providers (phone) still need the operation
			// runtime and its effect guard for mid-call commitment gating. Build the
			// task guard and mandate authorizer over the signer so the phone driver
			// judges commitments against the live mandate. With no operation providers
			// at all this builds nothing.
			bg := newBrowserTaskGuard(store, sig, clock)
			if err := app.buildOperationRuntime(store, operationTaskGuard{inner: bg}, operationMandateAuthorizer{inner: bg}, nil, admissionPolicy, clock, logger); err != nil {
				store.Close()
				return nil, err
			}
		}
		// The invocation runtime runs live in-call actions a phone operation invokes
		// mid-flight. It is a sibling of the operation runner with its own concurrency
		// budget, so a burst of in-call actions never starves the durable loop. Phone
		// is its only source today; a deployment with no phone provider builds none.
		if graph.phone != nil {
			if err := app.buildInvocationRuntime(store, sig, registry, executor, disclosure, clock, logger); err != nil {
				store.Close()
				return nil, err
			}
		}
		// The control plane lets API-only processes reach this worker: it
		// delivers their outbox wakes and turns their start and kick notices into
		// immediate passes. The runners are read lazily; each may be absent.
		// Workers drain the ingress inbox whether or not this process's own edge
		// holds deliveries: an api instance may, and its deliveries route here.
		if err := app.buildIngressDrainer(store, logger); err != nil {
			store.Close()
			return nil, err
		}
		app.control = newControlPlane(store, logger, w.ApprovalWaker().WakeApproval)
		if app.ingressDrainer != nil {
			app.control.drainIngress = app.ingressDrainer.Kick
		}
		app.control.startRuns = app.mandateStarter.Kick
		app.control.kickCommands = func() {
			if app.operationRunner != nil {
				app.operationRunner.KickCommands()
			}
		}
		app.control.kickInvocations = func() {
			if app.invocationRunner != nil {
				app.invocationRunner.Kick()
			}
		}
		app.control.sweepOperations = func() {
			if app.operationRunner != nil {
				app.operationRunner.SweepNow()
			}
		}
		app.control.deliverOperationWakes = func() {
			if app.operationRunner != nil {
				app.operationRunner.DeliverWakesNow()
			}
		}
	} else {
		// API-only: no DBOS runtime here. Starts, wakes and runner kicks go
		// through the application database to the workers (see crossprocess.go).
		// The operation service is still built, without its runners, so answered
		// needs and operation-bound webhooks are recorded here and driven there.
		app.wakeOutbox = newWakeOutbox(store, logger)
		if event := eventDrivers(app.providers); graph.browser != nil || len(event) > 0 {
			bg := newBrowserTaskGuard(store, sig, clock)
			app.buildOperationService(store, operationTaskGuard{inner: bg}, operationMandateAuthorizer{inner: bg}, event, clock, logger,
				func() { app.wakeOutbox.kick(storage.OperationKickInvocations) },
				func() { app.wakeOutbox.kick(storage.OperationKickCommands) })
		}
	}

	ledger, payments, err := newBillingProviders(cfg)
	if err != nil {
		store.Close()
		return nil, err
	}
	billingService, err := service.NewBilling(store, ledger, payments, clock)
	if err != nil {
		store.Close()
		return nil, err
	}

	notifySender, notifyEmails := notificationEmail(cfg, clock.Now)
	if cfg.ServesAPI() {
		var clerkVerifier sessionauth.Verifier
		var clerkWebhookVerifier sessionauth.WebhookVerifier
		if cfg.ClerkJWTKey != "" {
			clerkVerifier, err = clerkauth.NewVerifier(cfg.ClerkJWTKey, cfg.ClerkAuthorizedParties)
			if err != nil {
				store.Close()
				return nil, fmt.Errorf("app: configure Clerk verifier: %w", err)
			}
		}
		if cfg.ClerkWebhookSigningSecret != "" {
			clerkWebhookVerifier, err = clerkauth.NewWebhookVerifier(cfg.ClerkWebhookSigningSecret)
			if err != nil {
				store.Close()
				return nil, fmt.Errorf("app: configure Clerk webhook verifier: %w", err)
			}
		}
		ingressHandler, err := app.buildIngressHandler(store, clock, logger, cfg.Edge.IngressProviderRPS)
		if err != nil {
			store.Close()
			return nil, err
		}
		smsInbound, err := newSMSInboundHandler(cfg, graph, store, clock, logger)
		if err != nil {
			store.Close()
			return nil, err
		}
		var phoneResources *service.PhoneResources
		if pool := graph.phonePool(); pool != nil {
			phoneResources = service.NewPhoneResources(store, pool, entitlements.Addons["phone"].ResourceQuota).
				WithShop(numberShop{binding: graph.phone})
		}
		var mailboxResources *service.MailboxResources
		if graph.mailbox != nil {
			mailboxResources = service.NewMailboxResources(service.MailboxResourcesDeps{
				Store: store, Provisioner: graph.provisioning, Clock: clock,
				SyncCatalog: func(ctx context.Context, orgID, mode string) error {
					return SyncManagedCatalog(ctx, cfg, store, orgID, mode)
				},
				Config: service.MailboxResourcesConfig{
					Providers:     slices.Sorted(maps.Keys(cfg.ComposioAuthConfigIDs)),
					ReturnOrigins: cfg.MailboxReturnURLOrigins,
				},
			})
		}
		ents := entitlements.NewService(entitlements.Deps{Store: store, Resources: graph.provisioning, Clock: clock, Logger: logger})
		if cfg.RunsWorker() && graph.email != nil {
			// Workspaces admitted before Shadway's address was granted at
			// sign-up get it once; the catalog sync then offers it to jobs.
			grantShadwayAddresses(ctx, ents, store, logger)
			syncEntitledCatalogs(ctx, cfg, store, logger)
		}
		addons := service.NewAddons(service.AddonsDeps{
			Store: store, Provisioner: graph.provisioning,
			Grant: func(ctx context.Context, orgID, mode, addon, plan string) error {
				_, _, err := ents.Grant(ctx, orgID, mode, addon, plan, nil)
				return err
			},
			End: func(ctx context.Context, orgID, mode, addon string) error {
				_, _, err := ents.End(ctx, orgID, mode, addon)
				return err
			},
			SyncCatalog: func(ctx context.Context, orgID, mode string) error {
				return SyncManagedCatalog(ctx, cfg, store, orgID, mode)
			},
			// An add-on is its capability family, so the family's bound
			// channel is exactly the deployment's ability to run it.
			Available: func(addon string) bool {
				_, ok := graph.channels.Lookup(addon)
				return ok
			},
			SelfServe: cfg.SelfServeAddons,
		})
		agentConverger, capabilityStatus := newPhoneCapabilities(graph, store)
		edgeAdmitter, softEdge := buildEdgeAdmission(cfg.Edge, store, admissionPolicy, meter)
		recipientService, err := newRecipientService(cfg, store, graph)
		if err != nil {
			return nil, err
		}
		billingLimits, err := service.NewBillingLimits(store, clock)
		if err != nil {
			return nil, err
		}
		var stripeHook, metronomeHook http.Handler
		if billingService.Configured() {
			stripeHook = billingWebhook(billingService, "stripe", logger)
			metronomeHook = billingWebhook(billingService, "metronome", logger)
		}
		var admissionHandler *accessadmission.Handler
		if cfg.AdmissionProxyKey != "" {
			mode := cfg.RegistrationMode
			if mode == "" {
				mode = "invite_only"
			}
			admissionHandler = &accessadmission.Handler{Store: store, Sessions: clerkVerifier.(accessadmission.IdentityVerifier),
				Email: func(ctx context.Context, userID string) (string, error) {
					return clerkauth.VerifiedPrimaryEmail(ctx, cfg.ClerkSecretKey, userID)
				},
				Name: func(ctx context.Context, userID string) (string, error) {
					return clerkauth.FullName(ctx, cfg.ClerkSecretKey, userID)
				},
				Send: accessadmission.ResendSender(cfg.ResendAPIKey, cfg.AdmissionEmailFrom),
				Config: accessadmission.Config{
					Mode: mode, SiteURL: cfg.AdmissionSiteURL, ProxyKey: cfg.AdmissionProxyKey, Admins: cfg.AdmissionAdmins,
					DefaultPlan: admissionPlan(cfg.AdmissionDefaultPlan), Addons: admittedAddons,
				},
				Logger: logger,
				SyncCatalog: func(ctx context.Context, orgID string) error {
					return SyncManagedCatalog(ctx, cfg, store, orgID, "live")
				},
			}
			if graph.email != nil {
				// Every workspace starts with Shadway's own address, so a job
				// can email before anyone connects an inbox.
				admissionHandler.OnAdmitted = func(ctx context.Context, orgID string) {
					grantShadwayAddress(ctx, ents, store, orgID, logger)
					if err := SyncManagedCatalog(ctx, cfg, store, orgID, "live"); err != nil {
						logger.WarnContext(ctx, "sync catalog after Shadway's address", "workspace_id", orgID, "err", err)
					}
				}
			}
		}
		notifications := notify.NewService(notify.ServiceConfig{
			Store: store, Sender: notifySender, Emails: notifyEmails, AppBaseURL: cfg.AppBaseURL, Now: clock.Now,
		})
		// An API-only deployment has no DBOS pool, so readiness checks only the app database.
		readyProbes := []func(context.Context) error{store.Ping}
		if app.systemReadyPool != nil {
			readyProbes = append(readyProbes, app.systemReadyPool.Ping)
		}
		// One LISTEN connection wakes every open event and thread stream this
		// process serves, in place of a one-second poll per stream. Built last
		// before the API so an earlier boot failure has nothing to unwind.
		app.streamWaker = newStreamWaker(store, logger)
		app.discovery = buildDiscovery(cfg, store, cipher, mailboxResources, registry, logger)
		apiDeps := APIDeps{
			Admission:            admissionHandler,
			ReadyProbes:          readyProbes,
			ClerkWebhookVerifier: clerkWebhookVerifier,
			Billing:              billingService,
			BillingLimits:        billingLimits,
			Recipients:           recipientService,
			ModelConnections:     connections,
			ModelPolicy:          modelPolicies,
			WorkspaceLimits:      workspaceLimits,
			Notifications:        notifications,
			ClerkVerifier:        clerkVerifier,
			BillingStripe:        stripeHook, BillingMetronome: metronomeHook,
			Store:              store,
			Clock:              clock,
			Logger:             logger,
			WebhookCipher:      cipher,
			Signer:             sig,
			Models:             registry,
			BrowserModels:      browserModelChecker{registry: registry},
			BrowserViewer:      graph.browserViewer(),
			CallMonitor:        graph.callMonitor(),
			VoiceCatalog:       graph.voiceCatalog(),
			CallRecordings:     recordings,
			BrowserFrames:      app.frames,
			Starter:            app.starter(),
			ApprovalWaker:      app.approvalWaker(),
			ConfigurationWaker: app.configurationWaker(store, clock, logger),
			LinkMembers:        linkMembers(cfg, store),
			ReplyDomain:        replyDomain(cfg),
			PersonNames:        personNames(cfg, clock.Now),
			Replies:            replyHandler(cfg),
			NeedAnswerer:       OperationNeedAnswerer(app.operations),
			OperationCanceler:  operationCanceler(app.operations),
			Ingress:            ingressHandler,
			PhoneInbound:       newPhoneInboundHandler(graph, clock, logger),
			SMSInbound:         smsInbound,
			PhoneCommit:        newPhoneCommitHandler(graph, app.operations, clock, logger),
			PhoneConsent:       newPhoneConsentHandler(graph, clock, logger),
			PhoneAction:        newPhoneActionHandler(graph, store, app.invocationRunner, app.liveRelease, clock, logger),
			PhoneRequestInput:  newPhoneRequestInputHandler(graph, store, clock, logger),
			PhoneResources:     phoneResources,
			MailboxResources:   mailboxResources,
			Emails: service.NewEmails(service.EmailsDeps{
				Store: store, Cipher: cipher, Outbox: app.mail, Provisioner: emailDomains(graph), Clock: clock,
			}),
			Discovery:            app.discovery,
			Addons:               addons,
			Artifacts:            artifacts,
			ArtifactMaxBytes:     cfg.ArtifactMaxBytes,
			People:               people,
			ProtectedStore:       app.protectedStore,
			ProtectedBroker:      app.protectedBroker,
			PublicWebAvailable:   graph.research != nil,
			AgentConverger:       agentConverger,
			CapabilityStatus:     capabilityStatus,
			EdgeAdmitter:         edgeAdmitter,
			SoftEdge:             softEdge,
			SSEMaxConnsPerOrg:    cfg.Edge.SSEMaxConnsPerOrg,
			SSEMaxConnsPerKey:    cfg.Edge.SSEMaxConnsPerKey,
			SSEMaxConnsTotal:     cfg.Edge.SSEMaxConnsTotal,
			StreamWaker:          app.streamWaker.Hub(),
			ThreadRelay:          app.streamWaker.ThreadRelay(store),
			Registry:             registry,
			ThreadModel:          cfg.ThreadModel,
			ThreadExecutionModel: cfg.ThreadExecutionModel,
			CORSAllowedOrigins:   cfg.CORSAllowedOrigins,
			Recipes: recipesService(store, app.connections, clock, service.WithRecipeWake(func() {
				// The runner is built after the API; a change asked for before
				// it exists waits for its first sweep.
				if app.operationRunner != nil {
					app.operationRunner.SweepNow()
				}
			})),
			Connections:      app.connections,
			ConnectorWatches: app.connectorWatches,
			Judge:            app.classifier.judge,
		}
		api := BuildAPI(apiDeps)
		app.handler, app.closeStreams, app.threads = api.Handler, api.CloseStreams, api.Threads
		if app.inboundRouter, err = app.buildInboundRouter(store, smsInbound, newMandatesService(apiDeps), clock, logger); err != nil {
			app.streamWaker.Close()
			store.Close()
			return nil, err
		}
		// The reconciler recovers texts whose webhooks Telnyx gave up on; it
		// runs wherever the router does, since what it records needs routing.
		if app.inboundRouter != nil {
			app.smsReconciler = graph.sms.NewReconciler(store, clock, logger)
		}
	} else {
		// A worker-only process still answers the probes, so Cloud Run can
		// start it and keep it alive; it serves nothing else.
		readyProbes := []func(context.Context) error{store.Ping}
		if app.systemReadyPool != nil {
			readyProbes = append(readyProbes, app.systemReadyPool.Ping)
		}
		app.handler = ProbeHandler(readyProbes)
	}
	if app.worker != nil {
		if app.connectorWatches != nil {
			app.connectorLoop = connsvc.NewLoop(app.connectorWatches, connectorTick)
		}
		var reconcileWebhooks func(context.Context) error
		if app.providers != nil {
			reconcileWebhooks = app.providers.ensureWebhookEndpoints
		}
		app.maintenance = newMaintenance(store, app.protectedStore, artifacts, reconcileWebhooks, logger)
		app.webhookDispatcher = webhookdelivery.New(store, cipher, clock, logger)
		app.notifier = notify.NewDispatcher(notify.DispatcherConfig{
			Store: store, Sender: notifySender, Emails: notifyEmails, Members: notificationMembers(cfg, store),
			AppBaseURL: cfg.AppBaseURL, Clock: clock, Logger: logger,
			Links: service.NewDecisionLinks(store, cipher, nil, nil, replyDomain(cfg)),
			Names: personNames(cfg, clock.Now),
		})
		app.approvalLoop = notify.NewApprovalLoop(notify.ApprovalLoopConfig{
			Store: store, Clock: clock, Logger: logger,
			Digests: store, Sender: notifySender, Emails: notifyEmails, Members: notificationMembers(cfg, store),
			AppBaseURL: cfg.AppBaseURL, DigestHourUTC: cfg.ApprovalDigestHourUTC,
			Decisions: service.DecisionExpirer{Store: store},
		})
		if billingService.Configured() {
			app.billingExporter = billingsync.NewExporter(store, ledger, logger)
			app.billingSyncer = billingsync.NewSyncer(store, ledger, payments, logger)
			app.billingRentals = billingsync.NewRentals(store, logger)
			if app.operations != nil {
				app.billingStop = billingsync.NewStopSweep(store, app.operations, logger)
			}
			// Resume needs only the store, the run starter and the clock; the
			// creation-time dependencies (sources, limits, capability checks) are
			// never consulted on a resume.
			resumer := service.NewMandates(store, sig, registry, app.worker.Starter(), clock, nil, nil)
			app.billingResume = billingsync.NewResumeSweep(store, resumer, logger)
		}
	}
	return app, nil
}

// buildEdgeAdmission wires the HTTP edge limiter over the shared effective-policy
// provider (whose platform defaults carry the per-org and per-key edge rates).
// Plan ceilings remain enabled when optional platform edge limiting is disabled.
func buildEdgeAdmission(cfg config.EdgeConfig, store *storage.Store, policy admission.PolicyProvider, meter *admission.Meter) (middleware.EdgeAdmitter, middleware.SoftEdgeConfig) {
	planAdmitter := &planEdgeAdmission{plans: store}
	if !cfg.Enabled {
		return planAdmitter, middleware.SoftEdgeConfig{}
	}
	admitter := admission.NewController(policy, store).WithMeter(meter)
	planAdmitter.operational = admitter
	soft := middleware.SoftEdgeConfig{
		Burst:        float64(cfg.SoftBurst),
		RefillPerSec: float64(cfg.SoftPerSecond),
		MaxKeys:      cfg.SoftMaxKeys,
	}
	return planAdmitter, soft
}

// buildIngressHandler assembles the provider webhook edge over the SDK ingress
// router. It returns a nil handler when no provider has an ingress half or
// nothing can wake a task — the /ingress path is then simply not mounted. Tasks
// are woken through the worker's runtime in-process, or through the wake outbox
// in an API-only process.
func (a *App) buildIngressHandler(store *storage.Store, clock shadway.Clock, logger *slog.Logger, providerRPS int) (http.Handler, error) {
	translators := a.providers.ingressTranslators()
	if len(translators) == 0 || a.ingressWaker() == nil {
		return nil, nil
	}
	router, err := a.buildIngressRouter(store)
	if err != nil {
		return nil, err
	}
	var inbox ingresshttp.Inbox
	if a.cfg.IngressAsync {
		inbox = ingressinbox.NewInbox(store)
	}
	return ingresshttp.New(ingresshttp.Deps{
		Router: router, Translators: translators, Clock: clock, Logger: logger, ProviderRPS: providerRPS,
		Inbox: inbox,
	})
}

// buildIngressDrainer assembles the worker's ingress inbox drainer over the
// same pipeline the edge routes inline with. A deployment with no webhook
// provider builds none.
func (a *App) buildIngressDrainer(store *storage.Store, logger *slog.Logger) error {
	if len(a.providers.ingressTranslators()) == 0 {
		return nil
	}
	router, err := a.buildIngressRouter(store)
	if err != nil {
		return err
	}
	a.ingressDrainer = ingressinbox.NewDrainer(store, router,
		ingressTenants{correlator: ingressadapt.NewCorrelator(store), store: store}, logger,
		ingressinbox.Config{
			Concurrency:  a.cfg.IngressDrainConcurrency,
			OrgPerSecond: float64(a.cfg.IngressOrgPerSecond),
		})
	return nil
}

// ingressTenants resolves the organization a held delivery would wake, for
// the drainer's per-tenant rate. It correlates exactly as the pipeline will.
type ingressTenants struct {
	correlator ingress.Correlator
	store      *storage.Store
}

func (t ingressTenants) Tenant(ctx context.Context, ev ingress.RawEvent) (string, error) {
	taskID, _, err := t.correlator.Correlate(ctx, ev.Capability, ev.CorrelationKeys)
	if err != nil || taskID == "" {
		return "", err
	}
	ref, err := t.store.TaskRef(ctx, taskID)
	if err != nil {
		return "", err
	}
	return ref.OrgID, nil
}

// buildIngressRouter assembles the SDK ingress pipeline: dedupe, correlate,
// record, wake. The webhook edge and the SMS router each hold one; the router
// is stateless, so the two share every port.
func (a *App) buildIngressRouter(store *storage.Store) (*ingress.Router, error) {
	router, err := ingress.New(ingress.Deps{
		Correlator: ingressadapt.NewCorrelator(store),
		Dedupe:     store,
		Recorder:   mailout.NewRecording(ingressadapt.NewRecorder(store, ingestorOrNil(a.artifacts), a.evidence), a.mail),
		Waker:      a.ingressWaker(),
		Operations: a.operationSink,
	})
	if err != nil {
		return nil, fmt.Errorf("app: build ingress router: %w", err)
	}
	return router, nil
}

// buildInboundRouter assembles the background router for inbound texts, or
// returns nil when inbound SMS is off (no SMS provider or no webhook key).
// jobs is the same mandate service the API serves, so a job the router
// reopens is compiled, limited, and signed exactly as an API change would be.
func (a *App) buildInboundRouter(store *storage.Store, smsInbound http.Handler, jobs *service.Mandates, clock shadway.Clock, logger *slog.Logger) (*inbound.Router, error) {
	if smsInbound == nil || a.ingressWaker() == nil {
		return nil, nil
	}
	deliverer, err := a.buildIngressRouter(store)
	if err != nil {
		return nil, err
	}
	recorder := ingressadapt.NewRecorder(store, ingestorOrNil(a.artifacts), a.evidence)
	notify := &inbound.NotifyStep{Store: store, Logger: logger}
	if a.cfg.SMSInboundAck && a.providers.sms != nil {
		notify.Ack = a.providers.sms
	}
	// Order is the routing contract: reopen a recent job with this contact,
	// then (once they exist) standing orders, then intake under the number's
	// agent, and last a person.
	media := smsbind.NewMediaFetcher(a.cfg.TelnyxAPIKey)
	steps := []inbound.Step{
		&inbound.ReopenStep{Jobs: jobs, Store: store, Recorder: recorder, Logger: logger, Media: media},
		&inbound.IntakeStep{Jobs: jobs, Store: store, Recorder: recorder, Clock: clock, Logger: logger, Media: media},
		notify,
	}
	if a.providers.sms != nil {
		a.providers.sms.SetJobControl(&inbound.Handoffs{Jobs: jobs, Store: store, Deliverer: deliverer, Clock: clock})
	}
	router, err := inbound.New(inbound.Config{Store: store, Deliverer: deliverer, Steps: steps, Media: media, Clock: clock, Logger: logger})
	if err != nil {
		return nil, fmt.Errorf("app: build inbound router: %w", err)
	}
	return router, nil
}

// buildBrowserRunner assembles the durable browser loop and its egress proxy.
// The runner wakes tasks through the worker's scheduler (the same wake the
// ingress router uses), stays subordinate to the live mandate via the task
// guard, and enforces domain restrictions through the proxy when configured.
func (a *App) buildBrowserRunner(b *browserbind.Binding, store *storage.Store, verifier shadway.Signer, registry *modeldriver.Registry, clock shadway.Clock, logger *slog.Logger, disclosure browserbind.ProtectedDisclosure, leak protecteddata.Guard) error {
	router, err := signals.New(store, a.worker.IngressWaker())
	if err != nil {
		return fmt.Errorf("app: build task signal router: %w", err)
	}

	var proxyAuth browserbind.ProxyAuthorizer
	if a.cfg.BrowserProxyAddr != "" && a.cfg.BrowserProxyPublicURL != "" {
		p, err := browserproxy.New(browserproxy.Config{
			Addr: a.cfg.BrowserProxyAddr, PublicURL: a.cfg.BrowserProxyPublicURL, Logger: logger,
		})
		if err != nil {
			return fmt.Errorf("app: build browser egress proxy: %w", err)
		}
		a.browserProxy = p
		proxyAuth = p
	}

	guard := newBrowserTaskGuard(store, verifier, clock)
	a.browserRunner = b.NewRunner(browserbind.RunnerDeps{
		Sessions:   b.Sessions(),
		Reasoner:   b.NewReasoner(registry),
		Signals:    router,
		Guard:      guard,
		Proxy:      proxyAuth,
		Disclosure: disclosure,
		Leak:       leak,
		Gate:       a.workGate,
		Logger:     logger,
	})

	// The operation runtime drives browser runs placed as durable operations
	// (root_operation_id set), and any event-mode operations (phone) the
	// deployment runs, alongside the legacy browser runner above. The browser loop
	// driver shares the session pool, reasoner, proxy, guard, and signal router
	// with the legacy path while the dual-write rollout retires it.
	browserDriver := b.NewOpDriver(browserbind.OpDriverDeps{
		Sessions: b.Sessions(), Pages: b.Pages(), Reasoner: b.NewReasoner(registry), Proxy: proxyAuth,
		Disclosure: disclosure, Leak: leak, Logger: logger,
		Judge: a.classifier.judge, Policy: a.classifier.policy,
		SessionMinutes: a.cfg.BrowserSessionMinutes, Frames: a.frames,
	})
	return a.buildOperationRuntime(store, operationTaskGuard{inner: guard}, operationMandateAuthorizer{inner: guard}, []operation.LoopDriver{browserDriver}, a.admissionPolicy, clock, logger)
}

// buildOperationRuntime assembles the shared operation runner and the ingest
// service the ingress tap folds events into. It registers the deployment's loop
// drivers (browser, passed in) and event drivers (phone, collected here), so one
// runtime advances every durable operation regardless of which providers are
// configured. A deployment with neither builds nothing.
func (a *App) buildOperationRuntime(store *storage.Store, guard operation.TaskGuard, mandates operation.MandateAuthorizer, loop []operation.LoopDriver, policy admission.PolicyProvider, clock shadway.Clock, logger *slog.Logger) error {
	event := eventDrivers(a.providers)
	if a.recipeDriver != nil {
		loop = append(loop, a.recipeDriver)
	}
	if a.requestDriver != nil {
		loop = append(loop, a.requestDriver)
	}
	loop = append(loop, a.authorDrivers...)
	if a.mailDriver != nil {
		loop = append(loop, a.mailDriver)
	}
	if a.holdDriver != nil {
		loop = append(loop, a.holdDriver)
	}
	if len(loop) == 0 && len(event) == 0 {
		return nil
	}
	router, err := signals.New(store, a.worker.IngressWaker())
	if err != nil {
		return fmt.Errorf("app: build operation signal router: %w", err)
	}
	// The answer path wakes the invocation runner (to resume an approved action) and
	// the command dispatcher (to speak a denied one into the call). Both runners are
	// built after this service, so the kicks read them lazily at call time rather than
	// capturing a nil now; a deployment without either falls back to its recovery sweep.
	svc, effectGuard := a.buildOperationService(store, guard, mandates, event, clock, logger,
		func() {
			if a.invocationRunner != nil {
				a.invocationRunner.Kick()
			}
		},
		func() {
			if a.operationRunner != nil {
				a.operationRunner.KickCommands()
			}
		})

	// Operation-internal effects are admitted against the same platform limits as
	// inline effects, over the same shared policy provider. See buildExecutor for
	// the inline side.
	admissionCtrl := admission.NewController(policy, store)
	runner, err := operation.NewRunner(operation.Deps{
		Store: store, Drivers: loop, EventDrivers: event, Signals: router,
		ChildRouter: svc,
		Guard:       guard, EffectGuard: effectGuard, Admission: admissionCtrl,
		Gate: a.workGate, Clock: clock, Logger: logger,
	}, operation.Config{Concurrency: a.cfg.OperationConcurrency, PerOrgCap: a.cfg.OperationOrgCap})
	if err != nil {
		return fmt.Errorf("app: build operation runner: %w", err)
	}
	a.operationRunner = runner
	return nil
}

// buildOperationService assembles the operation ingest service and the effect
// guard it shares with the runner, and installs the service as the app's
// operation sink and need answerer. kickInvocations and kickCommands wake the
// runners after an answered need; in an API-only process they notify workers.
func (a *App) buildOperationService(store *storage.Store, guard operation.TaskGuard, mandates operation.MandateAuthorizer, event []operation.EventDriver, clock shadway.Clock, logger *slog.Logger, kickInvocations, kickCommands func()) (*operation.Service, *operation.Guard) {
	// The effect guard gates each consequential effect (a mid-call commitment, a
	// browser commit, an action's write) against the live mandate and the
	// workspace's rules, read for every effect. Without a mandate authorizer it
	// is nil, and every guarded effect fails closed.
	var effectGuard *operation.Guard
	if mandates != nil {
		effectGuard = operation.NewGuard(mandates, clock).WithRules(rulecheck.New(store))
	}
	svc := operation.NewService(store,
		operation.WithClock(clock), operation.WithLogger(logger),
		operation.WithGuard(guard), operation.WithEffectGuard(effectGuard),
		operation.WithEventDrivers(event...),
		operation.WithInvocationKick(kickInvocations),
		operation.WithCommandKick(kickCommands))
	var phoneControl phone.LiveControl
	if a.providers.phone != nil {
		phoneControl = a.providers.phone.LiveControl()
	}
	a.operationSink = ingressadapt.NewOperationSink(store, svc, phoneControl)
	a.operations = svc
	return svc, effectGuard
}

// starter, approvalWaker and ingressWaker choose how this process reaches the
// durable runtime: directly when it hosts the worker, through the wake outbox
// when it is API-only. ingressWaker returns a nil interface when neither exists.
func (a *App) starter() service.Starter {
	if a.worker != nil {
		return a.worker.Starter()
	}
	return a.wakeOutbox
}

func (a *App) approvalWaker() service.ApprovalWaker {
	if a.worker != nil {
		return a.worker.ApprovalWaker()
	}
	return a.wakeOutbox
}

func (a *App) ingressWaker() ingress.Waker {
	switch {
	case a.worker != nil:
		return a.worker.IngressWaker()
	case a.wakeOutbox != nil:
		return a.wakeOutbox.IngressWaker()
	default:
		return nil
	}
}

// needAnswerer adapts the operation service to the API layer's narrow answer port.
// The API service seals the caller's input before it crosses this boundary, so the
// value arrives here already as opaque ciphertext.
type needAnswerer struct{ svc *operation.Service }

func (a needAnswerer) AnswerNeed(ctx context.Context, needID string, approve bool, actionDigest string, decision, inputCiphertext []byte) error {
	return a.svc.AnswerNeed(ctx, needID, operation.NeedAnswer{
		Approve: approve, ActionDigest: actionDigest, Decision: decision, InputCiphertext: inputCiphertext,
	})
}

// OperationNeedAnswerer wraps the operation service as the API layer's answer
// port, or returns a nil interface when no operation runtime is configured, so the
// answer path fails closed instead of holding a non-nil interface over a nil
// pointer. It is exported so an out-of-process composition (a conformance harness)
// can supply the same port over a store-only operation service.
func OperationNeedAnswerer(svc *operation.Service) service.NeedAnswerer {
	if svc == nil {
		return nil
	}
	return needAnswerer{svc: svc}
}

// operationCanceler keeps a missing operation runtime a nil interface, so the
// browser runs service falls back to the run row rather than calling nil.
func operationCanceler(svc *operation.Service) service.OperationCanceler {
	if svc == nil {
		return nil
	}
	return svc
}

// buildInvocationRuntime assembles the service and leased runner for live in-call
// actions. The service authorizes each action through the same pipeline the agent
// loop uses (compile with an untrusted live-dialogue baseline, gateway, requirements,
// executor); the runner leases queued invocations, drives each under a fenced lease,
// and settles it. The verifier and authority issuer mirror the worker's so a live
// action and a loop action are judged by one definition.
func (a *App) buildInvocationRuntime(store *storage.Store, sig shadway.Signer, registry *modeldriver.Registry, executor operation.ActionExecutor, disclosure runtimeadapt.ProtectedDisclosureBroker, clock shadway.Clock, logger *slog.Logger) error {
	verify, err := verifier.New(registry, service.NewModelSource(store), verifier.Config{})
	if err != nil {
		return fmt.Errorf("app: build invocation verifier: %w", err)
	}
	// The invocation service kicks the operation command dispatcher the instant it
	// enqueues a live-call delivery, so a settled result reaches the call without
	// waiting for the sweep. The operation runtime is built before this, so its runner
	// is available; a deployment without one falls back to the sweep.
	var commandKick func()
	if a.operationRunner != nil {
		commandKick = a.operationRunner.KickCommands
	}
	svc, err := operation.NewInvocationService(operation.InvocationDeps{
		Store:       store,
		Loader:      runtimeadapt.NewStore(store, sig),
		Compiler:    runtimeadapt.NewActionResolver(store, disclosure).WithJudge(a.classifier.judge),
		Executor:    executor,
		Verifier:    verify,
		Issuer:      runtimeadapt.NewAuthorityIssuer(sig),
		Clock:       clock,
		Logger:      logger,
		CommandKick: commandKick,
	}, operation.InvocationConfig{})
	if err != nil {
		return fmt.Errorf("app: build invocation service: %w", err)
	}
	runner, err := operation.NewInvocationRunner(operation.InvocationRunnerDeps{
		Store: store, Service: svc, Gate: a.workGate, Clock: clock, Logger: logger,
	}, operation.InvocationRunnerConfig{})
	if err != nil {
		return fmt.Errorf("app: build invocation runner: %w", err)
	}
	a.invocationRunner = runner

	// The controlled-declassification gate stands between a restricted lookup result
	// and the live call: it releases only the minimal fact the counterparty may hear,
	// deriving it privately (a trusted inference, never the live agent) when the raw
	// result is restricted. Both delivery paths resolve through it, so a result is
	// declassified by one definition wherever it leaves for the call.
	deriver, err := release.NewModelDeriver(registry, service.NewModelSource(store), release.DeriverConfig{})
	if err != nil {
		return fmt.Errorf("app: build release deriver: %w", err)
	}
	gate := release.New(release.Deps{
		Deriver:  deriver,
		Recorder: phonebind.NewReleaseRecorder(store),
		Logger:   logger,
	})
	a.liveRelease = phonebind.NewLiveRelease(gate, store)
	// The phone event driver's async delivery command declassifies through the same
	// gate; it is built before this, so inject the binding now.
	if a.providers != nil && a.providers.phone != nil {
		a.providers.phone.OperationDriver().SetLiveRelease(a.liveRelease)
	}
	return nil
}

// computeFailClosed is whether a model call with no admission identity is refused.
// It is true now that every inference site threads the task's tenant identity onto
// the context (the planner, the resolver's research and synthesis passes, the
// adversarial verifier, and the browser reasoner), so a call that reaches the
// decorator without one is a wiring bug rather than a legitimate unattributed call.
// A genuinely non-tenant platform inference must mark itself with
// admission.WithInternalCall. See docs/ADMISSION-DEPLOY.md.
const computeFailClosed = true

// breakerAdmit puts the provider circuit breaker in front of the compute-admission
// check: an open breaker defers the call under CodeProviderRateLimited before any
// tenant limit is consulted, so a healthy instance stops hammering a vendor that is
// already refusing. A nil breaker (the disabled default) delegates straight to next.
func breakerAdmit(breaker *admission.BreakerRegistry, meter *admission.Meter, next modeldriver.AdmitFunc) modeldriver.AdmitFunc {
	return func(ctx context.Context, req modeldriver.Request) (time.Duration, string, error) {
		provider := providerOf(req.Model)
		admitted, retryAt := breaker.Allow(provider, "")
		if !admitted {
			// A refusal means the breaker is open (or half-open holding), so the gauge
			// reflects it as shielded until a clean call resets it.
			meter.Breaker(provider, "", true)
			meter.Verdict(admission.PlaneProvider, admission.VerdictDefer)
			return time.Until(retryAt), admission.CodeProviderRateLimited, nil
		}
		return next(ctx, req)
	}
}

// breakerObserve feeds vendor outcomes back to the breaker. Only a vendor's own
// unhealth trips it: a rate limit or a transient outage counts as a failure (with
// the vendor's Retry-After when it gave one), a clean call resets it, and a caller's
// own bad request (auth, billing, invalid) is left out, since retrying elsewhere
// would not help and must not open the pool. A nil breaker makes this a no-op.
func breakerObserve(breaker *admission.BreakerRegistry, meter *admission.Meter) modeldriver.ObserveFunc {
	return func(_ context.Context, req modeldriver.Request, err error) {
		provider := providerOf(req.Model)
		if err == nil {
			breaker.RecordSuccess(provider, "")
			meter.Breaker(provider, "", false)
			return
		}
		switch modeldriver.ClassOf(err) {
		case modeldriver.ClassRateLimited, modeldriver.ClassTransient:
			var e *modeldriver.Error
			var retryAfter time.Duration
			if errors.As(err, &e) {
				retryAfter = e.RetryAfter
			}
			breaker.RecordFailure(provider, "", retryAfter)
		}
	}
}

// providerOf is the vendor prefix of a model id ("anthropic/claude-..." ->
// "anthropic"), the breaker's per-vendor key. A model with no prefix keys under its
// whole id, which is still a stable per-vendor bucket.
func providerOf(model string) string {
	vendor, _, ok := strings.Cut(model, "/")
	if !ok {
		return model
	}
	return vendor
}

// computeAdmitFunc builds the model-driver compute-admission decision from the
// controller. It reads the tenant identity the caller put on the context: an
// internal call is admitted; a tenant call is admitted against the per-org compute
// rate, a Defer becoming a retryAfter the decorator surfaces as a retriable
// rate-limited error; a call with no identity is admitted (fail open) unless
// failClosed, which refuses it as a wiring bug.
func computeAdmitFunc(ctrl *admission.Controller, clock shadway.Clock, failClosed bool) modeldriver.AdmitFunc {
	return func(ctx context.Context, req modeldriver.Request) (time.Duration, string, error) {
		if admission.IsInternalCall(ctx) {
			return 0, "", nil
		}
		id, ok := admission.IdentityFrom(ctx)
		if !ok {
			if failClosed {
				return 0, "", fmt.Errorf("app: model call has no admission identity")
			}
			return 0, "", nil
		}
		now := clock.Now()
		dec, err := ctrl.AdmitCompute(ctx, admission.Request{
			OrgID: id.OrgID, Mode: id.Mode, Plane: admission.PlaneCompute, Resource: req.Model,
			Scopes:      []admission.Scope{{Kind: admission.ScopeOrg, ID: id.OrgID}},
			OperationID: id.OperationID, Attempt: id.Attempt, Units: 1, Now: now,
		})
		if err != nil {
			return 0, "", err
		}
		switch dec.Verdict {
		case admission.VerdictDefer:
			retryAfter := dec.RetryAt.Sub(now)
			if retryAfter < 0 {
				retryAfter = 0
			}
			return retryAfter, dec.Code, nil
		case admission.VerdictDeny:
			// A hard compute ceiling: return a non-retriable error, not a rate-limited
			// one the backoff would spin on.
			return 0, "", fmt.Errorf("app: compute admission denied: %s", dec.Code)
		default:
			return 0, "", nil
		}
	}
}

// eventDrivers collects the event-mode operation drivers the deployment runs.
func eventDrivers(graph *providerGraph) []operation.EventDriver {
	var drivers []operation.EventDriver
	if graph != nil && graph.phone != nil {
		drivers = append(drivers, graph.phone.OperationDriver())
	}
	return drivers
}

// Handler is the HTTP handler. In worker-only mode it serves only the probes.
func (a *App) Handler() http.Handler { return a.handler }

// CloseStreams ends every open SSE stream. Register it with the HTTP server's
// shutdown hook: Shutdown waits for active handlers, and a connected stream
// would otherwise hold the drain until the deadline killed it. A no-op in
// worker-only mode.
func (a *App) CloseStreams() {
	if a.closeStreams != nil {
		a.closeStreams()
	}
}

// Start brings up the worker and the provisioning reconciler (if any). The HTTP
// server is run by the command; the worker must be started before it can adopt
// in-flight runs.
// gateLoops hands the work gate to every loop that claims new work. The
// operation, invocation, and browser runners and the run starter take it when
// built; these take it here, in one place, so a new loop is not missed for
// being built elsewhere.
func (a *App) gateLoops() {
	g := a.workGate
	if a.ingressDrainer != nil {
		a.ingressDrainer.UseGate(g)
	}
	if a.inboundRouter != nil {
		a.inboundRouter.UseGate(g)
	}
	if a.webhookDispatcher != nil {
		a.webhookDispatcher.UseGate(g)
	}
	if a.notifier != nil {
		a.notifier.UseGate(g)
	}
	if a.reconciler != nil {
		a.reconciler.UseGate(g)
	}
	if a.phoneSweeper != nil {
		a.phoneSweeper.UseGate(g)
	}
	if a.recordingKeeper != nil {
		a.recordingKeeper.UseGate(g)
	}
	if a.frameKeeper != nil {
		a.frameKeeper.UseGate(g)
	}
	if a.connectorLoop != nil {
		a.connectorLoop.UseGate(g)
	}
	if a.billingExporter != nil {
		a.billingExporter.UseGate(g)
	}
	if a.billingSyncer != nil {
		a.billingSyncer.UseGate(g)
	}
	if a.billingStop != nil {
		a.billingStop.UseGate(g)
	}
	if a.billingResume != nil {
		a.billingResume.UseGate(g)
	}
	if a.billingRentals != nil {
		a.billingRentals.UseGate(g)
	}
	if a.threads != nil {
		a.threads.UseGate(g)
	}
	if a.discovery != nil {
		a.discovery.UseGate(g)
	}
}

func (a *App) Start() error {
	// Read before any loop starts, so a runtime that boots after a newer
	// deploy never claims anything.
	a.workGate.Start(context.Background())
	a.gateLoops()
	if a.worker != nil {
		if err := a.worker.Start(); err != nil {
			return err
		}
	}
	if a.reconciler != nil {
		a.reconciler.Start()
	}
	if a.mandateStarter != nil {
		a.mandateStarter.Start()
	}
	if a.billingExporter != nil {
		a.billingExporter.Start()
	}
	if a.billingSyncer != nil {
		a.billingSyncer.Start()
	}
	if a.billingStop != nil {
		a.billingStop.Start()
	}
	if a.billingResume != nil {
		a.billingResume.Start()
	}
	if a.billingRentals != nil {
		a.billingRentals.Start()
	}
	if a.maintenance != nil {
		a.maintenance.Start()
	}
	if a.webhookDispatcher != nil {
		a.webhookDispatcher.Start()
	}
	if a.notifier != nil {
		a.notifier.Start()
	}
	if a.approvalLoop != nil {
		a.approvalLoop.Start()
	}
	if a.inboundRouter != nil {
		a.inboundRouter.Start()
	}
	if a.smsReconciler != nil {
		a.smsReconciler.Start()
	}
	if a.connectorLoop != nil {
		a.connectorLoop.Start()
	}
	if a.phoneSweeper != nil {
		a.phoneSweeper.Start()
	}
	if a.recordingKeeper != nil {
		a.recordingKeeper.Start()
	}
	if a.frameKeeper != nil {
		a.frameKeeper.Start()
	}
	if a.browserProxy != nil {
		if err := a.browserProxy.Start(); err != nil {
			return err
		}
	}
	if a.browserRunner != nil {
		a.browserRunner.Start()
	}
	if a.operationRunner != nil {
		a.operationRunner.Start()
	}
	if a.invocationRunner != nil {
		a.invocationRunner.Start()
	}
	if a.ingressDrainer != nil {
		a.ingressDrainer.Start()
	}
	if a.control != nil {
		a.control.Start()
	}
	if a.threads != nil {
		a.threads.Start()
	}
	if a.discovery != nil {
		a.discovery.StartRunner()
	}
	return nil
}

// Stop drains the background loops and closes the store. It is the reverse of
// Build: the reconciler and the durable runtime drain first (their steps still
// need the pool), then the pool closes.
//
// Every drain that can block shares the single deadline on ctx, so the whole
// shutdown fits one budget rather than summing a per-loop timeout across loops.
// When ctx is already past its deadline, each drain returns at once; the caller
// then exits and DBOS recovery resumes whatever did not finish.
func (a *App) Stop(ctx context.Context) {
	// Threads first: their replies call the mandate services and write to
	// the store, and each one still running is recorded as interrupted.
	if a.threads != nil {
		a.threads.Stop(ctx)
	}
	if a.discovery != nil {
		a.discovery.Stop()
	}
	a.streamWaker.Close()
	if a.billingExporter != nil {
		a.billingExporter.Stop()
	}
	if a.billingSyncer != nil {
		a.billingSyncer.Stop()
	}
	if a.billingStop != nil {
		a.billingStop.Stop()
	}
	if a.billingResume != nil {
		a.billingResume.Stop()
	}
	if a.billingRentals != nil {
		a.billingRentals.Stop()
	}
	if a.webhookDispatcher != nil {
		a.webhookDispatcher.Stop()
	}
	if a.notifier != nil {
		a.notifier.Stop()
	}
	if a.approvalLoop != nil {
		a.approvalLoop.Stop()
	}
	if a.smsReconciler != nil {
		a.smsReconciler.Stop()
	}
	if a.connectorLoop != nil {
		a.connectorLoop.Stop()
	}
	if a.inboundRouter != nil {
		a.inboundRouter.Stop()
	}
	if a.maintenance != nil {
		a.maintenance.Stop()
	}
	if a.control != nil {
		a.control.Stop()
	}
	if a.ingressDrainer != nil {
		a.ingressDrainer.Stop()
	}
	if a.mandateStarter != nil {
		a.mandateStarter.Stop()
	}
	if a.phoneSweeper != nil {
		a.phoneSweeper.Stop()
	}
	if a.recordingKeeper != nil {
		a.recordingKeeper.Stop()
	}
	if a.frameKeeper != nil {
		a.frameKeeper.Stop()
	}
	if a.browserRunner != nil {
		if err := a.browserRunner.Stop(ctx); err != nil {
			a.log.Warn("app: browser runner drain", "err", err)
		}
	}
	if a.invocationRunner != nil {
		if err := a.invocationRunner.Stop(ctx); err != nil {
			a.log.Warn("app: invocation runner drain", "err", err)
		}
	}
	if a.operationRunner != nil {
		if err := a.operationRunner.Stop(ctx); err != nil {
			a.log.Warn("app: operation runner drain", "err", err)
		}
	}
	if a.browserProxy != nil {
		_ = a.browserProxy.Stop(ctx)
	}
	if a.reconciler != nil {
		a.reconciler.Stop()
	}
	if a.worker != nil {
		a.worker.Stop()
	}
	a.workGate.Stop()
	if a.systemReadyPool != nil {
		a.systemReadyPool.Close()
	}
	if a.keyProviderClose != nil {
		if err := a.keyProviderClose(); err != nil {
			a.log.Warn("app: close key provider", "err", err)
		}
	}
	if a.protectedStore != nil {
		a.protectedStore.Close()
	}
	a.store.Close()
}

// checkThreadModels refuses a boot whose chat model the registry cannot call.
// The OpenRouter driver refuses models missing from its catalog or allowlist,
// so an unlisted model would otherwise surface as every reply failing. With no
// chat model, threads stay readable and replies are off, which is said once
// here rather than discovered on the first message.
func checkThreadModels(cfg config.Config, registry *modeldriver.Registry, logger *slog.Logger) error {
	if cfg.ThreadModel == "" {
		logger.Info("threads: replies disabled; set SHADWAYD_THREAD_MODEL to enable chat")
		return nil
	}
	for _, m := range []struct{ env, model string }{
		{"SHADWAYD_THREAD_MODEL", cfg.ThreadModel},
		{"SHADWAYD_THREAD_EXECUTION_MODEL", cfg.ThreadExecutionModel},
		{"SHADWAYD_AUTHOR_MODEL", authorModel(cfg, registry)},
	} {
		if !registry.SupportsFeatures(m.model, modeldriver.FeatureTools) {
			return fmt.Errorf("app: %s %q cannot be called here: register its vendor and allowlist it with tools (for OpenRouter, SHADWAYD_OPENROUTER_MODEL_FEATURES)", m.env, m.model)
		}
	}
	logger.Info("threads: chat enabled", "model", cfg.ThreadModel, "execution_model", cfg.ThreadExecutionModel, "author_model", authorModel(cfg, registry))
	return nil
}

// defaultAuthorModel is the strongest DeepSeek model, which writes actions
// when it is allowlisted and no author model is set. The pinned snapshot keeps
// a new release from changing how actions are written unannounced.
const defaultAuthorModel = "openrouter/deepseek/deepseek-v4-pro-0813"

// authorModel is the model that writes and changes actions: its own when one
// is set, else DeepSeek V4 Pro when it can be called with tools, else the
// chat model.
func authorModel(cfg config.Config, registry *modeldriver.Registry) string {
	switch {
	case cfg.AuthorModel != "":
		return cfg.AuthorModel
	case cfg.ThreadModel != "" && registry != nil && registry.SupportsFeatures(defaultAuthorModel, modeldriver.FeatureTools):
		return defaultAuthorModel
	}
	return cfg.ThreadModel
}

// systemClock is the production clock: real wall time. Tests inject their own so
// they can advance time deterministically; nothing else in the service reads the
// clock directly, which is what makes the time-travel suites possible.
type systemClock struct{}

var _ shadway.Clock = systemClock{}

func (systemClock) Now() time.Time { return time.Now().UTC() }

func buildSigner(cfg config.Config) (shadway.Signer, error) {
	key, err := signer.ParseSeed(cfg.SigningSeed)
	if err != nil {
		return nil, fmt.Errorf("app: parse signing seed: %w", err)
	}
	sig, err := signer.New(cfg.SigningKeyID, map[string]ed25519.PrivateKey{cfg.SigningKeyID: key})
	if err != nil {
		return nil, fmt.Errorf("app: build signer: %w", err)
	}
	return sig, nil
}

// browserModelChecker adapts the model registry's feature check to the agent
// service's browser-model gate: a browser reasoner must take screenshots in and
// propose tool calls out.
type browserModelChecker struct {
	registry *modeldriver.Registry
}

func (c browserModelChecker) SupportsBrowserModel(model string) bool {
	return c.registry.SupportsFeatures(model, modeldriver.FeatureVision, modeldriver.FeatureTools)
}

func buildCipher(cfg config.Config) (*secrets.Cipher, error) {
	raw, err := base64.StdEncoding.DecodeString(cfg.WebhookMasterKey)
	if err != nil {
		return nil, fmt.Errorf("app: decode webhook master key: %w", err)
	}
	cipher, err := secrets.NewCipher(raw)
	if err != nil {
		return nil, fmt.Errorf("app: build webhook cipher: %w", err)
	}
	return cipher, nil
}

// localKEKVersion is the KEK version the local key provider wraps under. It is a
// fixed label because a local deployment has one master key; rotating it is a
// key swap, not a version bump the store tracks.
const localKEKVersion = "v1"

// buildKeyProvider constructs the protected-data key provider the config selects.
// The local provider wraps data keys under the webhook cipher and refuses live
// data; the gcpkms provider wraps them in Cloud KMS and protects both modes. The
// returned closer is non-nil only for gcpkms, whose gRPC client must be closed on
// shutdown.
func buildKeyProvider(ctx context.Context, cfg config.Config, cipher *secrets.Cipher) (protectedstore.KeyProvider, func() error, error) {
	switch cfg.ProtectedKeyProvider {
	case "gcpkms":
		kp, err := gcpkms.New(ctx, cfg.ProtectedKMSKey)
		if err != nil {
			return nil, nil, fmt.Errorf("app: build gcpkms key provider: %w", err)
		}
		return kp, kp.Close, nil
	default:
		return protectedstore.NewLocalKeyProvider(localKEKVersion, cipher), nil, nil
	}
}

// admissionPlan maps the validated config value to the plan admission
// activates; "none" deliberately activates no plan.
func admissionPlan(value string) billingplan.Name {
	if value == "none" {
		return ""
	}
	return billingplan.Name(value)
}

// emailDomains is what sets up a workspace's own sending domain, or nil when
// this deployment has no email provider to send through.
func emailDomains(graph *providerGraph) service.EmailProvisioner {
	if graph.email == nil || graph.provisioning == nil {
		return nil
	}
	return graph.provisioning
}
