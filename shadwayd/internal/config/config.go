// Package config reads and validates the service's runtime configuration from the
// environment. It is the one place a deployment's knobs are named and checked, so a
// missing secret or a malformed DSN fails at startup with a precise message rather
// than deep in a request. Nothing here connects to anything; it only parses and
// validates plain values the composition root then wires.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/entitlements"
)

// RunMode selects which halves of the binary come up. The HTTP edge and the DBOS
// worker have separate lifecycles so a deployment can scale or isolate them
// independently; running both in one process is the simple default.
type RunMode string

const (
	RunModeAPI    RunMode = "api"    // serve the HTTP contract only
	RunModeWorker RunMode = "worker" // run the durable loop only
	RunModeBoth   RunMode = "both"   // one process hosting both (the default)
)

// Browser drivers (SHADWAYD_BROWSER_DRIVER).
const (
	BrowserDriverPixel = "pixel"
	BrowserDriverDOM   = "dom"
)

// Config is the validated runtime configuration.
type Config struct {
	RecipientVerificationURL string
	VerificationSMSFrom      string

	// Billing is enabled only when both METRONOME_BEARER_TOKEN and
	// STRIPE_SECRET_KEY are set. Without them organizations keep their
	// pre-billing behavior: no gating and no usage export.
	MetronomeBearerToken           string
	MetronomeWebhookSecret         string
	MetronomeWebhookPreviousSecret string
	// MetronomeConfig is JSON naming the rate card, the credit product and
	// each plan's subscription product and monthly credit.
	MetronomeConfig             string
	StripeSecretKey             string
	StripeWebhookSecret         string
	StripeWebhookPreviousSecret string
	// BillingReturnURL is the dashboard billing page Stripe-hosted pages send
	// customers back to.
	BillingReturnURL             string
	BillingPortalConfigurationID string
	// BillingStripeTax turns on Stripe Tax for Metronome invoices and top-ups.
	BillingStripeTax bool

	// AppName and AppVersion identify the deployment to DBOS. AppVersion pins the
	// code version recovery matches against, so it must change when the workflow
	// step sequence changes — an operator sets it from the build.
	AppName    string
	AppVersion string

	// ContextCompiler picks how a wake's prompt is assembled:
	// "working_set" (default) or "transcript" (the legacy 64-step transcript),
	// from SHADWAYD_CONTEXT_COMPILER.
	ContextCompiler string
	// AgentGuards sets the working-set guards (stall governor, repeat block,
	// evidence-backed finish): "off", "warn" (default), or "enforce", from
	// SHADWAYD_AGENT_GUARDS. Warn records what each guard would have done
	// without changing any run.
	AgentGuards string
	// PlannerReasoningEffort caps the planner model's hidden reasoning
	// ("low", "medium", "high", "none"), from SHADWAYD_PLANNER_REASONING_EFFORT.
	// Empty keeps each vendor's default.
	PlannerReasoningEffort string
	// PlannerRoutineReasoningEffort and PlannerRoutineModel apply to a routine
	// planning turn, the job continuing straight from its own last step, from
	// SHADWAYD_PLANNER_ROUTINE_REASONING_EFFORT and
	// SHADWAYD_PLANNER_ROUTINE_MODEL. Empty keeps the full-turn settings.
	PlannerRoutineReasoningEffort string
	PlannerRoutineModel           string

	RunMode  RunMode
	HTTPAddr string
	// WorkflowConcurrency is the per-worker cap for simultaneously executing
	// durable mandate workflows. Every new run enters the DBOS queue enforcing it.
	WorkflowConcurrency int
	// OperationConcurrency caps how many durable operations (browser runs, calls,
	// child jobs) one worker process drives at once. Each driven operation holds a
	// goroutine and a lease heartbeat, not a database connection, so the cap is
	// sized by worker CPU and vendor sessions rather than by the pool.
	// OperationOrgCap bounds one tenant's in-flight operations across the whole
	// fleet, so a single workspace with a backlog cannot take every slot; zero
	// disables the cap. Both apply only where the worker runs.
	OperationConcurrency int
	OperationOrgCap      int

	// IngressAsync makes the webhook edge answer as soon as a verified
	// delivery is held in the ingress inbox, leaving routing to the workers.
	// Off routes every delivery inline, as before. Workers drain the inbox
	// either way, so turning it off never strands held deliveries.
	// IngressDrainConcurrency is how many held deliveries one worker routes at
	// once; IngressOrgPerSecond bounds how fast one organization's deliveries
	// are routed per worker (0 = unlimited), so a tenant's storm cannot starve
	// the others queued behind it.
	IngressAsync            bool
	IngressDrainConcurrency int
	IngressOrgPerSecond     int
	// AppDBMaxConns and SystemDBMaxConns cap the app and DBOS connection pools
	// per process. Left to the drivers, pgx sizes a pool by the host's CPU
	// count and DBOS fixes 20, which alone exhausts a small database during a
	// rolling deploy, when two processes briefly hold pools at once. Size them
	// so every instance's ConnectionsPerProcess, counted across the surge of a
	// rolling deploy, fits max_connections (see docs/PERFORMANCE.md).
	// Zero selects DefaultDBMaxConns.
	AppDBMaxConns    int32
	SystemDBMaxConns int32
	// AppDBMinConns keeps that many app connections open when idle, so a burst
	// after a quiet stretch does not pay a connection handshake per request.
	// DBMaxConnIdleTime closes connections idle longer than that (down to the
	// minimum), and DBMaxConnLifetime recycles every connection so a failover
	// or a pooler restart is picked up without a redeploy. They apply to the
	// app and DBOS pools alike.
	AppDBMinConns     int32
	DBMaxConnIdleTime time.Duration
	DBMaxConnLifetime time.Duration
	// DBConnectionBudget, when set, is the most connections one process may
	// hold across every pool and listener. Validate refuses a configuration
	// whose ConnectionsPerProcess exceeds it, so an oversized pool fails at
	// boot rather than as connection errors during the next rolling deploy.
	// Zero skips the check.
	DBConnectionBudget int

	// Edge sizes the HTTP admission limits. Zero values fall back to the defaults
	// in Load, and Edge.Enabled gates the whole edge so a deployment can turn it
	// off without removing the wiring.
	Edge EdgeConfig

	// Provider tunes the per-instance circuit breaker that shields a struggling
	// vendor. It is disabled by default (a zero failure threshold), so a deployment
	// opts in by tuning real thresholds.
	Provider ProviderConfig

	// Classifier configures the step and message judges (see classifier.go).
	// Unset keys leave it off, and classification falls back to deterministic
	// rules.
	Classifier ClassifierConfig

	// Admission sizes the platform-default compute and effect rate ceilings. A
	// seeded per-org policy revision tightens them; these are the envelope every
	// org clears until it does.
	Admission AdmissionConfig

	// Connectors configures business-app connections (see connectors.go).
	Connectors ConnectorsConfig

	// AppDatabaseURL is the multi-tenant application database; SystemDatabaseURL is
	// the SEPARATE database DBOS owns for execution survival. They are distinct on
	// purpose — the app never queries DBOS state and DBOS never holds app state.
	AppDatabaseURL    string
	SystemDatabaseURL string

	// SigningSeed is the base64 Ed25519 seed the mandate signer's active key is
	// derived from. Every run mode needs it: the API signs new mandates with it, and
	// the worker verifies each mandate's signed authority on load (verify-on-read).
	// WebhookMasterKey encrypts recoverable application secrets at rest, including
	// webhook credentials and one-shot approval input. Every run mode needs it:
	// the API seals values and the worker opens and removes them at execution.
	SigningSeed      string
	SigningKeyID     string
	WebhookMasterKey string

	// ProtectedKeyProvider selects who holds the key-encryption key for protected
	// data: "local" wraps data keys under WebhookMasterKey and is for development
	// and test only; "gcpkms" wraps them in Cloud KMS and is the only provider
	// allowed to protect live data. Empty defaults to "local". ProtectedKMSKey is
	// the full Cloud KMS crypto key resource name, required when the provider is
	// gcpkms and ignored otherwise.
	ProtectedKeyProvider string
	ProtectedKMSKey      string

	// ProtectedDatabaseURL is the SEPARATE connection the protected-data store
	// uses. It must name a role (shadwayd_protected) with access to schema
	// `protected` and no access the application role has, so ciphertext is
	// reachable only through the store's own pool. Empty falls back to
	// AppDatabaseURL for a single-owner dev database; the gcpkms (live) provider
	// requires a distinct DSN, and the boot probe refuses to start if the two
	// pools share a role.
	ProtectedDatabaseURL string

	// PublicBaseURL is the externally reachable base URL of this deployment
	// (e.g. https://api.shadway.com). Provisioning uses it to point provider
	// webhooks at our ingress. Empty disables automatic webhook configuration,
	// which a deployment without public ingress needs.
	PublicBaseURL string

	// Website admission: the invite-only launch list served from this process.
	RegistrationMode   string
	AdmissionSiteURL   string
	AdmissionProxyKey  string
	AdmissionAdmins    []string
	AdmissionEmailFrom string

	// NotificationsEmailFrom is the From header on task notification emails
	// (e.g. "Shadway <notifications@shadway.com>"). Empty, like an empty
	// ResendAPIKey or AppBaseURL, turns notification email off: preferences
	// still save and queued deliveries are marked skipped.
	NotificationsEmailFrom string
	// ReplyDomain receives replies to question emails: each email's Reply-To
	// is q-<key>@ReplyDomain (SHADWAYD_REPLY_DOMAIN). ReplyWebhookSecret is the
	// signing secret of the email provider's inbound webhook
	// (SHADWAYD_REPLY_WEBHOOK_SECRET). Without both, emails carry no reply
	// address and replies are not read.
	ReplyDomain        string
	ReplyWebhookSecret string
	// NotificationsResendAPIKey sends notification email when set; otherwise
	// ResendAPIKey does. It exists because the key behind the agents' email
	// capability may belong to an account that cannot send from the Shadway
	// domain that people's notifications come from.
	NotificationsResendAPIKey string
	// AppBaseURL is the dashboard origin (e.g. https://app.shadway.com) that
	// notification emails link into. Unlike PublicBaseURL it is where people
	// browse, not where providers call back.
	AppBaseURL string
	// ApprovalDigestHourUTC is the UTC hour (0-23) the daily approval digest
	// goes out, to the people who turned it on. The digest needs the same
	// email settings as other notifications; without them it is skipped.
	ApprovalDigestHourUTC int
	// AdmissionDefaultPlan is the operational plan every newly admitted
	// workspace starts on: sandbox (default), developer or scale, or none to
	// activate nothing. A paid plan here bypasses billing and lifts the
	// Sandbox recipient allowlist, so it is only for operator-run pilots.
	AdmissionDefaultPlan string
	// AdmissionGrantMailbox grants the mailbox add-on at admission so the
	// onboarding flow can connect Gmail or Outlook without an operator step.
	// It is on unless set false: onboarding reads the person's mail through
	// that connection, so a workspace without it cannot finish setting up.
	AdmissionGrantMailbox bool
	// AdmissionAddons are further add-ons every workspace gets, at admission
	// and, for workspaces admitted earlier, when the worker starts
	// (SHADWAYD_ADMISSION_ADDONS, e.g. "phone,browser,research"). One the
	// deployment has no provider for is skipped. Only add-ons that need no
	// resource at grant time are allowed.
	AdmissionAddons []string
	// SelfServeAddons are the add-ons an organization admin may turn on and
	// off from the dashboard (POST /v1/addons/{addon}/enable). Empty keeps
	// every add-on operator-granted, which is the right default wherever
	// turning one on costs money that no plan limit bounds.
	SelfServeAddons []string

	// ClerkJWTKey verifies browser-session JWTs without sending them to Clerk.
	// AuthorizedParties is the exact origin allowlist checked against `azp`.
	ClerkSecretKey            string
	ClerkJWTKey               string
	ClerkAuthorizedParties    []string
	ClerkWebhookSigningSecret string

	// AnthropicAPIKey enables the Anthropic model driver. Empty means the driver is
	// not registered — mandates whose agent uses an Anthropic model are then rejected
	// at creation rather than failing in the loop.
	AnthropicAPIKey string

	// OpenRouterAPIKey enables the OpenRouter model driver, under which an agent
	// pins "openrouter/<vendor>/<model>". Empty leaves it unregistered, same as
	// Anthropic. OpenRouterModelFeatures is the operator-approved feature
	// ceiling: bare model id → features ("tools", "vision") this deployment
	// vouches for. It is authoritative when set — the driver intersects it with
	// the router's catalog and refuses any model it does not list — so an
	// operator decides which routed models may reason here, never the router.
	// The remaining fields are optional attribution and a base-URL override.
	OpenRouterAPIKey        string
	OpenRouterBaseURL       string
	OpenRouterReferer       string
	OpenRouterTitle         string
	OpenRouterModelFeatures map[string][]string
	// OpenRouterProviderOrder pins models to upstream hosts, as
	// "model=host,host;model=host". Defaults to non-training DeepSeek hosts.
	OpenRouterProviderOrder string

	// DashScopeAPIKey enables the DashScope (Alibaba Cloud Model Studio) driver,
	// under which an agent pins "dashscope/<model>". DashScopeBaseURL selects
	// the regional endpoint — keys are region-scoped — and defaults to the
	// international one. DashScopeModelFeatures is the operator allowlist and
	// the driver's only feature source: DashScope publishes model ids but not
	// capabilities, so nothing is supported that the operator did not declare.
	DashScopeAPIKey        string
	DashScopeBaseURL       string
	DashScopeModelFeatures map[string][]string

	// Resend backs the email sending provider. ResendAPIKey empty leaves the email
	// provider unregistered — the same fail-closed pattern as the model drivers,
	// so a deployment without the key rejects email at bind time, not in the loop.
	// ResendPlatformDomain is the pre-verified domain platform senders send from;
	// ResendWebhookSecret is a dev-only override for the svix signing secret when
	// no endpoint has been provisioned yet.
	ResendAPIKey         string
	ResendPlatformDomain string
	ResendWebhookSecret  string

	// Composio backs the mailbox provider. ComposioAPIKey empty leaves the mailbox
	// provider unregistered. ComposioAuthConfigIDs maps a toolkit (gmail, outlook)
	// to its Composio auth-config id (ac_...). Every connect needs one — the auth
	// config is what selects the OAuth app, Composio's managed one or your own —
	// so a toolkit without an entry cannot be connected. ComposioWebhookSecret is the signing secret of
	// the webhook Composio delivers to <PublicBaseURL>/ingress/mailbox. Composio
	// does not expose endpoint provisioning through the API the way Resend does,
	// so the operator registers that endpoint in the Composio dashboard and this
	// is the only way the secret arrives; without it inbound mail is refused.
	ComposioAPIKey        string
	ComposioWebhookSecret string
	ComposioAuthConfigIDs map[string]string
	// MailboxReturnURLOrigins are the exact origins (scheme://host[:port]) a
	// mailbox connect request may name as its post-consent return_url. Empty
	// rejects every return_url, so the vendor's completion page is shown.
	MailboxReturnURLOrigins []string

	// CORSAllowedOrigins are the exact browser origins (scheme://host[:port])
	// that may call /v1/* directly, as the dashboard does with a Clerk session
	// token. Empty allows no cross-origin calls. Local development needs
	// http://localhost:3000 here and in ClerkAuthorizedParties.
	CORSAllowedOrigins []string

	// ThreadModel is the chat model threads draft, steer, and narrate with
	// ("openrouter/deepseek/..."). Empty disables replies and narration:
	// threads stay readable, and sending a message reports that chat is not
	// configured. ThreadExecutionModel is what the jobs a thread starts run
	// on when the workspace model policy names no default; it is required
	// with ThreadModel.
	ThreadModel          string
	ThreadExecutionModel string
	// AuthorModel writes and changes actions: whole step graphs with their
	// contracts, which a small chat model gets wrong more often. Empty uses
	// DeepSeek V4 Pro when it is allowlisted with tools, else ThreadModel.
	AuthorModel string

	// DiscoveryModel is the model the first-run read suggests jobs with
	// (SHADWAYD_DISCOVERY_MODEL). It defaults to DeepSeek V4.1 Flash on
	// OpenRouter when an OpenRouter key is set, and is off otherwise.
	DiscoveryModel string

	// Retell backs the phone calling provider and Telnyx supplies the numbers
	// and SMS. The phone provider registers only when both the Retell key and the
	// Telnyx key are present (a partial set is a wiring error); the SMS provider
	// needs only the Telnyx key. RetellAgentID/Version pin the deployment's voice
	// agent. TelnyxConnectionID is the SIP connection ordered numbers route voice
	// through and TelnyxMessagingProfileID the profile they message through; the
	// SIP fields are the trunk credentials Retell uses to terminate calls into
	// Telnyx. TelnyxPublicKey is the account's Ed25519 webhook key; without it
	// inbound texts are not accepted.
	RetellAPIKey             string
	RetellAgentID            string
	RetellAgentVersion       int
	TelnyxAPIKey             string
	TelnyxConnectionID       string
	TelnyxMessagingProfileID string
	TelnyxPublicKey          string
	// SMSInboundAck sends one neutral acknowledgment, from the org's name, to
	// a text no agent answers. Off unless set: it is a text the org did not
	// write, so a deployment opts in.
	SMSInboundAck     bool
	SIPTerminationURI string
	SIPUsername       string
	SIPPassword       string

	// The browser provider registers only when the Steel key is present. The
	// bounds are deployment policy the runtime snapshots onto every run; the
	// model default applies when an agent's capability_config pins none. The
	// domain list is advisory until the egress proxy is deployed in front of
	// the vendor sessions — never presented as hard authority without it.
	SteelAPIKey       string
	SteelBaseURL      string
	BrowserModel      string
	BrowserMaxSteps   int
	BrowserMaxMinutes int
	// BrowserSessionMinutes is the browser vendor plan's limit on one
	// session (Steel: 15 on Launch, 60 on Scale). Runs allowed longer roll
	// over to a fresh session on the same page.
	BrowserSessionMinutes int
	// BrowserFramesBucket holds replay frames, reached through the object
	// store's endpoint and keys. Empty keeps no frames: a visit still shows
	// its steps, and the live view, but has no replay pictures.
	BrowserFramesBucket   string
	BrowserAdvisoryDomain []string
	BrowserConcurrency    int

	// The research provider registers only when the Exa key is present. Exa
	// backs public-web search and retrieval; without a key the capability is
	// left unregistered and any research proposal fails closed at bind time.
	ExaAPIKey  string
	ExaBaseURL string

	// The egress proxy upgrades the domain list from advisory to enforced:
	// restricted runs' sessions are created pointing at it, so only allowlisted
	// destinations exist below the browser. Both values set enables it;
	// ProxyPublicURL is the host:port the VENDOR's browsers reach it at.
	BrowserProxyAddr      string
	BrowserProxyPublicURL string

	// BrowserDriver selects how runs act on pages: "pixel" (screenshot
	// coordinates through Steel's computer API, the default until the dom
	// driver passes its evals) or "dom" (element refs through the browserd
	// sidecar on this instance, at BrowserdURL).
	BrowserDriver string
	BrowserdURL   string
	BrowserdToken string

	// DrainTimeout is the single budget for the whole graceful shutdown: the HTTP
	// drain and every background loop share it. Keep it inside Cloud Run's ~10s
	// SIGTERM-to-SIGKILL window; anything unfinished at the deadline is recovered
	// by DBOS on the next start. Override with SHADWAYD_DRAIN_TIMEOUT.
	DrainTimeout time.Duration

	// Object store for artifact bytes. Any S3-compatible endpoint works;
	// Supabase Storage's S3 gateway is the deployed target. When
	// ObjectStoreEndpoint is empty no artifact store is built, and every
	// capability result or inbound event that carries an artifact fails with
	// artifact_unavailable.
	ObjectStoreEndpoint  string
	ObjectStoreBucket    string
	ObjectStoreRegion    string
	ObjectStoreAccessKey string
	ObjectStoreSecretKey string
	// ArtifactMaxBytes is the largest body the artifact store accepts.
	ArtifactMaxBytes int64
	// ArtifactTextMaxBytes is how much extracted text is mirrored inline into
	// a representation row.
	ArtifactTextMaxBytes int
	// ArtifactSignedURLTTL is how long a minted content URL stays valid.
	ArtifactSignedURLTTL time.Duration
}

