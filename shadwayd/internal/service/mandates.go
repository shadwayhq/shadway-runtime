package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mandateview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcecatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Starter begins a durable mandate run. The composition root backs it with the
// DBOS runtime (RunWorkflow keyed by the task id). Start must be idempotent for a
// task id because the service retries that exact identity after an ambiguous
// scheduler result; it must never allocate an identity of its own.
type Starter interface {
	Start(ctx context.Context, taskID string) error
}

// ModelChecker reports whether a qualified model id ("vendor/model") has a
// registered driver. The service validates the agent's model at creation so an
// unrunnable model is a clean rejection at the boundary, not a failure deep in the
// durable loop where the caller can no longer see it.
type ModelChecker interface {
	Supports(model string) bool
}

// WorkspaceLimiter applies a workspace's default limits to a task authority
// before it is compiled: it rejects spend the workspace forbids and tightens
// the rest. namespaces are the capability namespaces the authority grants. The
// app implements it over workspacelimits; nil applies no workspace limits.
type WorkspaceLimiter interface {
	ConstrainAuthority(ctx context.Context, orgID string, a gen.Authority) (gen.Authority, error)
}

// Errors the create path returns for the handler to map to precise HTTP failures.
// A capability error carries the offending name so the response can name it.
var (
	// ErrAgentNotFound is returned when the referenced agent does not exist for the
	// caller. The handler maps it to a 400 on the `agent` parameter.
	ErrAgentNotFound = errors.New("service: agent not found")
	// ErrModelUnsupported is returned when the agent's model has no registered
	// driver. The handler maps it to 422 model_unsupported.
	ErrModelUnsupported = errors.New("service: model not supported")
)

// CapabilityUnknownError names a granted capability that is not registered for the
// caller — a 422 capability_unknown.
type CapabilityUnknownError struct{ Name string }

func (e *CapabilityUnknownError) Error() string {
	return "service: capability not registered: " + e.Name
}

// CapabilityNotGrantedError names an authority capability the agent does not itself
// grant — a mandate cannot widen its agent's reach. The handler maps it to a 400 on
// `authority.capabilities`.
type CapabilityNotGrantedError struct{ Name string }

func (e *CapabilityNotGrantedError) Error() string {
	return "service: capability not granted by agent: " + e.Name
}

// Mandates is the use-cases behind the mandate endpoints: it turns a public
// authority into a signed, running mandate. It owns the create pipeline — validate,
// pin the agent and capability revisions, compile the ontology, sign, persist, and
// start the durable run — and the scoped reads behind GET and list.
type Mandates struct {
	store             *storage.Store
	signer            shadway.Signer
	models            ModelChecker
	starter           Starter
	clock             shadway.Clock
	sources           *sourcecatalog.Catalog
	limits            WorkspaceLimiter
	capabilityChecker CapabilityGrantChecker
	approvalDefaults  ApprovalDefaulter
	configWaker       ConfigurationWaker
}

// ConfigurationWaker wakes a running task whose configuration changed, so a
// person's new instructions reach it now rather than when whatever it waits
// on next reports back. Best effort: the task reloads its configuration on
// every wake, so a wake that does not arrive delays the change, never loses it.
type ConfigurationWaker interface {
	ConfigurationChanged(ctx context.Context, mandateID string, version int32)
}

// UseConfigurationWaker sets how a configuration change reaches the running
// task; nil leaves the task to see it on its next wake.
func (s *Mandates) UseConfigurationWaker(w ConfigurationWaker) {
	s.configWaker = w
}

// ApprovalDefaulter gives an authority the workspace's default approval
// routing when it names none, and checks the routes it names. The app
// implements it with ApprovalRouting; nil leaves routing as the caller wrote it.
type ApprovalDefaulter interface {
	ApplyApprovalDefaults(ctx context.Context, orgID, mode string, a gen.Authority) (gen.Authority, error)
}

// UseApprovalDefaults wires the workspace's default approval routing into
// every authority the service signs. Call it before serving.
func (s *Mandates) UseApprovalDefaults(d ApprovalDefaulter) {
	s.approvalDefaults = d
}

