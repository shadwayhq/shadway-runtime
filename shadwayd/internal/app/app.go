// Package app is the composition root: it wires the concrete pieces — storage,
// the services, the handlers, the middleware — into the one HTTP handler the
// server runs. Nothing here makes policy; it only connects. Keeping the wiring
// in one place is what lets every other package depend on interfaces and stay
// testable in isolation.
package app

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/browser"
	"github.com/shadwayhq/shadway-runtime/providers/phone"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelconnections"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelpolicy"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/notify"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipients"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workspacelimits"
	"github.com/shadwayhq/shadway-runtime/shadwayd/sessionauth"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/answerlinks"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/clerkingress"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/handlers"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/middleware"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/replies"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/sse"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/artifactstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connections"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/discovery"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/protectedstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ruleproposals"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rulewriter"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcecatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/threads"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/wakehub"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// Timeouts and windows the HTTP edge runs with. These are deliberately explicit
// constants here rather than scattered literals; configuration can override them
// later, but the wiring reads plainly.
const (
	requestTimeout        = 30 * time.Second
	idempotencyStaleAfter = 60 * time.Second
)

// APIDeps are the collaborators the HTTP edge is built over. The store and cipher
// are infrastructure; the signer, model checker, and starter are what the mandate
// create path needs — the signer makes authority tamper-evident, the model checker
// gates the agent's model, and the starter runs the durable loop. In production the
// starter is the DBOS worker; a test supplies a fake so the HTTP path can be
// exercised without an engine.
type APIDeps struct {
	// ConfigurationWaker wakes a running job when the person changes its
	// instructions. Nil leaves the job to see the change on its next wake.
	ConfigurationWaker service.ConfigurationWaker
	Billing            *service.Billing
	BillingLimits      *service.BillingLimits
	Recipients         *recipients.Service
	ModelConnections   *modelconnections.Service
	// ModelPolicy backs /v1/models and /v1/model_policy and restricts agent
	// models. Nil leaves those endpoints unavailable and agent models
	// unrestricted.
	ModelPolicy *modelpolicy.Service
	// WorkspaceLimits backs /v1/workspace_limits and constrains every mandate
	// authority. Nil leaves the endpoints unavailable and mandates unconstrained
	// by workspace limits.
	WorkspaceLimits *workspacelimits.Service
	// Notifications backs /v1/notification_preferences. Nil leaves those
	// endpoints unavailable.
	Notifications *notify.Service
	ClerkVerifier sessionauth.Verifier
	Store         *storage.Store
	Clock         shadway.Clock

	// ReadyProbes are the checks /readyz runs, in order; the first failure makes the
	// endpoint report not-ready. Empty falls back to a single Store ping, so a caller
	// that wires nothing keeps the plain app-database readiness check. A both-mode
	// deployment adds a DBOS system-database ping here.
	ReadyProbes   []func(context.Context) error
	Logger        *slog.Logger
	WebhookCipher *secrets.Cipher
	Signer        shadway.Signer
	Models        service.ModelChecker
	Starter       service.Starter
	ApprovalWaker service.ApprovalWaker
	// LinkMembers rechecks that an answer link's person is still in the
	// workspace. Nil skips the check (no identity provider configured).
	LinkMembers service.Members
	// ReplyDomain is where replies to question emails arrive; empty when
	// replies are not read (see config.ReplyDomain).
	ReplyDomain string
	// Replies reads replies to question emails; nil when they are not
	// configured. Its Links and Logger are filled here.
	Replies *replies.Handler
	// PersonNames finds a person's name from their sign-in id, for pages
	// outside people see. Nil names the workspace instead.
	PersonNames func(ctx context.Context, userID string) (string, error)

	// NeedAnswerer folds an operation-need answer into its operation. Nil when no
	// operation runtime is configured; the /v1/needs/{id}/answer path then reports
	// the capability is unavailable rather than dropping the answer.
	NeedAnswerer service.NeedAnswerer

	// OperationCanceler stops a browser run driven as an operation. Nil when
	// no operation runtime is configured; Stop then marks the run row only.
	OperationCanceler service.OperationCanceler

	// BrowserModels gates a configured browser reasoning model on the registry's
	// vision + tool-use support. Nil when the deployment cannot drive one.
	BrowserModels service.BrowserModelChecker

	// BrowserViewer serves browser runs' live views and replays. Nil when the
	// browser provider is not configured; those endpoints then answer that
	// viewing is unavailable.
	BrowserViewer browser.Viewer

	// CallMonitor carries a person's live-call controls (listen, take over,
	// end, notes) to the calling provider. Nil when the phone provider is not
	// configured; those endpoints then answer that calls are unavailable.
	CallMonitor phone.Monitor

	// VoiceCatalog lists the voices a workspace can choose for its calls. Nil
	// without the phone provider; the settings then offer none.
	VoiceCatalog service.VoiceCatalog

	// CallRecordings is the bucket call recordings are kept in. Nil when no
	// object store is configured; recordings then stay unavailable.
	CallRecordings objectstore.Store
	// BrowserFrames is the replay frames bucket. Nil when frames are not kept.
	BrowserFrames objectstore.Store

	// PhoneResources backs the /v1/resources/phone endpoints. Nil when the phone
	// provider is not configured; the handlers then answer "no such number".
	PhoneResources *service.PhoneResources

	// MailboxResources backs the /v1/resources/mailbox endpoints. Nil when the
	// mailbox provider is not configured.
	MailboxResources *service.MailboxResources
	// Emails backs the email endpoints: a job's emails, batches, settings,
	// sending addresses, domains, the do-not-email list and signatures.
	Emails *service.Emails
	// Discovery backs /v1/discovery, the first-run read that suggests jobs
	// on Home. Nil leaves the routes unmounted.
	Discovery *discovery.Service

	// Addons backs the /v1/addons endpoints.
	Addons *service.Addons

	// Artifacts backs the /v1/artifacts endpoints. Nil when no object store is
	// configured; the handlers then answer "capability unavailable".
	Artifacts        *artifactstore.Store
	ArtifactMaxBytes int64

	// People backs the /v1/people endpoints.
	People *service.People

	// ProtectedStore backs the /v1/protected endpoints. Nil leaves those handlers
	// as the not-implemented stubs, so a deployment without a protected pool does
	// not expose a half-wired capture surface.
	ProtectedStore  *protectedstore.Store
	ProtectedBroker *protectedstore.Broker

	// PublicWebAvailable is true when a web search vendor is configured. It
	// decides whether each organization's public web source is active or
	// requires_action.
	PublicWebAvailable bool

	// AgentConverger and CapabilityStatus give the agent path its managed-capability
	// convergence and readiness. Both nil when no managed provider needs them.
	AgentConverger   service.AgentConverger
	CapabilityStatus service.CapabilityStatusReader

	// Ingress is the provider webhook edge, mounted at POST /ingress/{provider}
	// beside /healthz. Nil in a deployment with no ingress-capable provider; the
	// path is then simply absent.
	Ingress          http.Handler
	BillingStripe    http.Handler
	BillingMetronome http.Handler

	// PhoneInbound is Retell's synchronous inbound-call decision hook, mounted at
	// POST /ingress/phone/inbound (a more specific route than /ingress/{provider}).
	// Nil when the phone provider is not configured.
	PhoneInbound http.Handler

	// SMSInbound is Telnyx's messaging webhook, mounted at POST /ingress/sms. It
	// verifies and records each text; routing happens after the response. Nil
	// when SMS or its webhook key is not configured.
	SMSInbound http.Handler

	// PhoneCommit is Retell's synchronous shadway_commit custom-function hook,
	// mounted at POST /ingress/phone/commit. It gates a mid-call commitment through
	// the effect guard. Nil when the phone provider or operation runtime is absent.
	PhoneCommit http.Handler
	// PhoneConsent is the shadway_record_consent custom-function hook, mounted
	// at POST /ingress/phone/consent. Nil without the phone provider.
	PhoneConsent http.Handler

	// PhoneAction is Retell's synchronous shadway_action custom-function hook,
	// mounted at POST /ingress/phone/action. It runs a live in-call action through
	// the invocation runtime. Nil when the phone provider or invocation runner is
	// absent.
	PhoneAction http.Handler

	// PhoneRequestInput is Retell's synchronous shadway_request_input custom-function
	// hook, mounted at POST /ingress/phone/request_input. It opens a mid-call input
	// need the app answers. Nil when the phone provider is absent.
	PhoneRequestInput http.Handler

	// StreamPoll and StreamHeartbeat override the event stream's pacing; zero
	// selects the production defaults. Tests shorten them.
	StreamPoll      time.Duration
	StreamHeartbeat time.Duration
	// StreamWaker wakes event and thread streams from the process's
	// LISTEN/NOTIFY hub. Nil leaves them polling every second.
	StreamWaker *wakehub.Hub
	// ThreadRelay carries live reply events to thread streams other API
	// processes serve. Nil keeps them in this process.
	ThreadRelay threads.Relay

	// EdgeAdmitter is the authoritative post-auth edge limit. Nil leaves the org
	// limiter out of the chain, so a deployment (or a test) with no admission
	// controller wired serves without it.
	EdgeAdmitter         middleware.EdgeAdmitter
	Admission            *admission.Handler
	ClerkWebhookVerifier sessionauth.WebhookVerifier

	// SoftEdge sizes the pre-auth in-process flood shield. A zero MaxKeys leaves it
	// out of the chain.
	SoftEdge middleware.SoftEdgeConfig

	// SSEMaxConns* cap concurrent event streams per org, per key, and per instance.
	// Zero on any dimension leaves it unlimited.
	SSEMaxConnsPerOrg int
	SSEMaxConnsPerKey int
	SSEMaxConnsTotal  int

	// Registry is the decorated model registry. With ThreadModel it backs
	// chat; a nil registry or an empty ThreadModel leaves threads readable
	// but unable to reply or narrate. ThreadExecutionModel is the model the
	// jobs a thread starts run on when the workspace names no default.
	Registry             *modeldriver.Registry
	ThreadModel          string
	ThreadExecutionModel string
	// ThreadLimits overrides the thread service's pacing and capacity; zero
	// fields keep the defaults. Tests shorten them.
	ThreadLimits threads.Limits

	// CORSAllowedOrigins are the exact browser origins that may call /v1/*
	// directly. Empty allows none.
	CORSAllowedOrigins []string

	// Recipes backs custom actions and automations. Nil builds the use-cases
	// without a recipe runtime: drafts and publishing work, and published
	// recipes stay unavailable to run.
	Recipes *service.Recipes
	// Connections backs the Connections endpoints and the OAuth callback;
	// ConnectorWatches receives connector webhook deliveries at
	// POST /ingress/connectors/{hook}. Nil leaves them unavailable.
	Connections      *connections.Service
	ConnectorWatches *connections.Watches
	// Judge answers the builder's mapping and safety-default questions. Nil
	// leaves the builder's own values standing, each shown as a question.
	Judge shadway.Judge
}