// Load reads the configuration from the environment and validates it. It returns a
// precise error for the first problem it finds, so a misconfigured deployment fails
// to start with a message an operator can act on.
// EdgeConfig sizes the HTTP edge admission limits. The two authoritative rates
// are per-minute ceilings enforced in Postgres; the soft trio sizes the in-process
// pre-auth flood shield, which is per instance and approximate by design.
type EdgeConfig struct {
	Enabled       bool
	OrgPerMinute  int // authoritative org rate ceiling
	KeyPerMinute  int // authoritative per-API-key rate ceiling
	SoftBurst     int // pre-auth in-process bucket depth per client
	SoftPerSecond int // pre-auth in-process refill rate per client
	SoftMaxKeys   int // pre-auth map bound

	SSEMaxConnsPerOrg int // concurrent event streams per org (0 = unlimited)
	SSEMaxConnsPerKey int // concurrent event streams per API key
	SSEMaxConnsTotal  int // concurrent event streams per instance

	IngressProviderRPS int // per-provider webhook deliveries per second (0 = unlimited)
}

// AdmissionConfig sizes the platform-default rate ceilings for the compute and
// effect planes: the per-org inference rate every model call clears, and the
// per-org outbound-effect rate every provider-affecting action clears. They are
// the platform safety envelope — generous enough that ordinary use never notices,
// low enough to stop a runaway. A seeded per-org policy revision tightens them; a
// zero value omits the rule entirely (no limit), never a rate of zero (which
// would deny all).
type AdmissionConfig struct {
	ComputeOrgPerMinute int // per-org model-call ceiling (0 = no compute limit)
	EffectOrgPerMinute  int // per-org outbound-effect ceiling (0 = no effect limit)
}