// NewMandates builds the mandate use-cases. All collaborators are required: the
// signer makes authority tamper-evident, the model checker gates the model, the
// starter runs the loop, the clock stamps the created event, and the source
// catalog resolves the authority's source names to instances. limits may be nil
// in wiring with no workspace limits. The optional capability checker supplies
// deployment/billing diagnostics in the serving path.
func NewMandates(store *storage.Store, signer shadway.Signer, models ModelChecker, starter Starter, clock shadway.Clock, sources *sourcecatalog.Catalog, limits WorkspaceLimiter, checkers ...CapabilityGrantChecker) *Mandates {
	s := &Mandates{store: store, signer: signer, models: models, starter: starter, clock: clock, sources: sources, limits: limits}
	if len(checkers) > 0 {
		s.capabilityChecker = checkers[0]
	}
	return s
}

// resolveSources maps each Authority.sources entry to an instance of the
// organization. An unknown name is the caller's error and names the field.
func (s *Mandates) resolveSources(ctx context.Context, orgID, mode string, grants *[]gen.SourceGrant) ([]ontology.Source, error) {
	if grants == nil || len(*grants) == 0 {
		return nil, nil
	}
	out := make([]ontology.Source, 0, len(*grants))
	for i, g := range *grants {
		si, err := s.sources.Resolve(ctx, orgID, mode, g.Source)
		if errors.Is(err, sourcecatalog.ErrUnknownSource) {
			return nil, &ontology.Error{
				Code:  ontology.CodeInvalidParameter,
				Param: fmt.Sprintf("authority.sources[%d].source", i),
				Msg:   fmt.Sprintf("%q is not a source of this organization: %v", g.Source, err),
			}
		}
		if err != nil {
			return nil, err
		}
		var scope source.Scope
		if g.Scope != nil {
			if g.Scope.Include != nil {
				scope.Include = *g.Scope.Include
			}
			if g.Scope.Exclude != nil {
				scope.Exclude = *g.Scope.Exclude
			}
		}
		out = append(out, ontology.Source{Name: g.Source, InstanceID: si.Instance.ID, Scope: scope})
	}
	return out, nil
}

// NewMandate is a create request, already parsed from the wire. Authority is the
// public policy to compile; a nil field inside it means "no limit of this kind".
type NewMandate struct {
	// ID reserves the mandate's id so a retried create converges on one
	// mandate. Empty mints a fresh id; a taken id fails with
	// storage.ErrAlreadyExists.
	ID        string
	AgentID   string
	Objective string
	Guidance  []string
	Deadline  *time.Time
	ExpiresAt *time.Time
	Authority gen.Authority
	Metadata  map[string]string
	// PendingWake, when set, is the event the first run starts on: a job the
	// runtime opens because of an inbound message plans with that message in
	// hand instead of receiving it as a later signal.
	PendingWake *agent.Signal
}

