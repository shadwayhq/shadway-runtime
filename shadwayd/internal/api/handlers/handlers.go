// Package handlers implements the contract's operations. Each handler does only
// HTTP-shaped work: pull the principal and the typed request off the wire, call
// one service use-case, and map the result (or the error) back to the generated
// response type. The rules live in the service; the persistence lives in
// storage; this layer is the translation between them and the wire.
package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connections"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelconnections"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/modelpolicy"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/notify"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipients"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ruleproposals"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/threads"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workspacelimits"
)

// Server implements the whole contract. It embeds the not-implemented stubs and
// overrides them one resource at a time, so it always satisfies the generated
// interface even while operations are still being built.
type Server struct {
	unimplemented

	billing          *service.Billing
	billingLimits    *service.BillingLimits
	recipients       *recipients.Service
	modelConnections *modelconnections.Service
	// modelPolicy is nil in wiring that predates it (tests); the Models
	// endpoints then report themselves unavailable.
	modelPolicy *modelpolicy.Service
	// workspaceLimits is nil in wiring that predates it (tests); its
	// endpoints then report themselves unavailable.
	workspaceLimits *workspacelimits.Service
	// notifications is nil in wiring that predates it (tests); the
	// notification preference endpoints then report themselves unavailable.
	notifications *notify.Service
	identity      *service.Identity
	agents        *service.Agents
	capabilities  *service.Capabilities
	actors        *service.Actors
	events        *service.Events
	webhooks      *service.Webhooks
	mandates      *service.Mandates
	approvals     *service.Approvals
	commitments   *service.Commitments
	evidence      *service.Evidence
	artifacts     *service.Artifacts
	sources       *service.Sources
	facts         *service.Facts
	epistemics    *service.Epistemics
	operations    *service.Operations
	// workspaceRoles is nil in wiring that predates it (tests); the role
	// endpoints then report themselves unavailable.
	workspaceRoles *service.WorkspaceRoles
	// approvalRouting and autonomy are nil in wiring that predates them
	// (tests); their endpoints then report themselves unavailable.
	approvalRouting *service.ApprovalRouting
	autonomy        *service.Autonomy
	// rules is the workspace's rules and company lists.
	rules *service.WorkspaceRules
	// ruleProposals are rules Shadway wrote from a conversation. Nil leaves
	// their endpoints reporting unavailable.
	ruleProposals *ruleproposals.Service
	// people is nil in wiring that predates it (tests); its endpoints then
	// report themselves unavailable.
	people *service.People
	// phoneResources is nil when the phone provider is not configured; its handlers
	// answer "no such number" / "capability unavailable" rather than failing.
	phoneResources *service.PhoneResources
	// mailboxResources is nil when the mailbox provider is not configured.
	mailboxResources *service.MailboxResources
	// addons is nil in API wiring that predates it (tests); its handlers then
	// report add-ons as unavailable.
	addons        *service.Addons
	browserRuns   *service.BrowserRuns
	calls         *service.Calls
	emails        *service.Emails
	phoneSettings *service.PhoneSettings
	protected     *service.Protected
	// auditEvents is nil in wiring that predates it (tests); the audit log
	// then reports itself unavailable.
	auditEvents *service.AuditEvents
	// attention is nil in wiring that predates it (tests); lists are then
	// empty.
	attention *service.Attention
	contacts  *service.Contacts
	// threads is nil in wiring that predates it (tests); the thread
	// endpoints then report themselves unavailable.
	threads *threads.Service
	// recipes is nil when custom actions and automations are not wired; their
	// endpoints then report themselves unavailable.
	recipes *service.Recipes
	// workspaceEvents is nil in wiring that predates it; the list is empty.
	workspaceEvents *service.WorkspaceEvents
	// connections is nil when the deployment has no connector wiring; the
	// connection endpoints then report themselves unavailable.
	connections *connections.Service
}