// ProviderConfig tunes the per-instance circuit breaker in front of a vendor's
// credentials. The breaker is SOFT, per-instance protection: a zero
// BreakerFailureThreshold disables it entirely, which is the default.
type ProviderConfig struct {
	BreakerFailureThreshold int           // consecutive vendor failures that open a pool (0 = disabled)
	BreakerBaseCooldown     time.Duration // first open duration, doubled per re-open up to the max
	BreakerMaxCooldown      time.Duration // ceiling on the backed-off open duration
	BreakerJitter           float64       // fraction of a cooldown, in [0,1), added at random
}

func Load() (Config, error) {
	c := Config{
		AppName:    envOr("SHADWAYD_APP_NAME", "shadwayd"),
		Classifier: loadClassifier(),
		Provider: ProviderConfig{
			BreakerFailureThreshold: envIntOr("SHADWAYD_PROVIDER_BREAKER_FAILURES", 0),
			BreakerBaseCooldown:     envDurationOr("SHADWAYD_PROVIDER_BREAKER_BASE_COOLDOWN", 2*time.Second),
			BreakerMaxCooldown:      envDurationOr("SHADWAYD_PROVIDER_BREAKER_MAX_COOLDOWN", 2*time.Minute),
			BreakerJitter:           envFloatOr("SHADWAYD_PROVIDER_BREAKER_JITTER", 0.2),
		},
		Connectors: loadConnectors(),
		Admission: AdmissionConfig{
			ComputeOrgPerMinute: envIntOr("SHADWAYD_ADMISSION_COMPUTE_ORG_PER_MINUTE", 1200),
			EffectOrgPerMinute:  envIntOr("SHADWAYD_ADMISSION_EFFECT_ORG_PER_MINUTE", 600),
		},
		Edge: EdgeConfig{
			Enabled:            envBoolOr("SHADWAYD_EDGE_ENABLED", true),
			OrgPerMinute:       envIntOr("SHADWAYD_EDGE_ORG_PER_MINUTE", 6000),
			KeyPerMinute:       envIntOr("SHADWAYD_EDGE_KEY_PER_MINUTE", 1200),
			SoftBurst:          envIntOr("SHADWAYD_EDGE_SOFT_BURST", 60),
			SoftPerSecond:      envIntOr("SHADWAYD_EDGE_SOFT_RPS", 30),
			SoftMaxKeys:        envIntOr("SHADWAYD_EDGE_SOFT_MAX_KEYS", 100_000),
			SSEMaxConnsPerOrg:  envIntOr("SHADWAYD_SSE_MAX_CONNS_PER_ORG", 200),
			SSEMaxConnsPerKey:  envIntOr("SHADWAYD_SSE_MAX_CONNS_PER_KEY", 50),
			SSEMaxConnsTotal:   envIntOr("SHADWAYD_SSE_MAX_CONNS_TOTAL", 5_000),
			IngressProviderRPS: envIntOr("SHADWAYD_INGRESS_PROVIDER_RPS", 100),
		},
		AppVersion:                     envOr("SHADWAYD_APP_VERSION", "dev"),
		ContextCompiler:                envOr("SHADWAYD_CONTEXT_COMPILER", "working_set"),
		AgentGuards:                    envOr("SHADWAYD_AGENT_GUARDS", "warn"),
		PlannerReasoningEffort:         os.Getenv("SHADWAYD_PLANNER_REASONING_EFFORT"),
		PlannerRoutineReasoningEffort:  os.Getenv("SHADWAYD_PLANNER_ROUTINE_REASONING_EFFORT"),
		PlannerRoutineModel:            os.Getenv("SHADWAYD_PLANNER_ROUTINE_MODEL"),
		RunMode:                        RunMode(envOr("SHADWAYD_RUN_MODE", string(RunModeBoth))),
		HTTPAddr:                       httpAddr(),
		WorkflowConcurrency:            envIntOr("SHADWAYD_WORKFLOW_CONCURRENCY", 100),
		OperationConcurrency:           envIntOr("SHADWAYD_OPERATION_CONCURRENCY", DefaultOperationConcurrency),
		OperationOrgCap:                envIntOr("SHADWAYD_OPERATION_ORG_CAP", DefaultOperationOrgCap),
		IngressAsync:                   envBoolOr("SHADWAYD_INGRESS_ASYNC", true),
		IngressDrainConcurrency:        envIntOr("SHADWAYD_INGRESS_DRAIN_CONCURRENCY", 8),
		IngressOrgPerSecond:            envIntOr("SHADWAYD_INGRESS_ORG_RPS", 50),
		AppDBMaxConns:                  int32(envIntOr("SHADWAYD_DB_MAX_CONNS", 0)),
		SystemDBMaxConns:               int32(envIntOr("SHADWAYD_SYSTEM_DB_MAX_CONNS", 0)),
		AppDBMinConns:                  int32(envIntOr("SHADWAYD_DB_MIN_CONNS", int(DefaultDBMinConns))),
		DBMaxConnIdleTime:              envDurationOr("SHADWAYD_DB_MAX_CONN_IDLE_TIME", DefaultDBMaxConnIdleTime),
		DBMaxConnLifetime:              envDurationOr("SHADWAYD_DB_MAX_CONN_LIFETIME", DefaultDBMaxConnLifetime),
		DBConnectionBudget:             envIntOr("SHADWAYD_DB_CONNECTION_BUDGET", 0),
		AppDatabaseURL:                 os.Getenv("SHADWAYD_APP_DATABASE_URL"),
		SystemDatabaseURL:              os.Getenv("SHADWAYD_SYSTEM_DATABASE_URL"),
		SigningSeed:                    os.Getenv("SHADWAYD_SIGNING_SEED"),
		SigningKeyID:                   envOr("SHADWAYD_SIGNING_KEY_ID", "k1"),
		WebhookMasterKey:               os.Getenv("SHADWAYD_WEBHOOK_MASTER_KEY"),
		PublicBaseURL:                  strings.TrimRight(strings.TrimSpace(os.Getenv("SHADWAYD_PUBLIC_BASE_URL")), "/"),
		RegistrationMode:               envOr("SHADWAYD_REGISTRATION_MODE", "invite_only"),
		AdmissionSiteURL:               os.Getenv("SHADWAYD_ADMISSION_SITE_URL"),
		AdmissionProxyKey:              os.Getenv("SHADWAYD_ADMISSION_PROXY_KEY"),
		AdmissionAdmins:                parseList(os.Getenv("SHADWAYD_ADMISSION_ADMINS")),
		AdmissionEmailFrom:             os.Getenv("SHADWAYD_ADMISSION_EMAIL_FROM"),
		NotificationsEmailFrom:         strings.TrimSpace(os.Getenv("SHADWAYD_NOTIFICATIONS_EMAIL_FROM")),
		ReplyDomain:                    strings.TrimSpace(os.Getenv("SHADWAYD_REPLY_DOMAIN")),
		ReplyWebhookSecret:             strings.TrimSpace(os.Getenv("SHADWAYD_REPLY_WEBHOOK_SECRET")),
		NotificationsResendAPIKey:      os.Getenv("SHADWAYD_NOTIFICATIONS_RESEND_API_KEY"),
		AppBaseURL:                     strings.TrimRight(strings.TrimSpace(os.Getenv("SHADWAYD_APP_BASE_URL")), "/"),
		ApprovalDigestHourUTC:          envIntOr("SHADWAYD_APPROVAL_DIGEST_HOUR_UTC", 13),
		AdmissionDefaultPlan:           envOr("SHADWAYD_ADMISSION_DEFAULT_PLAN", string(billingplan.Sandbox)),
		AdmissionGrantMailbox:          envBoolOr("SHADWAYD_ADMISSION_GRANT_MAILBOX", true),
		AdmissionAddons:                parseList(os.Getenv("SHADWAYD_ADMISSION_ADDONS")),
		SelfServeAddons:                parseList(os.Getenv("SHADWAYD_SELF_SERVE_ADDONS")),
		ClerkSecretKey:                 os.Getenv("SHADWAYD_CLERK_SECRET_KEY"),
		ClerkWebhookSigningSecret:      os.Getenv("SHADWAYD_CLERK_WEBHOOK_SIGNING_SECRET"),
		AnthropicAPIKey:                os.Getenv("ANTHROPIC_API_KEY"),
		RecipientVerificationURL:       os.Getenv("SHADWAYD_RECIPIENT_VERIFICATION_URL"),
		VerificationSMSFrom:            os.Getenv("SHADWAYD_VERIFICATION_SMS_FROM"),
		ClerkJWTKey:                    os.Getenv("SHADWAYD_CLERK_JWT_KEY"),
		ClerkAuthorizedParties:         parseList(os.Getenv("SHADWAYD_CLERK_AUTHORIZED_PARTIES")),
		MetronomeBearerToken:           os.Getenv("METRONOME_BEARER_TOKEN"),
		MetronomeWebhookSecret:         os.Getenv("METRONOME_WEBHOOK_SECRET"),
		MetronomeWebhookPreviousSecret: os.Getenv("METRONOME_WEBHOOK_PREVIOUS_SECRET"),
		MetronomeConfig:                os.Getenv("SHADWAYD_METRONOME_CONFIG"),
		StripeSecretKey:                os.Getenv("STRIPE_SECRET_KEY"),
		StripeWebhookSecret:            os.Getenv("STRIPE_WEBHOOK_SECRET"),
		StripeWebhookPreviousSecret:    os.Getenv("STRIPE_WEBHOOK_PREVIOUS_SECRET"),
		BillingReturnURL:               strings.TrimSpace(os.Getenv("SHADWAYD_BILLING_RETURN_URL")),
		BillingPortalConfigurationID:   os.Getenv("SHADWAYD_BILLING_PORTAL_CONFIGURATION_ID"),
		BillingStripeTax:               envBoolOr("SHADWAYD_BILLING_STRIPE_TAX", false),

		ProtectedKeyProvider: envOr("SHADWAYD_PROTECTED_KEY_PROVIDER", "local"),
		ProtectedKMSKey:      strings.TrimSpace(os.Getenv("SHADWAYD_PROTECTED_KMS_KEY")),
		ProtectedDatabaseURL: strings.TrimSpace(os.Getenv("SHADWAYD_PROTECTED_DATABASE_URL")),

		OpenRouterAPIKey:        os.Getenv("SHADWAYD_OPENROUTER_API_KEY"),
		OpenRouterProviderOrder: envOr("SHADWAYD_OPENROUTER_PROVIDER_ORDER", "deepseek/deepseek-v4.1-flash=fireworks,together,novita;deepseek/deepseek-v4-pro-0813=together,novita"),
		OpenRouterBaseURL:       strings.TrimSpace(os.Getenv("SHADWAYD_OPENROUTER_BASE_URL")),
		OpenRouterReferer:       strings.TrimSpace(os.Getenv("SHADWAYD_OPENROUTER_REFERER")),
		OpenRouterTitle:         strings.TrimSpace(os.Getenv("SHADWAYD_OPENROUTER_TITLE")),

		DashScopeAPIKey:  os.Getenv("SHADWAYD_DASHSCOPE_API_KEY"),
		DashScopeBaseURL: strings.TrimSpace(os.Getenv("SHADWAYD_DASHSCOPE_BASE_URL")),

		ResendAPIKey:         os.Getenv("SHADWAYD_RESEND_API_KEY"),
		ResendPlatformDomain: strings.TrimSpace(os.Getenv("SHADWAYD_RESEND_PLATFORM_DOMAIN")),
		ResendWebhookSecret:  os.Getenv("SHADWAYD_RESEND_WEBHOOK_SECRET"),

		ComposioAPIKey:          os.Getenv("SHADWAYD_COMPOSIO_API_KEY"),
		ComposioWebhookSecret:   os.Getenv("SHADWAYD_COMPOSIO_WEBHOOK_SECRET"),
		ComposioAuthConfigIDs:   parseKeyValues(os.Getenv("SHADWAYD_COMPOSIO_AUTH_CONFIG_IDS")),
		MailboxReturnURLOrigins: parseList(os.Getenv("SHADWAYD_MAILBOX_RETURN_URL_ORIGINS")),
		CORSAllowedOrigins:      parseList(os.Getenv("SHADWAYD_CORS_ALLOWED_ORIGINS")),
		ThreadModel:             strings.TrimSpace(os.Getenv("SHADWAYD_THREAD_MODEL")),
		DiscoveryModel:          strings.TrimSpace(os.Getenv("SHADWAYD_DISCOVERY_MODEL")),
		ThreadExecutionModel:    strings.TrimSpace(os.Getenv("SHADWAYD_THREAD_EXECUTION_MODEL")),
		AuthorModel:             strings.TrimSpace(os.Getenv("SHADWAYD_AUTHOR_MODEL")),

		RetellAPIKey:             os.Getenv("SHADWAYD_RETELL_API_KEY"),
		RetellAgentID:            strings.TrimSpace(os.Getenv("SHADWAYD_RETELL_AGENT_ID")),
		RetellAgentVersion:       envInt("SHADWAYD_RETELL_AGENT_VERSION"),
		TelnyxAPIKey:             os.Getenv("SHADWAYD_TELNYX_API_KEY"),
		TelnyxConnectionID:       strings.TrimSpace(os.Getenv("SHADWAYD_TELNYX_CONNECTION_ID")),
		TelnyxMessagingProfileID: strings.TrimSpace(os.Getenv("SHADWAYD_TELNYX_MESSAGING_PROFILE_ID")),
		TelnyxPublicKey:          strings.TrimSpace(os.Getenv("SHADWAYD_TELNYX_PUBLIC_KEY")),
		SMSInboundAck:            envBoolOr("SHADWAYD_SMS_INBOUND_ACK", false),
		SIPTerminationURI:        strings.TrimSpace(os.Getenv("SHADWAYD_SIP_TERMINATION_URI")),
		SIPUsername:              os.Getenv("SHADWAYD_SIP_AUTH_USERNAME"),
		SIPPassword:              os.Getenv("SHADWAYD_SIP_AUTH_PASSWORD"),

		SteelAPIKey:           os.Getenv("SHADWAYD_STEEL_API_KEY"),
		SteelBaseURL:          strings.TrimSpace(os.Getenv("SHADWAYD_STEEL_BASE_URL")),
		ExaAPIKey:             os.Getenv("SHADWAYD_EXA_API_KEY"),
		ExaBaseURL:            strings.TrimSpace(os.Getenv("SHADWAYD_EXA_BASE_URL")),
		BrowserModel:          envOr("SHADWAYD_BROWSER_MODEL", "anthropic/claude-sonnet-4-5"),
		BrowserMaxSteps:       envInt("SHADWAYD_BROWSER_MAX_STEPS"),
		BrowserMaxMinutes:     envInt("SHADWAYD_BROWSER_MAX_MINUTES"),
		BrowserSessionMinutes: envIntOr("SHADWAYD_BROWSER_SESSION_MINUTES", 15),
		BrowserFramesBucket:   strings.TrimSpace(os.Getenv("SHADWAYD_BROWSER_FRAMES_BUCKET")),
		BrowserAdvisoryDomain: parseList(os.Getenv("SHADWAYD_BROWSER_ADVISORY_DOMAINS")),
		BrowserConcurrency:    envInt("SHADWAYD_BROWSER_RUN_CONCURRENCY"),
		BrowserProxyAddr:      strings.TrimSpace(os.Getenv("SHADWAYD_BROWSER_PROXY_ADDR")),
		BrowserProxyPublicURL: strings.TrimSpace(os.Getenv("SHADWAYD_BROWSER_PROXY_PUBLIC_URL")),
		BrowserDriver:         envOr("SHADWAYD_BROWSER_DRIVER", BrowserDriverPixel),
		BrowserdURL:           strings.TrimSpace(os.Getenv("SHADWAYD_BROWSERD_URL")),
		BrowserdToken:         os.Getenv("SHADWAYD_BROWSERD_TOKEN"),

		DrainTimeout: envDurationOr("SHADWAYD_DRAIN_TIMEOUT", 8*time.Second),

		ObjectStoreEndpoint:  strings.TrimSpace(os.Getenv("SHADWAYD_OBJECT_STORE_ENDPOINT")),
		ObjectStoreBucket:    strings.TrimSpace(os.Getenv("SHADWAYD_OBJECT_STORE_BUCKET")),
		ObjectStoreRegion:    strings.TrimSpace(os.Getenv("SHADWAYD_OBJECT_STORE_REGION")),
		ObjectStoreAccessKey: os.Getenv("SHADWAYD_OBJECT_STORE_ACCESS_KEY"),
		ObjectStoreSecretKey: os.Getenv("SHADWAYD_OBJECT_STORE_SECRET_KEY"),
		ArtifactMaxBytes:     int64(envIntOr("SHADWAYD_ARTIFACT_MAX_BYTES", 100<<20)),
		ArtifactTextMaxBytes: envIntOr("SHADWAYD_ARTIFACT_TEXT_MAX_BYTES", 512<<10),
		ArtifactSignedURLTTL: envDurationOr("SHADWAYD_ARTIFACT_SIGNED_URL_TTL", 10*time.Minute),
	}
	for _, src := range []struct {
		env string
		dst *map[string][]string
	}{
		{"SHADWAYD_OPENROUTER_MODEL_FEATURES", &c.OpenRouterModelFeatures},
		{"SHADWAYD_DASHSCOPE_MODEL_FEATURES", &c.DashScopeModelFeatures},
	} {
		features, err := parseModelFeatures(src.env, os.Getenv(src.env))
		if err != nil {
			return Config{}, err
		}
		*src.dst = features
	}
	if c.DiscoveryModel == "" && c.OpenRouterAPIKey != "" {
		c.DiscoveryModel = "openrouter/deepseek/deepseek-v4.1-flash"
	}
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// modelFeatureNames is the closed vocabulary the *_MODEL_FEATURES variables
// accept. It mirrors the model driver port's feature set by name so the config
// package need not import it; the composition root maps the strings.
var modelFeatureNames = map[string]bool{"tools": true, "vision": true}

// parseModelFeatures reads "model=feat,feat;model=feat" into an operator
// feature ceiling. It is strict where the other list parsers are lenient: this
// value is an authorization statement about which models may reason, and a
// typo that silently dropped an entry would be indistinguishable from a
// deliberate omission. A model may carry no features ("m=") to mean text only.
// env names the variable for error messages.
func parseModelFeatures(env, raw string) (map[string][]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	out := make(map[string][]string)
	for entry := range strings.SplitSeq(raw, ";") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		model, list, ok := strings.Cut(entry, "=")
		model = strings.TrimSpace(model)
		if !ok || model == "" {
			return nil, fmt.Errorf("config: %s entry %q is not \"model=features\"", env, entry)
		}
		if _, dup := out[model]; dup {
			return nil, fmt.Errorf("config: %s lists %q twice", env, model)
		}
		var feats []string
		for f := range strings.SplitSeq(list, ",") {
			f = strings.TrimSpace(f)
			if f == "" {
				continue
			}
			if !modelFeatureNames[f] {
				return nil, fmt.Errorf("config: %s: %q is not a model feature (tools, vision)", env, f)
			}
			feats = append(feats, f)
		}
		out[model] = feats
	}
	return out, nil
}