// API is the assembled HTTP edge.
type API struct {
	Handler http.Handler
	// CloseStreams ends every open event and thread stream; register it with
	// the HTTP server's shutdown hook so a graceful drain is not held open by
	// connected clients.
	CloseStreams func()
	// Threads runs chat. Its background loops start with Start and its
	// running replies end with Stop. Nil when it could not be built.
	Threads *threads.Service
}

// newMandatesService builds the mandate use-cases from the API's deps. The API
// and the inbound router each call it, so both compile and sign authority the
// same way.
func newMandatesService(d APIDeps) *service.Mandates {
	catalog := sourcecatalog.New(d.Store, d.Clock, sourcecatalog.Options{PublicWebAvailable: d.PublicWebAvailable})
	capabilityChecker, _ := d.CapabilityStatus.(service.CapabilityGrantChecker)
	// A nil *workspacelimits.Service must reach the mandate service as a nil
	// interface, which it reads as "no workspace limits".
	var mandateLimits service.WorkspaceLimiter
	if d.WorkspaceLimits != nil {
		mandateLimits = d.WorkspaceLimits
	}
	mandates := service.NewMandates(d.Store, d.Signer, d.Models, d.Starter, d.Clock, catalog, mandateLimits, capabilityChecker)
	mandates.UseApprovalDefaults(service.NewApprovalRouting(d.Store))
	if d.ConfigurationWaker != nil {
		mandates.UseConfigurationWaker(d.ConfigurationWaker)
	}
	return mandates
}