// CreateMandate compiles, signs, persists, and starts a mandate for the caller. The
// four writes (mandate, authority v1, first task, created event) commit in one
// transaction inside storage; the durable run is started after that transaction
// commits — a separate fault domain the reconcile worker (Phase 10) repairs if the
// start is lost. It returns the created mandate's head for the response.
func (s *Mandates) CreateMandate(ctx context.Context, orgID, mode, actorID string, n NewMandate) (storage.Mandate, error) {
	initialState, err := initialRunState(n.PendingWake)
	if err != nil {
		return storage.Mandate{}, err
	}
	agent, err := s.store.GetAgent(ctx, n.AgentID, orgID, mode)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.Mandate{}, ErrAgentNotFound
	}
	if err != nil {
		return storage.Mandate{}, err
	}
	if !s.models.Supports(agent.Model) {
		return storage.Mandate{}, ErrModelUnsupported
	}

	agentRevID, err := s.store.GetAgentRevisionID(ctx, agent.ID, agent.CurrentRevision)
	if err != nil {
		return storage.Mandate{}, fmt.Errorf("service: pin agent revision for %s: %w", agent.ID, err)
	}

	// The authority may attenuate to a subset of the agent's capabilities; absent an
	// explicit list it grants the agent's whole set.
	granted := derefStringSlice(n.Authority.Capabilities)
	if len(granted) == 0 {
		granted = agent.Capabilities
	}
	caps, capRevIDs, err := s.resolveCapabilities(ctx, orgID, mode, agent.Capabilities, granted)
	if err != nil {
		return storage.Mandate{}, err
	}
	sources, err := s.resolveSources(ctx, orgID, mode, n.Authority.Sources)
	if err != nil {
		return storage.Mandate{}, err
	}

	plan, err := s.store.GetPlanEntitlement(ctx, orgID)
	if err != nil && !errors.Is(err, storage.ErrNotFound) {
		return storage.Mandate{}, err
	}
	if err == nil && plan.Limits.MaxLifetimeSeconds > 0 {
		ceiling := s.clock.Now().UTC().Add(time.Duration(plan.Limits.MaxLifetimeSeconds) * time.Second)
		if n.ExpiresAt == nil || n.ExpiresAt.After(ceiling) {
			n.ExpiresAt = &ceiling
		}
	}
	n.Authority, err = s.applyWorkspaceLimits(ctx, orgID, mode, n.Authority)
	if err != nil {
		return storage.Mandate{}, err
	}
	mandateID := n.ID
	if mandateID == "" {
		mandateID = ids.New("mnd")
	}
	taskID := mandateID // the first run's task id is the mandate id (see the tasks schema)

	out, err := ontology.Compile(ontology.Input{
		MandateID: mandateID, TaskID: taskID, Version: 1,
		Principal: orgID, Family: agent.Name,
		Objective: n.Objective, Guidance: n.Guidance,
		Deadline: zeroTime(n.Deadline), ExpiresAt: zeroTime(n.ExpiresAt),
		Authority: n.Authority, Capabilities: caps, Sources: sources,
	})
	if err != nil {
		return storage.Mandate{}, err // *ontology.Error carries the offending param
	}

	signed, err := out.Mandate.Sign(s.signer)
	if err != nil {
		return storage.Mandate{}, fmt.Errorf("service: sign mandate %s: %w", mandateID, err)
	}
	signedDoc, err := json.Marshal(signed)
	if err != nil {
		return storage.Mandate{}, fmt.Errorf("service: marshal signed mandate %s: %w", mandateID, err)
	}
	authorityJSON, err := json.Marshal(n.Authority)
	if err != nil {
		return storage.Mandate{}, fmt.Errorf("service: marshal authority %s: %w", mandateID, err)
	}
	metaJSON, err := marshalMetadata(n.Metadata)
	if err != nil {
		return storage.Mandate{}, err
	}

	guidance := n.Guidance
	if guidance == nil {
		guidance = []string{}
	}
	now := s.clock.Now().UTC()

	created, err := s.createdEvent(orgID, mode, actorID, mandateID, agent, n, authorityJSON, metaJSON, guidance, now)
	if err != nil {
		return storage.Mandate{}, err
	}

	if err := s.store.CreateMandate(ctx, storage.NewMandate{
		MandateID: mandateID, OrgID: orgID, Mode: mode, AgentID: agent.ID,
		AgentRevisionID: agentRevID, CapabilityRevisionIDs: capRevIDs,
		// The planner revision pins how the model was served. In v1 the model id is
		// the whole fingerprint; a driver/config hash joins it when tuning arrives.
		PlannerRevision: agent.Model,
		Objective:       n.Objective, Guidance: guidance,
		Deadline: n.Deadline, ExpiresAt: n.ExpiresAt, CreatedBy: actorID, Metadata: metaJSON,
		InitialState: initialState,
		Authority:    authorityJSON, SignedDocument: signedDoc, Created: created,
	}); err != nil {
		return storage.Mandate{}, err
	}

	// Everything after the transaction is best-effort. In particular, a scheduler
	// error cannot tell us whether DBOS accepted the workflow before the response
	// was lost. Returning a 5xx here would invite the HTTP idempotency layer to run
	// creation again under a fresh mandate id, allowing both workflows to perform
	// real effects. Return the committed resource and let the created-mandate
	// reconciler re-submit this exact task id until DBOS observes it. Start is
	// idempotent on taskID, so an ambiguous success is safe to repeat.
	_ = s.starter.Start(ctx, taskID)

	return storage.Mandate{
		ID: mandateID, OrgID: orgID, Mode: mode, AgentID: agent.ID, AgentName: agent.Name,
		AgentRevisionID: agentRevID, CapabilityRevisionIDs: capRevIDs,
		Objective: n.Objective, Status: string(gen.MandateStatusCreated), AuthorityVersion: 1,
		Deadline: n.Deadline, ExpiresAt: n.ExpiresAt, CreatedBy: actorID,
		Guidance: guidance, Metadata: metaJSON, Authority: authorityJSON,
		CreatedAt: now, UpdatedAt: now,
	}, nil
}