// BillingEnabled reports whether Metronome and Stripe are both configured.
func (c Config) BillingEnabled() bool {
	return c.MetronomeBearerToken != "" && c.StripeSecretKey != ""
}

// validateBilling refuses half-configured billing: running with only one
// provider would meter usage nobody can pay for, or take cards for plans that
// are never rated.
func (c Config) validateBilling() error {
	if (c.MetronomeBearerToken == "") != (c.StripeSecretKey == "") {
		return fmt.Errorf("config: set both METRONOME_BEARER_TOKEN and STRIPE_SECRET_KEY, or neither")
	}
	if !c.BillingEnabled() {
		return nil
	}
	if strings.TrimSpace(c.MetronomeConfig) == "" {
		return fmt.Errorf("config: SHADWAYD_METRONOME_CONFIG is required when billing is enabled")
	}
	if u, err := url.Parse(c.BillingReturnURL); err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("config: SHADWAYD_BILLING_RETURN_URL must be an https URL when billing is enabled")
	}
	if c.ServesAPI() && (c.MetronomeWebhookSecret == "" || c.StripeWebhookSecret == "") {
		return fmt.Errorf("config: METRONOME_WEBHOOK_SECRET and STRIPE_WEBHOOK_SECRET are required when billing is enabled")
	}
	return nil
}