// BuildAPIHandler is BuildAPI for callers that need only the handler and the
// stream closer. The thread service's background loops are not started.
func BuildAPIHandler(d APIDeps) (http.Handler, func()) {
	api := BuildAPI(d)
	return api.Handler, api.CloseStreams
}

// BuildAPI assembles the public HTTP edge and the thread service behind it.
// The middleware is listed in the order it runs, outermost first: identify the
// request, log its outcome, turn a panic into a clean error, bound its time,
// authenticate it, make its mutations safe to retry, and record the ones that
// succeed in the audit log — then the contract operations. CORS wraps all of
// it, so even an error a link writes is readable by an allowed browser.
func BuildAPI(d APIDeps) *API {
	events := service.NewEvents(d.Store)
	catalog := sourcecatalog.New(d.Store, d.Clock, sourcecatalog.Options{PublicWebAvailable: d.PublicWebAvailable})
	mandates := newMandatesService(d)
	// A nil *protectedstore.Store must not reach the service as a non-nil interface
	// holding a nil pointer, or the handlers would panic instead of staying stubbed.
	var protectedSvc *service.Protected
	if d.ProtectedStore != nil {
		protectedSvc = service.NewProtected(d.ProtectedStore, d.Clock.Now)
	}
	approvals := service.NewApprovals(d.Store, d.WebhookCipher, d.Clock, d.ApprovalWaker, protectedSvc, d.ProtectedBroker)
	// Same reason: a nil *modelpolicy.Service must reach the agents service as
	// a nil interface, which it reads as "no policy".
	var agentModelPolicy service.ModelPolicyChecker
	if d.ModelPolicy != nil {
		agentModelPolicy = d.ModelPolicy
	}
	agents := service.NewAgents(d.Store, d.AgentConverger, d.CapabilityStatus, d.Models, d.BrowserModels, agentModelPolicy)
	capabilities := service.NewCapabilities(d.Store)
	sources := service.NewSources(catalog)
	recipes := d.Recipes
	if recipes == nil {
		recipes = service.NewRecipes(d.Store, d.Clock)
	}
	rules := workspaceRules(d)
	proposals := ruleproposals.New(d.Store, rules, d.Clock.Now)
	threadService := buildThreads(d, agents, capabilities, sources, mandates, events, recipes, approvals, proposals)
	workspaceEvents := service.NewWorkspaceEvents(d.Store)
	calls := service.NewCalls(d.Store, d.CallMonitor, d.CallRecordings, d.Clock, d.Logger)
	browserRuns := service.NewBrowserRuns(d.Store, d.BrowserViewer, d.BrowserFrames, d.OperationCanceler)
	server := handlers.NewServer(handlers.Deps{
		Billing:          d.Billing,
		BillingLimits:    d.BillingLimits,
		Recipients:       d.Recipients,
		ModelConnections: d.ModelConnections,
		ModelPolicy:      d.ModelPolicy,
		WorkspaceLimits:  d.WorkspaceLimits,
		Notifications:    d.Notifications,
		Identity:         service.NewIdentity(d.Store),
		Agents:           agents,
		Capabilities:     capabilities,
		Actors:           service.NewActors(d.Store),
		Events:           events,
		Webhooks:         service.NewWebhooks(d.Store, d.WebhookCipher, d.Clock),
		Mandates:         mandates,
		Approvals:        approvals,
		Commitments:      service.NewCommitments(d.Store),
		Evidence:         service.NewEvidence(d.Store, d.Artifacts),
		Artifacts:        service.NewArtifacts(d.Store, d.Artifacts, d.Clock),
		Sources:          sources,
		Facts:            service.NewFacts(d.Store),
		Epistemics:       service.NewEpistemics(d.Store),
		Operations:       service.NewOperations(d.Store, d.WebhookCipher, d.NeedAnswerer),
		PhoneResources:   d.PhoneResources,
		MailboxResources: d.MailboxResources,
		Emails:           d.Emails,
		Addons:           d.Addons,
		BrowserRuns:      browserRuns,
		Calls:            calls,
		PhoneSettings:    service.NewPhoneSettings(d.Store, d.VoiceCatalog),
		Protected:        protectedSvc,
		AuditEvents:      service.NewAuditEvents(d.Store),
		Attention:        service.NewAttention(d.Store, d.Clock),
		Contacts:         service.NewContacts(d.Store),
		Threads:          threadService,
		// Approval routing and autonomy.
		WorkspaceRoles:  service.NewWorkspaceRoles(d.Store),
		ApprovalRouting: service.NewApprovalRouting(d.Store),
		Autonomy:        service.NewAutonomy(d.Store, mandates, d.Clock),
		Rules:           rules,
		RuleProposals:   proposals,
		People:          d.People,
		Recipes:         recipes,
		WorkspaceEvents: workspaceEvents,
		Connections:     d.Connections,
	})

	// The links are listed in run order, outermost first. The two edge limits slot
	// in where their inputs are ready: the soft pre-auth shield runs early, before
	// the request timeout and before any per-request work; the authoritative org
	// limit runs right after Auth (so the principal is set) and before Idempotency
	// (so a limited request reserves no idempotency slot).
	links := []middleware.Middleware{
		middleware.RequestID(),
		middleware.Logging(d.Logger, d.Clock),
		middleware.Recover(d.Logger),
	}
	if d.SoftEdge.MaxKeys > 0 {
		links = append(links, middleware.PreAuthLimit(d.SoftEdge, d.Clock.Now))
	}
	links = append(links,
		middleware.Timeout(requestTimeout),
		middleware.RequestBodyLimit(d.ArtifactMaxBytes),
		middleware.Auth(d.Store, d.Clock, d.ClerkVerifier),
		middleware.APIVersion(d.Store),
	)
	if d.EdgeAdmitter != nil {
		links = append(links, middleware.OrgLimit(d.EdgeAdmitter, d.Logger, d.Clock.Now))
	}
	// Audit runs inside Idempotency so a replayed response, which never reaches
	// the handler, is not recorded as a second change.
	links = append(links,
		middleware.Idempotency(d.Store, d.WebhookCipher, d.Clock, idempotencyStaleAfter, d.ArtifactMaxBytes),
		middleware.Audit(d.Store, d.Logger),
	)
	chain := middleware.Chain(links...)
	protected := api.NewHandler(server, chain)

	// The event stream runs behind the same identification and auth, but
	// outside the request timeout (a stream outlives any sane request bound)
	// and outside idempotency (it is a GET). It is mounted on the outer mux by
	// its exact pattern, which wins over the "/" catch-all.
	var waker sse.Waker
	if d.StreamWaker != nil {
		waker = d.StreamWaker
	}
	streams := sse.New(sse.Deps{
		Mandates: mandates, Events: events, Waker: waker,
		Logger: d.Logger, Poll: d.StreamPoll, Heartbeat: d.StreamHeartbeat,
		MaxConnsPerOrg: d.SSEMaxConnsPerOrg,
		MaxConnsPerKey: d.SSEMaxConnsPerKey,
		MaxConnsTotal:  d.SSEMaxConnsTotal,
	})
	streamChain := middleware.Chain(
		middleware.RequestID(),
		middleware.Logging(d.Logger, d.Clock),
		middleware.Recover(d.Logger),
		middleware.Auth(d.Store, d.Clock, d.ClerkVerifier),
		middleware.APIVersion(d.Store),
	)

	mux := http.NewServeMux()
	if d.Admission != nil {
		d.Admission.Register(mux)
	}
	// Answer links authenticate by their token, so they sit outside the
	// session and API-key chain.
	answerLinkService := service.NewDecisionLinks(d.Store, d.WebhookCipher, approvals, d.LinkMembers, d.ReplyDomain).WithNames(d.PersonNames)
	public := middleware.Chain(middleware.RequestID(), middleware.Logging(d.Logger, d.Clock), middleware.Recover(d.Logger))
	answerLinks := &answerlinks.Handler{Links: answerLinkService}
	answerLinks.Register(mux, public)
	// Replies authenticate by the provider's signature, so they also sit
	// outside the session chain. Mounted only when replies are configured.
	if d.Replies != nil {
		d.Replies.Links = answerLinkService
		d.Replies.Logger = d.Logger
		d.Replies.Register(mux, public)
	}
	if d.ClerkWebhookVerifier != nil {
		clerkWebhookChain := middleware.Chain(middleware.RequestID(), middleware.Logging(d.Logger, d.Clock), middleware.Recover(d.Logger))
		mux.Handle("POST /ingress/clerk", clerkWebhookChain(clerkingress.New(d.ClerkWebhookVerifier, d.Store)))
	}
	mux.Handle("GET /v1/mandates/{mandate_id}/events/stream", streamChain(streams))
	mux.Handle("GET /v1/calls/{call_id}/stream", streamChain(streams.ServeCall(calls, func(d service.CallDetail) any {
		return handlers.CallView(d)
	})))
	mux.Handle("GET /v1/browser_runs/{browser_run}/stream", streamChain(streams.ServeBrowserRun(browserRuns, func(v service.BrowserVisit) any {
		return handlers.BrowserVisitView(v)
	})))
	if threadService != nil {
		// A reply streams from the request that sent the message, so these
		// POSTs run outside the request timeout like the streams; they keep
		// the body limit and the org limit, which a stream has no body or
		// cost to need. Idempotency is the client message id, checked under
		// the thread's lock, not the Idempotency-Key cache.
		threadLinks := []middleware.Middleware{
			middleware.RequestID(),
			middleware.Logging(d.Logger, d.Clock),
			middleware.Recover(d.Logger),
		}
		if d.SoftEdge.MaxKeys > 0 {
			threadLinks = append(threadLinks, middleware.PreAuthLimit(d.SoftEdge, d.Clock.Now))
		}
		threadLinks = append(threadLinks,
			middleware.RequestBodyLimit(d.ArtifactMaxBytes),
			middleware.Auth(d.Store, d.Clock, d.ClerkVerifier),
			middleware.APIVersion(d.Store),
		)
		if d.EdgeAdmitter != nil {
			threadLinks = append(threadLinks, middleware.OrgLimit(d.EdgeAdmitter, d.Logger, d.Clock.Now))
		}
		threadChain := middleware.Chain(threadLinks...)
		threadHandlers := threadService.Handlers(streams.Admit)
		mux.Handle("POST /v1/threads", threadChain(http.HandlerFunc(threadHandlers.Create)))
		mux.Handle("POST /v1/threads/{thread_id}/messages", threadChain(http.HandlerFunc(threadHandlers.Send)))
		mux.Handle("GET /v1/threads/{thread_id}/stream", streamChain(http.HandlerFunc(threadHandlers.Stream)))
	}
	if d.Discovery != nil {
		// Discovery is a person's own read: authenticated like the rest of
		// the API, with the body limit and the org limit, but outside the
		// Idempotency-Key cache, since a start is idempotent by design.
		links := []middleware.Middleware{
			middleware.RequestID(),
			middleware.Logging(d.Logger, d.Clock),
			middleware.Recover(d.Logger),
			middleware.RequestBodyLimit(64 << 10),
			middleware.Auth(d.Store, d.Clock, d.ClerkVerifier),
			middleware.APIVersion(d.Store),
		}
		if d.EdgeAdmitter != nil {
			links = append(links, middleware.OrgLimit(d.EdgeAdmitter, d.Logger, d.Clock.Now))
		}
		d.Discovery.Handlers().Register(mux, middleware.Chain(links...))
	}
	// The workspace stream shares the same handler, chain, and shutdown signal;
	// only its resume key differs (see sse.ServeWorkspace).
	mux.Handle("GET /v1/events/stream", streamChain(http.HandlerFunc(streams.ServeWorkspace)))
	// Workspace events (capabilities, connections, automations) stream from
	// their own table on the same chain and shutdown signal.
	mux.Handle("GET /v1/workspace_events/stream", streamChain(streams.ServeWorkspaceEvents(workspaceEvents)))
	// The provider webhook edge authenticates each delivery by its own signature,
	// so it runs behind identification, logging, and panic recovery but NOT the
	// tenant auth or idempotency middleware — it is provider-facing like /healthz.
	if d.Ingress != nil || d.PhoneInbound != nil || d.SMSInbound != nil || d.PhoneCommit != nil || d.PhoneConsent != nil || d.PhoneAction != nil || d.BillingStripe != nil || d.BillingMetronome != nil {
		ingressChain := middleware.Chain(
			middleware.RequestID(),
			middleware.Logging(d.Logger, d.Clock),
			middleware.Recover(d.Logger),
		)
		if d.BillingStripe != nil {
			mux.Handle("POST /ingress/billing/stripe", ingressChain(d.BillingStripe))
		}
		if d.BillingMetronome != nil {
			mux.Handle("POST /ingress/billing/metronome", ingressChain(d.BillingMetronome))
		}
		if d.Ingress != nil {
			mux.Handle("POST /ingress/{provider}", ingressChain(d.Ingress))
		}
		// The inbound decision hook verifies its own signature; it runs behind the
		// same provider-facing chain, on a more specific path that wins the mux.
		if d.PhoneInbound != nil {
			mux.Handle("POST /ingress/phone/inbound", ingressChain(d.PhoneInbound))
		}
		if d.SMSInbound != nil {
			mux.Handle("POST /ingress/sms", ingressChain(d.SMSInbound))
		}
		// The commit function hook likewise verifies its own signature and runs on a
		// more specific path than /ingress/{provider}.
		if d.PhoneConsent != nil {
			mux.Handle("POST /ingress/phone/consent", ingressChain(d.PhoneConsent))
		}
		if d.PhoneCommit != nil {
			mux.Handle("POST /ingress/phone/commit", ingressChain(d.PhoneCommit))
		}
		// The action function hook runs a live in-call action; same self-verifying
		// provider-facing chain, on its own specific path.
		if d.PhoneAction != nil {
			mux.Handle("POST /ingress/phone/action", ingressChain(d.PhoneAction))
		}
		// The request_input function hook opens a mid-call input need; same
		// self-verifying provider-facing chain, on its own specific path.
		if d.PhoneRequestInput != nil {
			mux.Handle("POST /ingress/phone/request_input", ingressChain(d.PhoneRequestInput))
		}
	}
	// The OAuth callback is reached by a person's browser returning from the
	// vendor, with no API key: the signed single-use state authenticates it.
	// Connector webhooks authenticate by their unguessable hook and the
	// vendor's own verification. Both run behind the provider-facing chain.
	if d.Connections != nil {
		callbackChain := middleware.Chain(middleware.RequestID(), middleware.Logging(d.Logger, d.Clock), middleware.Recover(d.Logger))
		mux.Handle("GET /v1/connections/oauth/callback", callbackChain(connections.CallbackHandler(d.Connections)))
		if d.ConnectorWatches != nil {
			mux.Handle("POST /ingress/connectors/{hook}", callbackChain(d.ConnectorWatches.Handler()))
		}
	}
	readyProbes := d.ReadyProbes
	if len(readyProbes) == 0 && d.Store != nil {
		readyProbes = []func(context.Context) error{d.Store.Ping}
	}
	mountProbes(mux, readyProbes)
	mux.Handle("/", protected)
	closeStreams := streams.Shutdown
	if threadService != nil {
		closeStreams = func() {
			streams.Shutdown()
			threadService.CloseStreams()
		}
	}
	return &API{
		Handler:      middleware.CORS(d.CORSAllowedOrigins)(mux),
		CloseStreams: closeStreams,
		Threads:      threadService,
	}
}