// applyWorkspaceLimits gives an authority the workspace's default routing and
// constrains it to the workspace's limits.
func (s *Mandates) applyWorkspaceLimits(ctx context.Context, orgID, mode string, a gen.Authority) (gen.Authority, error) {
	if s.approvalDefaults != nil {
		routed, err := s.approvalDefaults.ApplyApprovalDefaults(ctx, orgID, mode, a)
		if err != nil {
			return gen.Authority{}, err
		}
		a = routed
	}
	if s.limits == nil {
		return a, nil
	}
	constrained, err := s.limits.ConstrainAuthority(ctx, orgID, a)
	if err != nil {
		return gen.Authority{}, fmt.Errorf("service: apply workspace limits: %w", err)
	}
	return constrained, nil
}

// createdEvent shapes the mandate.created event's public payload through the same
// projection reads use, so the event a consumer receives and the resource it later
// fetches describe the same mandate. It builds the head from the create inputs
// because the row does not exist yet when the event must be appended alongside it.
func (s *Mandates) createdEvent(orgID, mode, actorID, mandateID string, agent storage.Agent, n NewMandate, authorityJSON, metaJSON []byte, guidance []string, now time.Time) (outbox.Event, error) {
	head := storage.Mandate{
		ID: mandateID, OrgID: orgID, Mode: mode, AgentID: agent.ID, AgentName: agent.Name,
		Objective: n.Objective, Status: string(gen.MandateStatusCreated), AuthorityVersion: 1,
		Deadline: n.Deadline, ExpiresAt: n.ExpiresAt, CreatedBy: actorID,
		Guidance: guidance, Metadata: metaJSON, Authority: authorityJSON,
		CreatedAt: now, UpdatedAt: now,
	}
	view, err := mandateview.Project(head)
	if err != nil {
		return outbox.Event{}, err
	}
	payload, err := json.Marshal(gen.MandateEventData{Mandate: view})
	if err != nil {
		return outbox.Event{}, fmt.Errorf("service: marshal created event for %s: %w", mandateID, err)
	}
	return outbox.Event{
		OrgID: orgID, Mode: mode, MandateID: mandateID, Type: outbox.TypeMandateCreated,
		Data: payload, OccurredAt: now, DedupeKey: "mandate.created:" + mandateID,
	}, nil
}

// resolveCapabilities turns the granted capability names into the runtime catalog
// the ontology compiler consumes, and the revision ids the mandate pins. Each grant
// must be one the agent itself holds (a mandate cannot widen its agent's reach) and
// must be a registered capability.
//
// Built-in families expand to individual actions, each with its own pinned
// revision. An explicit action may narrow a family, never widen an action grant.
func (s *Mandates) resolveCapabilities(ctx context.Context, orgID, mode string, agentCaps, granted []string) ([]ontology.Capability, []string, error) {
	held := make(map[string]bool, len(agentCaps))
	for _, c := range agentCaps {
		held[c] = true
	}
	var caps []ontology.Capability
	var revIDs []string
	seen := make(map[string]bool)
	for _, name := range granted {
		family, _, dotted := strings.Cut(name, ".")
		// A family request over action-level possession is an intersection,
		// not permission to acquire every other action in that family.
		actionSubset := false
		if !dotted && !held[name] {
			for action := range held {
				if strings.HasPrefix(action, name+".") {
					actionSubset = true
					break
				}
			}
		}
		if !held[name] && !(dotted && held[family]) && !actionSubset {
			return nil, nil, &CapabilityNotGrantedError{Name: name}
		}
		if s.capabilityChecker != nil {
			if err := s.capabilityChecker.CheckCapabilityGrant(ctx, orgID, mode, name); err != nil {
				return nil, nil, err
			}
		}
		resolved, err := ResolveCapabilityGrant(ctx, s.store, orgID, mode, name)
		if err != nil {
			return nil, nil, err
		}
		matched := false
		for _, capability := range resolved {
			if actionSubset && !held[capability.Name] {
				continue
			}
			matched = true
			// An archived capability is out of new use; mandates that already
			// pinned it keep running, but none may grant it afresh.
			if capability.Status == "archived" {
				return nil, nil, &CapabilityAvailabilityError{Name: capability.Name, Reason: CapabilityActionUnavailable}
			}
			// Family possession covers only the built-in actions that its
			// expansion would grant, including when explicitly narrowed.
			if !held[name] && (!capability.BuiltIn || capability.Status != "active" || capability.ExecutionMode != "available") {
				return nil, nil, &CapabilityNotGrantedError{Name: name}
			}
			if seen[capability.Name] {
				continue
			}
			seen[capability.Name] = true
			caps = append(caps, ontology.Capability{
				Name:      capability.Name,
				Namespace: (shadway.Action{Name: capability.Name}).Capability(),
				Actions:   []ontology.Action{{Name: capability.Name}},
			})
			revIDs = append(revIDs, capability.RevisionID)
		}
		if !matched {
			return nil, nil, &CapabilityNotGrantedError{Name: name}
		}
	}
	return caps, revIDs, nil
}