// Validate checks the configuration is internally consistent and complete for the
// selected run mode. Every mode needs the application database, the signing seed
// (the API signs mandates, the worker verifies them on load), and the application
// encryption key. A worker additionally needs the system database.
func (c Config) Validate() error {
	if c.ServesAPI() && c.ClerkJWTKey != "" && len(c.ClerkAuthorizedParties) == 0 {
		return fmt.Errorf("config: Clerk authorized parties required with session verification")
	}
	if err := c.validateBilling(); err != nil {
		return err
	}
	switch c.RunMode {
	case RunModeAPI, RunModeWorker, RunModeBoth:
	default:
		return fmt.Errorf("config: SHADWAYD_RUN_MODE %q is not one of api, worker, both", c.RunMode)
	}
	if c.AppDatabaseURL == "" {
		return fmt.Errorf("config: SHADWAYD_APP_DATABASE_URL is required")
	}
	switch c.BrowserDriver {
	case "", BrowserDriverPixel:
	case BrowserDriverDOM:
		if c.BrowserdURL == "" || c.BrowserdToken == "" {
			return fmt.Errorf("config: SHADWAYD_BROWSER_DRIVER=dom needs SHADWAYD_BROWSERD_URL and SHADWAYD_BROWSERD_TOKEN")
		}
	default:
		return fmt.Errorf("config: SHADWAYD_BROWSER_DRIVER %q is not one of pixel, dom", c.BrowserDriver)
	}
	if c.HTTPAddr != "" {
		if _, _, err := net.SplitHostPort(c.HTTPAddr); err != nil {
			return fmt.Errorf("config: SHADWAYD_HTTP_ADDR %q is not a valid listen address: %w", c.HTTPAddr, err)
		}
	}
	// Required in every mode: the API needs the key to sign new mandates, the worker
	// needs it to verify each mandate's signed authority on load (verify-on-read).
	if c.SigningSeed == "" {
		return fmt.Errorf("config: SHADWAYD_SIGNING_SEED is required to sign and verify mandates")
	}
	if c.WebhookMasterKey == "" {
		return fmt.Errorf("config: SHADWAYD_WEBHOOK_MASTER_KEY is required to encrypt application secrets")
	}
	if c.ServesAPI() && c.ClerkJWTKey != "" && len(c.ClerkAuthorizedParties) == 0 {
		return fmt.Errorf("config: SHADWAYD_CLERK_AUTHORIZED_PARTIES is required when SHADWAYD_CLERK_JWT_KEY is set")
	}
	if c.RegistrationMode != "" && c.RegistrationMode != "invite_only" && c.RegistrationMode != "open" && c.RegistrationMode != "disabled" {
		return fmt.Errorf("config: invalid SHADWAYD_REGISTRATION_MODE")
	}
	if c.AdmissionDefaultPlan != "" && c.AdmissionDefaultPlan != "none" {
		if _, err := billingplan.Standard(billingplan.Name(c.AdmissionDefaultPlan)); err != nil {
			return fmt.Errorf("config: SHADWAYD_ADMISSION_DEFAULT_PLAN must be sandbox, developer, scale or none")
		}
	}
	for _, addon := range c.SelfServeAddons {
		if _, ok := entitlements.Addons[addon]; !ok {
			return fmt.Errorf("config: SHADWAYD_SELF_SERVE_ADDONS entry %q is not an add-on", addon)
		}
	}
	for _, origin := range c.MailboxReturnURLOrigins {
		// Exact origins only: the mailbox service compares scheme://host[:port]
		// verbatim, so a path or a trailing slash would silently never match.
		if !exactOrigin(origin) {
			return fmt.Errorf("config: SHADWAYD_MAILBOX_RETURN_URL_ORIGINS entry %q must be a lowercase origin like https://app.example.com", origin)
		}
	}
	for _, origin := range c.CORSAllowedOrigins {
		// The browser sends Origin as scheme://host[:port] and CORS compares it
		// verbatim, so anything else would silently never match.
		if !exactOrigin(origin) {
			return fmt.Errorf("config: SHADWAYD_CORS_ALLOWED_ORIGINS entry %q must be a lowercase origin like https://app.example.com", origin)
		}
	}
	if c.ServesAPI() && c.ThreadModel != "" && c.ThreadExecutionModel == "" {
		return fmt.Errorf("config: SHADWAYD_THREAD_EXECUTION_MODEL is required with SHADWAYD_THREAD_MODEL: it is the model the jobs a thread starts run on")
	}
	if c.ApprovalDigestHourUTC < 0 || c.ApprovalDigestHourUTC > 23 {
		return fmt.Errorf("config: SHADWAYD_APPROVAL_DIGEST_HOUR_UTC %d must be an hour from 0 to 23", c.ApprovalDigestHourUTC)
	}
	if c.AppBaseURL != "" {
		u, err := url.Parse(c.AppBaseURL)
		// Emails append paths to it, so a path or query here would produce
		// links that silently miss the dashboard's routes.
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return fmt.Errorf("config: SHADWAYD_APP_BASE_URL %q must be an origin like https://app.example.com", c.AppBaseURL)
		}
	}
	if c.AdmissionProxyKey != "" {
		if len(c.AdmissionProxyKey) < 32 || c.ClerkJWTKey == "" || c.ClerkSecretKey == "" || c.AdmissionSiteURL == "" {
			return fmt.Errorf("config: admission requires a 32+ character proxy key, Clerk keys and a site URL")
		}
		site, err := url.Parse(c.AdmissionSiteURL)
		if err != nil || site.Host == "" || site.Scheme != "https" || site.RawQuery != "" || site.Fragment != "" || site.User != nil || (site.Path != "" && site.Path != "/") {
			return fmt.Errorf("config: admission site URL must be an HTTPS origin")
		}
	}

	// The key provider must be a known one, and gcpkms must name its key. There is
	// no deployment-wide live flag to gate on: a single deployment serves both
	// live and test records, so "no live secret under the local master key" is
	// enforced per value at wrap time in protectedstore, not here.
	switch c.ProtectedKeyProvider {
	case "", "local": // empty is the local default Load fills in
	case "gcpkms":
		if c.ProtectedKMSKey == "" {
			return fmt.Errorf("config: SHADWAYD_PROTECTED_KMS_KEY is required when SHADWAYD_PROTECTED_KEY_PROVIDER is gcpkms")
		}
		// The live provider demands a separately-privileged protected pool: the
		// boot probe refuses to start if it shares a role with the app pool, so a
		// missing DSN here would only fail later and more obscurely.
		if c.ProtectedDatabaseURL == "" {
			return fmt.Errorf("config: SHADWAYD_PROTECTED_DATABASE_URL is required when SHADWAYD_PROTECTED_KEY_PROVIDER is gcpkms")
		}
	default:
		return fmt.Errorf("config: SHADWAYD_PROTECTED_KEY_PROVIDER %q is not one of local, gcpkms", c.ProtectedKeyProvider)
	}
	if c.runsWorker() && c.SystemDatabaseURL == "" {
		return fmt.Errorf("config: SHADWAYD_SYSTEM_DATABASE_URL is required to run the durable worker")
	}
	if c.WorkflowConcurrency < 0 {
		return fmt.Errorf("config: SHADWAYD_WORKFLOW_CONCURRENCY must not be negative")
	}
	if c.IngressDrainConcurrency < 0 || c.IngressOrgPerSecond < 0 {
		return fmt.Errorf("config: SHADWAYD_INGRESS_DRAIN_CONCURRENCY and SHADWAYD_INGRESS_ORG_RPS must not be negative")
	}
	if c.OperationConcurrency < 0 || c.OperationOrgCap < 0 {
		return fmt.Errorf("config: SHADWAYD_OPERATION_CONCURRENCY and SHADWAYD_OPERATION_ORG_CAP must not be negative")
	}
	// DBOS holds one pooled connection for its notification listener, so its
	// pool needs room for at least one working connection beside it.
	if c.AppDBMaxConns == 1 || c.AppDBMaxConns < 0 || c.SystemDBMaxConns == 1 || c.SystemDBMaxConns < 0 {
		return fmt.Errorf("config: SHADWAYD_DB_MAX_CONNS and SHADWAYD_SYSTEM_DB_MAX_CONNS must be at least 2")
	}
	if c.AppDBMinConns < 0 || c.AppDBMinConns > c.AppPoolSize() {
		return fmt.Errorf("config: SHADWAYD_DB_MIN_CONNS must be between 0 and the app pool size (%d)", c.AppPoolSize())
	}
	if c.DBMaxConnIdleTime < 0 || c.DBMaxConnLifetime < 0 || c.DBConnectionBudget < 0 {
		return fmt.Errorf("config: SHADWAYD_DB_MAX_CONN_IDLE_TIME, _MAX_CONN_LIFETIME, and SHADWAYD_DB_CONNECTION_BUDGET must not be negative")
	}
	if c.DBConnectionBudget > 0 && c.ConnectionsPerProcess() > c.DBConnectionBudget {
		return fmt.Errorf("config: this process would hold %d database connections, over SHADWAYD_DB_CONNECTION_BUDGET %d; lower SHADWAYD_DB_MAX_CONNS or SHADWAYD_SYSTEM_DB_MAX_CONNS",
			c.ConnectionsPerProcess(), c.DBConnectionBudget)
	}
	if c.ObjectStoreEndpoint != "" {
		if c.ObjectStoreBucket == "" || c.ObjectStoreAccessKey == "" || c.ObjectStoreSecretKey == "" {
			return fmt.Errorf("config: SHADWAYD_OBJECT_STORE_BUCKET, _ACCESS_KEY, and _SECRET_KEY are required with SHADWAYD_OBJECT_STORE_ENDPOINT")
		}
	}
	// Zero means "use the default"; Load fills the defaults, and a Config built
	// in code may leave them zero. Only a negative value is a configuration error.
	if c.ArtifactMaxBytes < 0 || c.ArtifactTextMaxBytes < 0 || c.ArtifactSignedURLTTL < 0 {
		return fmt.Errorf("config: SHADWAYD_ARTIFACT_MAX_BYTES, _TEXT_MAX_BYTES, and _SIGNED_URL_TTL must not be negative")
	}
	return nil
}