// buildThreads builds chat over the same services the public endpoints use.
// A thread service that cannot be built leaves the thread routes unmounted
// and their strict handlers reporting unavailable; it never fails the edge.
func buildThreads(d APIDeps, agents *service.Agents, capabilities *service.Capabilities, sources *service.Sources, mandates *service.Mandates, events *service.Events, recipes *service.Recipes, approvals *service.Approvals, proposals *ruleproposals.Service) *threads.Service {
	if d.Store == nil {
		return nil
	}
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	var model *threads.Model
	if d.Registry != nil && d.ThreadModel != "" {
		m, err := threads.NewModel(d.Registry, d.ThreadModel)
		if err != nil {
			logger.Error("threads: chat model unavailable", "model", d.ThreadModel, "error", err)
		}
		model = m
	}
	var policy threads.PolicyReader
	if d.ModelPolicy != nil {
		policy = d.ModelPolicy
	}
	// The same check the mandate service runs at start; a failed assertion
	// leaves a nil interface, which trusts the catalog.
	grants, _ := d.CapabilityStatus.(service.CapabilityGrantChecker)
	deps := threads.Deps{
		Grants: grants,
		Store:  d.Store, Capabilities: capabilities, Sources: sources, Inboxes: d.Store, Agents: agents, Mandates: mandates, Decisions: approvals, Rules: proposals,
		Events: events, ModelPolicy: policy, Model: model, ExecutionModel: d.ThreadExecutionModel,
		Logger: logger, Now: d.Clock.Now, Limits: d.ThreadLimits,
	}
	if d.StreamWaker != nil {
		deps.Waker = d.StreamWaker
	}
	deps.Relay = d.ThreadRelay
	if d.Connections != nil {
		deps.Apps = connectedApps{connections: d.Connections}
		deps.Actions = &foundActions{store: d.Store, now: d.Clock.Now}
	}
	svc, err := threads.New(deps)
	if err != nil {
		logger.Error("threads: build service", "error", err)
		return nil
	}
	return svc
}