// Mandate reads one mandate within the caller's organization and mode.
func (s *Mandates) Mandate(ctx context.Context, orgID, mode, id string) (storage.Mandate, error) {
	return s.store.GetMandate(ctx, id, orgID, mode)
}

// PauseMandate asks a live run to stop at its next durable boundary. The command
// records a flag but deliberately leaves the public status unchanged until the
// runtime has actually stopped and its observer projects the paused transition.
func (s *Mandates) PauseMandate(ctx context.Context, orgID, mode, id, reason string) (storage.Mandate, error) {
	head, err := s.store.GetMandate(ctx, id, orgID, mode)
	if err != nil {
		return storage.Mandate{}, err
	}
	if err := ontology.CheckCommand(gen.MandateStatus(head.Status), ontology.CommandPause); err != nil {
		return storage.Mandate{}, err
	}

	applied, err := s.store.RequestMandatePause(ctx, storage.MandateCommand{
		MandateID:      id,
		OrgID:          orgID,
		Mode:           mode,
		ExpectedStatus: head.Status,
		Summary:        lifecycleSummary("Pause requested", reason),
		At:             s.clock.Now().UTC(),
	})
	if err != nil {
		return storage.Mandate{}, err
	}
	if !applied {
		return storage.Mandate{}, s.lifecycleRace(ctx, orgID, mode, id, ontology.CommandPause)
	}
	return s.store.GetMandate(ctx, id, orgID, mode)
}

// CancelMandate permanently stops future work. The head and its public
// status-changed event commit together; the running task observes the terminal
// status at its next durable boundary and exits without producing another move.
func (s *Mandates) CancelMandate(ctx context.Context, orgID, mode, id, reason string) (storage.Mandate, error) {
	head, err := s.store.GetMandate(ctx, id, orgID, mode)
	if err != nil {
		return storage.Mandate{}, err
	}
	if err := ontology.CheckCommand(gen.MandateStatus(head.Status), ontology.CommandCancel); err != nil {
		return storage.Mandate{}, err
	}

	at := s.clock.Now().UTC()
	summary := lifecycleSummary("Canceled", reason)
	event, err := lifecycleEvent(head, gen.MandateStatusCanceled, summary, at)
	if err != nil {
		return storage.Mandate{}, err
	}
	applied, err := s.store.CancelMandate(ctx, storage.MandateCommand{
		MandateID:        id,
		OrgID:            orgID,
		Mode:             mode,
		ExpectedStatus:   head.Status,
		Summary:          summary,
		At:               at,
		Event:            event,
		ApprovalEventFor: approvalResolvedEvent,
	})
	if err != nil {
		return storage.Mandate{}, err
	}
	if !applied {
		return storage.Mandate{}, s.lifecycleRace(ctx, orgID, mode, id, ontology.CommandCancel)
	}
	return s.store.GetMandate(ctx, id, orgID, mode)
}

// ResumeMandate creates a new execution run for a paused mandate and starts it.
// A retry after an ambiguous scheduler failure reuses the already-prepared run,
// preserving the same DBOS workflow identity instead of creating a duplicate.
func (s *Mandates) ResumeMandate(ctx context.Context, orgID, mode, id, reason string) (storage.Mandate, error) {
	head, err := s.store.GetMandate(ctx, id, orgID, mode)
	if err != nil {
		return storage.Mandate{}, err
	}
	if gen.MandateStatus(head.Status) == gen.MandateStatusCreated {
		latest, err := s.store.LatestMandateRun(ctx, id)
		if err != nil {
			return storage.Mandate{}, err
		}
		if latest.Run > 1 {
			if err := s.starter.Start(ctx, latest.TaskID); err != nil {
				return storage.Mandate{}, fmt.Errorf("service: restart resumed mandate %s: %w", id, err)
			}
			return s.store.GetMandate(ctx, id, orgID, mode)
		}
	}
	if err := ontology.CheckCommand(gen.MandateStatus(head.Status), ontology.CommandResume); err != nil {
		return storage.Mandate{}, err
	}

	at := s.clock.Now().UTC()
	summary := lifecycleSummary("Resuming", reason)
	event, err := lifecycleEvent(head, gen.MandateStatusCreated, summary, at)
	if err != nil {
		return storage.Mandate{}, err
	}
	taskID, applied, err := s.store.ResumeMandate(ctx, storage.MandateCommand{
		MandateID:        id,
		OrgID:            orgID,
		Mode:             mode,
		ExpectedStatus:   head.Status,
		Summary:          summary,
		At:               at,
		Event:            event,
		ApprovalEventFor: approvalResolvedEvent,
	})
	if err != nil {
		return storage.Mandate{}, err
	}
	if !applied {
		return storage.Mandate{}, s.lifecycleRace(ctx, orgID, mode, id, ontology.CommandResume)
	}
	if err := s.starter.Start(ctx, taskID); err != nil {
		return storage.Mandate{}, fmt.Errorf("service: start resumed mandate %s: %w", id, err)
	}
	return s.store.GetMandate(ctx, id, orgID, mode)
}