// ServesAPI reports whether this process brings up the HTTP edge.
func (c Config) ServesAPI() bool { return c.servesAPI() }

// Pool defaults. DefaultDBMaxConns sizes each pool when unset: one both-mode
// process then holds ConnectionsPerProcess() = 24, so the two processes of a
// rolling deploy hold 48, inside a small instance's 50. Idle and lifetime match
// what DBOS already chose for its own pool, now applied to both.
const (
	DefaultDBMaxConns        int32 = 8
	DefaultDBMinConns        int32 = 1
	DefaultDBMaxConnIdleTime       = 5 * time.Minute
	DefaultDBMaxConnLifetime       = time.Hour
)

// Fixed connections outside the sized pools. They are counted here, next to
// the pool sizes, so ConnectionsPerProcess is the one place the budget is
// computed.
const (
	// ProtectedPoolConns is the protected-data pool's fixed size.
	ProtectedPoolConns = 4
	// listenerConns is one dedicated LISTEN connection per listener: the API
	// has its stream waker; the worker has its admission waker and the control
	// plane that serves API-only processes.
	listenerConns = 1
	// systemReadinessConns is the worker's one-connection /readyz probe pool
	// on the DBOS database.
	systemReadinessConns = 1
)

// ConnectionsPerProcess is the most database connections one process in this
// configuration holds at once, across every pool and dedicated connection, on
// the app and DBOS databases together. Multiply by the number of instances
// that can run at once, rolling-deploy surge included, to size
// max_connections.
func (c Config) ConnectionsPerProcess() int {
	n := int(c.AppPoolSize()) + ProtectedPoolConns
	if c.servesAPI() {
		n += listenerConns
	}
	if c.runsWorker() {
		n += int(c.SystemPoolSize()) + systemReadinessConns + 2*listenerConns
	}
	return n
}