// Deps are the service use-cases the handlers translate to and from the wire.
// Passing them as a named struct keeps the wiring self-documenting as resources
// are added — a new resource adds a field, never another positional argument.
type Deps struct {
	Billing          *service.Billing
	BillingLimits    *service.BillingLimits
	Recipients       *recipients.Service
	ModelConnections *modelconnections.Service
	ModelPolicy      *modelpolicy.Service
	WorkspaceLimits  *workspacelimits.Service
	Notifications    *notify.Service
	Identity         *service.Identity
	Agents           *service.Agents
	Capabilities     *service.Capabilities
	Actors           *service.Actors
	Events           *service.Events
	Webhooks         *service.Webhooks
	Mandates         *service.Mandates
	Approvals        *service.Approvals
	Commitments      *service.Commitments
	Evidence         *service.Evidence
	Artifacts        *service.Artifacts
	Sources          *service.Sources
	Facts            *service.Facts
	Epistemics       *service.Epistemics
	Operations       *service.Operations
	PhoneResources   *service.PhoneResources
	MailboxResources *service.MailboxResources
	Addons           *service.Addons
	BrowserRuns      *service.BrowserRuns
	Calls            *service.Calls
	Emails           *service.Emails
	PhoneSettings    *service.PhoneSettings
	Protected        *service.Protected
	AuditEvents      *service.AuditEvents
	Attention        *service.Attention
	Contacts         *service.Contacts
	Threads          *threads.Service
	// Approval routing and autonomy.
	WorkspaceRoles  *service.WorkspaceRoles
	ApprovalRouting *service.ApprovalRouting
	Autonomy        *service.Autonomy
	Rules           *service.WorkspaceRules
	RuleProposals   *ruleproposals.Service
	People          *service.People
	Recipes         *service.Recipes
	WorkspaceEvents *service.WorkspaceEvents
	Connections     *connections.Service
}

// NewServer wires the handlers to their services.
func NewServer(d Deps) *Server {
	return &Server{
		billing:          d.Billing,
		billingLimits:    d.BillingLimits,
		recipients:       d.Recipients,
		modelConnections: d.ModelConnections,
		modelPolicy:      d.ModelPolicy,
		workspaceLimits:  d.WorkspaceLimits,
		notifications:    d.Notifications,
		identity:         d.Identity,
		agents:           d.Agents,
		capabilities:     d.Capabilities,
		actors:           d.Actors,
		events:           d.Events,
		webhooks:         d.Webhooks,
		mandates:         d.Mandates,
		approvals:        d.Approvals,
		commitments:      d.Commitments,
		evidence:         d.Evidence,
		artifacts:        d.Artifacts,
		sources:          d.Sources,
		facts:            d.Facts,
		epistemics:       d.Epistemics,
		operations:       d.Operations,
		phoneResources:   d.PhoneResources,
		mailboxResources: d.MailboxResources,
		addons:           d.Addons,
		browserRuns:      d.BrowserRuns,
		calls:            d.Calls,
		emails:           d.Emails,
		phoneSettings:    d.PhoneSettings,
		protected:        d.Protected,
		auditEvents:      d.AuditEvents,
		attention:        d.Attention,
		contacts:         d.Contacts,
		threads:          d.Threads,
		// Approval routing and autonomy.
		workspaceRoles:  d.WorkspaceRoles,
		people:          d.People,
		approvalRouting: d.ApprovalRouting,
		autonomy:        d.Autonomy,
		rules:           d.Rules,
		ruleProposals:   d.RuleProposals,
		recipes:         d.Recipes,
		workspaceEvents: d.WorkspaceEvents,
		connections:     d.Connections,
	}
}

// Compile-time proof the server implements every contract operation. If the
// contract adds one, this fails to build until a handler or a stub covers it.
var _ gen.StrictServerInterface = (*Server)(nil)

// errNoPrincipal marks the wiring bug of a handler running outside the auth
// middleware. It can only fire if the chain is assembled wrong.
var errNoPrincipal = errors.New("handlers: no authenticated principal in context")

// principal returns the authenticated caller, or an internal error if auth did
// not run — which is a wiring mistake, not a caller condition.
func principal(ctx context.Context) (reqctx.Principal, error) {
	p, ok := reqctx.PrincipalFrom(ctx)
	if !ok {
		return reqctx.Principal{}, apierror.Internal(errNoPrincipal)
	}
	return p, nil
}

// derefStr returns the pointed-to string, or "" when the pointer is nil — for
// optional query parameters and optional body fields that default to empty.
func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// derefSlice returns the pointed-to slice, or nil when absent.
func derefSlice[T any](p *[]T) []T {
	if p == nil {
		return nil
	}
	return *p
}

// nextCursor maps a page's resume cursor to the wire's nullable next_cursor: an
// empty cursor (no further page) becomes JSON null, matching the contract.
func nextCursor(c string) *string {
	if c == "" {
		return nil
	}
	return &c
}