// ProbeHandler serves only /healthz and /readyz. A worker-only process mounts
// it so a platform that health-checks every instance can start and watch it.
func ProbeHandler(readyProbes []func(context.Context) error) http.Handler {
	mux := http.NewServeMux()
	mountProbes(mux, readyProbes)
	return mux
}

// mountProbes adds the process-only liveness probe and the readiness probe.
func mountProbes(mux *http.ServeMux, readyProbes []func(context.Context) error) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /readyz", readinessHandler(readyProbes))
}

// readinessHandler answers /readyz by running each probe in order; the first
// failure reports 503. A both-mode deployment wires an app-database and a DBOS
// system-database ping, so readiness reflects both fault domains.
func readinessHandler(probes []func(context.Context) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for _, probe := range probes {
			if err := probe(r.Context()); err != nil {
				http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	}
}

// appNames names a connected app by id for rule sentences ("Google
// Calendar"), and Shadway's own channels by what they are.
func appNames(conns *connections.Service) func(string) string {
	own := map[string]string{"email": "email", "sms": "texts", "phone": "calls", "browser": "websites"}
	return func(app string) string {
		if name, ok := own[app]; ok {
			return name
		}
		if conns == nil {
			return ""
		}
		if c, ok := conns.Registry().Get(app); ok {
			return c.Manifest().Name
		}
		return ""
	}
}

// workspaceRules is the rules service, able to write rules from a sentence
// when a chat model is configured.
func workspaceRules(d APIDeps) *service.WorkspaceRules {
	svc := service.NewWorkspaceRules(d.Store, d.Clock.Now, appNames(d.Connections))
	if d.Registry == nil || d.ThreadModel == "" {
		return svc
	}
	// New fails only without a registry or model, both checked above.
	w, err := rulewriter.New(d.Registry, d.ThreadModel)
	if err != nil {
		return svc
	}
	return svc.WithWriter(w)
}