// Operation runner defaults. A worker drives up to 32 operations at once; one
// workspace may hold at most half of that across the fleet, so a second tenant
// always finds room even when the first has a deep backlog.
const (
	DefaultOperationConcurrency = 32
	DefaultOperationOrgCap      = 16
)

// AppPoolSize is the app database pool cap.
func (c Config) AppPoolSize() int32 { return orDefault(c.AppDBMaxConns) }

// SystemPoolSize is the DBOS system database pool cap.
func (c Config) SystemPoolSize() int32 { return orDefault(c.SystemDBMaxConns) }

func orDefault(n int32) int32 {
	if n == 0 {
		return DefaultDBMaxConns
	}
	return n
}

// RunsWorker reports whether this process brings up the DBOS worker.
func (c Config) RunsWorker() bool { return c.runsWorker() }

func (c Config) servesAPI() bool  { return c.RunMode == RunModeAPI || c.RunMode == RunModeBoth }
func (c Config) runsWorker() bool { return c.RunMode == RunModeWorker || c.RunMode == RunModeBoth }

// parseKeyValues reads a "k1=v1,k2=v2" list into a map, tolerating surrounding
// whitespace and dropping malformed entries. An empty input yields nil, which
// downstream reads as "no toolkits configured".
func parseKeyValues(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := make(map[string]string)
	for _, pair := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(pair, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok || k == "" || v == "" {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// parseList reads a comma-separated list, tolerating surrounding whitespace
// and dropping empty entries. An empty input yields nil.
func parseList(raw string) []string {
	var out []string
	for _, item := range strings.Split(raw, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// envInt reads an integer env var, returning 0 when unset or unparseable — the
// caller treats 0 as "unset" (an unpinned voice-agent version).
func envInt(key string) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0
	}
	return n
}

// envIntOr reads an integer env var and returns fallback when it is unset or
// not an integer.
func envIntOr(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

// envFloatOr reads a floating-point env var and returns fallback when it is unset
// or not a number.
func envFloatOr(key string, fallback float64) float64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return fallback
	}
	return f
}

// envBoolOr reads a boolean env var ("true"/"false", "1"/"0") and returns
// fallback when it is unset or not a recognized boolean.
func envBoolOr(key string, fallback bool) bool {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return fallback
	}
	return b
}

// envDurationOr reads a Go duration env var ("10m", "1h") and returns fallback
// when it is unset or not a duration.
func envDurationOr(key string, fallback time.Duration) time.Duration {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return fallback
	}
	return d
}

// httpAddr selects an explicit Shadway address first, then the PORT convention
// supplied by managed deployment platforms, and finally the local default.
// Binding the empty host exposes the server on every container interface.
func httpAddr() string {
	if addr := strings.TrimSpace(os.Getenv("SHADWAYD_HTTP_ADDR")); addr != "" {
		return addr
	}
	if port := strings.TrimSpace(os.Getenv("PORT")); port != "" {
		return ":" + port
	}
	return ":8080"
}

// exactOrigin reports whether origin is a bare lowercase scheme://host[:port].
func exactOrigin(origin string) bool {
	u, err := url.Parse(origin)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.Path == "" &&
		u.RawQuery == "" && u.Fragment == "" && u.User == nil && origin == strings.ToLower(origin)
}