// MandatePage is one page of mandates plus whether more follow and the resume cursor.
type MandatePage struct {
	Mandates   []storage.Mandate
	HasMore    bool
	NextCursor string
}

// MandateQuery narrows a listing by status and/or agent. Empty fields mean no
// filter on that dimension.
type MandateQuery struct {
	Statuses []string
	Agent    string
}

// ListMandates returns a page of mandates newest first.
func (s *Mandates) ListMandates(ctx context.Context, orgID, mode string, q MandateQuery, limit int, after string) (MandatePage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return MandatePage{}, err
	}
	rows, err := s.store.ListMandates(ctx, orgID, mode,
		storage.MandateFilter{Statuses: q.Statuses, Agent: q.Agent}, int32(limit+1), afterCreated, afterID)
	if err != nil {
		return MandatePage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(m storage.Mandate) (time.Time, string) {
		return m.CreatedAt, m.ID
	})
	return MandatePage{Mandates: page, HasMore: hasMore, NextCursor: next}, nil
}

// lifecycleRace re-reads a mandate after a compare-and-set miss and returns the
// state error for the command against the winner's status. A matching status here
// would mean the storage invariant was violated, so it is still an invalid-state
// conflict rather than an unbounded retry loop.
func (s *Mandates) lifecycleRace(ctx context.Context, orgID, mode, id string, command ontology.Command) error {
	current, err := s.store.GetMandate(ctx, id, orgID, mode)
	if err != nil {
		return err
	}
	if err := ontology.CheckCommand(gen.MandateStatus(current.Status), command); err != nil {
		return err
	}
	return &ontology.Error{Code: ontology.CodeInvalidState, Msg: "mandate state changed while applying command"}
}

// lifecycleEvent shapes an immediate command transition through the canonical
// mandate projection. The store supplies the dedupe key from the status ordinal
// allocated in the same transaction as the move.
func lifecycleEvent(head storage.Mandate, next gen.MandateStatus, summary string, at time.Time) (outbox.Event, error) {
	previous := gen.MandateStatus(head.Status)
	head.Status = string(next)
	head.CurrentSummary = summary
	head.WaitingOn = nil
	head.UpdatedAt = at
	view, err := mandateview.Project(head)
	if err != nil {
		return outbox.Event{}, err
	}
	payload, err := json.Marshal(gen.MandateStatusChangedData{Mandate: view, PreviousStatus: previous})
	if err != nil {
		return outbox.Event{}, fmt.Errorf("service: marshal lifecycle event for %s: %w", head.ID, err)
	}
	return outbox.Event{
		OrgID: head.OrgID, Mode: head.Mode, MandateID: head.ID,
		Type: outbox.TypeMandateStatusChanged, Data: payload, OccurredAt: at,
	}, nil
}

func lifecycleSummary(action, reason string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return action + "."
	}
	return action + ": " + reason
}

// initialRunState encodes the first run's state for a job that starts on an
// event, or returns nil for an ordinary fresh start.
func initialRunState(wake *agent.Signal) ([]byte, error) {
	if wake == nil {
		return nil, nil
	}
	raw, err := json.Marshal(agent.State{PendingWake: wake})
	if err != nil {
		return nil, fmt.Errorf("service: encode initial run state: %w", err)
	}
	return raw, nil
}

func zeroTime(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

func derefStringSlice(p *[]string) []string {
	if p == nil {
		return nil
	}
	return *p
}
