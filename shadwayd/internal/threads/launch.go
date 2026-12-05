package threads

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/actionsbind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/audit"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workspacelimits"
)

// launchMessage is the update a thread shows when a start its turn didn't
// finish is completed by the next one.
const launchMessage = "Started. I'll post updates here as the work moves."

// launch creates the agent and the mandate the reserved ids name, skipping
// whichever an earlier attempt already created.
//
// Everything before the creates is independent, so it runs at once: the
// reads it builds the job from, the existence checks, and registering the
// actions capabilities, which must land before either create grants them.
// The agent is created before the mandate that names it. Errors are checked
// in a fixed order, so a launch that fails several ways reports the same one.
func (s *Service) launch(ctx context.Context, p reqctx.Principal, t storage.Thread, ln launch, draft Draft, summary *Summary, messageID string, deadline *time.Time) error {
	org, mode := p.OrgID, p.Mode
	var (
		wg                              sync.WaitGroup
		mailbox                         *mailboxGrant
		model                           string
		connected                       []string
		mailboxErr, modelErr, appsErr   error
		ensureErr, agentErr, mandateErr error
	)
	wg.Add(5)
	go func() {
		defer wg.Done()
		mailbox, mailboxErr = s.launchMailbox(ctx, org, mode, p.ActorID, summary)
	}()
	go func() {
		defer wg.Done()
		model, modelErr = s.launchModel(ctx, org)
	}()
	go func() {
		defer wg.Done()
		connected, appsErr = s.launchApps(ctx, org, mode, draft)
	}()
	go func() {
		defer wg.Done()
		_, agentErr = s.deps.Agents.Agent(ctx, org, mode, ln.AgentID)
	}()
	go func() {
		defer wg.Done()
		_, mandateErr = s.deps.Mandates.Mandate(ctx, org, mode, ln.MandateID)
	}()
	if s.deps.Actions != nil {
		ensureErr = s.deps.Actions.Ensure(ctx, org, mode)
	}
	wg.Wait()
	for _, err := range []error{mailboxErr, modelErr, appsErr} {
		if err != nil {
			return err
		}
	}
	reach := reachFor(draft, connected)
	if reach != nil && s.deps.Actions == nil {
		return fmt.Errorf("threads: this job uses apps, but found actions are not set up: %w", ErrUnavailable)
	}
	if ensureErr != nil {
		return fmt.Errorf("threads: register actions: %w", ensureErr)
	}
	agent, mandate := launchRequests(t.ID, draft, model, messageID, mailbox, reach, s.deps.Actions != nil)
	mandate.Deadline = deadline

	// The audit rows are written alongside what follows, not before it.
	var audits sync.WaitGroup
	defer audits.Wait()
	recordAsync := func(action, targetType, targetID string) {
		audits.Add(1)
		go func() {
			defer audits.Done()
			s.record(ctx, p, "startThread", action, targetType, targetID)
		}()
	}

	if errors.Is(agentErr, storage.ErrNotFound) {
		agent.ID = ln.AgentID
		_, err := s.deps.Agents.CreateAgent(ctx, org, mode, agent)
		switch {
		case err == nil:
			recordAsync("agent.created", "agent", ln.AgentID)
		case !errors.Is(err, storage.ErrAlreadyExists):
			return err
		}
	} else if agentErr != nil {
		return agentErr
	}

	if errors.Is(mandateErr, storage.ErrNotFound) {
		mandate.ID, mandate.AgentID = ln.MandateID, ln.AgentID
		_, err := s.deps.Mandates.CreateMandate(ctx, org, mode, p.ActorID, mandate)
		switch {
		case err == nil:
			recordAsync("mandate.created", "mandate", ln.MandateID)
		case !errors.Is(err, storage.ErrAlreadyExists):
			return err
		}
	} else if mandateErr != nil {
		return mandateErr
	}
	return nil
}

// finishLaunch moves the thread to live on the new job and starts narrating it.
func (s *Service) finishLaunch(ctx context.Context, scope storage.ThreadScope, threadID string, ln launch) (gen.Thread, error) {
	var (
		view    gen.Thread
		version int64
	)
	err := s.deps.Store.UpdateThread(ctx, scope, threadID, func(tx *storage.ThreadTx) error {
		t := tx.Thread()
		current, err := decodeLaunch(t.Launch)
		if err != nil {
			return err
		}
		if current == nil || *current != ln {
			return ErrRevisionConflict
		}
		if t.State == "launching" {
			now := s.now()
			if _, err := tx.Append(storage.ThreadMessage{
				ID: ids.Derived("msg", ln.MandateID, 0), Role: "assistant", Kind: "update", Body: launchMessage, CreatedAt: now,
			}); err != nil {
				return err
			}
			mandateID := ln.MandateID
			t.State = "live"
			t.MandateID = &mandateID
			if !slices.Contains(t.MandateIDs, mandateID) {
				t.MandateIDs = append(slices.Clone(t.MandateIDs), mandateID)
			}
			// A follow-up launches a new mandate into the same thread; its
			// event sequence starts over, so narration does too.
			t.WatchMandateID = &mandateID
			t.NarratedSeq, t.Narrations, t.NarrationClaimedUntil = 0, 0, nil
			t.Revision++
			t.Version++
			t.UpdatedAt = now
			if err := tx.Save(t); err != nil {
				return err
			}
		}
		messages, err := tx.Messages()
		if err != nil {
			return err
		}
		view, err = threadView(t, messages)
		version = t.Version
		return err
	})
	if err != nil {
		return gen.Thread{}, err
	}
	s.attach(ctx, scope, &view)
	s.hub.publish(threadID, Event{Type: eventThread, Data: view, version: version})
	return view, nil
}

// launchModel is the model a launched agent runs on: the workspace policy's
// default when an admin set one, else the deployment's execution model. A
// failed policy read is an error, not a fallback: launching on the
// deployment model could pick one the workspace does not allow.
func (s *Service) launchModel(ctx context.Context, orgID string) (string, error) {
	if s.deps.ModelPolicy != nil {
		policy, err := s.deps.ModelPolicy.Policy(ctx, orgID)
		if err != nil {
			return "", err
		}
		if policy.DefaultModel != nil && *policy.DefaultModel != "" {
			return *policy.DefaultModel, nil
		}
	}
	if s.deps.ExecutionModel == "" {
		return "", ErrUnavailable
	}
	return s.deps.ExecutionModel, nil
}

// launchApps reads which apps are connected as the job starts, fresh: a
// draft proposed while an app was connected must not reach it once it is
// disconnected. A draft that asks for no apps needs no read.
func (s *Service) launchApps(ctx context.Context, orgID, mode string, draft Draft) ([]string, error) {
	if len(draft.Apps)+len(draft.Connect) == 0 || s.deps.Apps == nil {
		return nil, nil
	}
	apps, err := s.deps.Apps.Connected(ctx, orgID, mode)
	if err != nil {
		return nil, fmt.Errorf("threads: read connected apps: %w", err)
	}
	out := make([]string, len(apps))
	for i, a := range apps {
		out[i] = a.ID
	}
	return out, nil
}

// reachFor is the job's reach: the apps the draft asked for that are
// connected now, and the kinds of change it asked for. It only ever narrows
// what the workspace has connected; nothing in the objective or the
// instructions widens it. Nil (no app reachable) means the job changes no
// app.
//
// The apps the draft said to connect count once they are connected: the
// person connected them on the start card.
func reachFor(draft Draft, connected []string) *gen.Reach {
	var apps []string
	for _, a := range slices.Concat(draft.Apps, draft.Connect) {
		if slices.Contains(connected, a) && !slices.Contains(apps, a) {
			apps = append(apps, a)
		}
	}
	var effects []gen.RecipeEffectType
	for _, e := range draft.Effects {
		if slices.Contains(effectTypes, e) && !slices.Contains(effects, gen.RecipeEffectType(e)) {
			effects = append(effects, gen.RecipeEffectType(e))
		}
	}
	if len(apps) == 0 || len(effects) == 0 {
		return nil
	}
	return &gen.Reach{Apps: apps, Effects: effects}
}

// launchRequests builds the agent and mandate a draft becomes.
func launchRequests(threadID string, draft Draft, model, messageID string, mailbox *mailboxGrant, reach *gen.Reach, actions bool) (service.NewAgent, service.NewMandate) {
	metadata := map[string]string{"thread_id": threadID}
	// The objective is a paragraph; lists and the sidebar need the short name
	// the person saw while drafting.
	if draft.Title != "" {
		metadata["title"] = draft.Title
	}
	if messageID != "" {
		metadata["created_from_message_id"] = messageID
	}
	guidance := slices.Clone(draft.Guidance)
	guidance = append(guidance, "Completion goal: "+draft.DoneWhen+". Verify supporting evidence before claiming completion.")
	capabilities := withoutPolling(withMailbox(draft.Capabilities, mailbox))
	if slices.Contains(capabilities, "browser.run") {
		guidance = append(guidance, "A browser run finishes on its own and wakes you with its result. After starting one, wait for that result; do not start another run for the same goal.")
	}
	// No action cap: a job may run for months, and money limits and the
	// workspace's rules bound what it can do. A workspace that wants a cap
	// sets one in its limits.
	// Start authorizes the job; what asks first is the workspace's rules,
	// read live on every change. See approval.go.
	// Every job may ask a person for reach it was not given
	// (actions.request), and a job with apps finds and runs actions through
	// the other actions capabilities. The agent can hold them all, so an
	// approved request can grant them later. None asks per call: whether a
	// change inside an action asks first is the workspace rules' decision
	// for that change, and a request is itself a question to a person.
	agentCapabilities := slices.Clone(capabilities)
	if actions {
		agentCapabilities = append(agentCapabilities, actionsbind.Always...)
		agentCapabilities = append(agentCapabilities, actionsbind.Granted...)
		capabilities = append(capabilities, actionsbind.Always...)
		if reach != nil {
			capabilities = append(capabilities, actionsbind.Granted...)
		}
	}
	authority := gen.Authority{
		Capabilities: &capabilities, Reach: reach,
	}
	if mailbox != nil {
		authority.Sources = &[]gen.SourceGrant{{Source: mailbox.Source}}
	}
	agent := service.NewAgent{
		Name: draft.Title, Model: model, Instructions: draft.Instructions,
		Capabilities: agentCapabilities, Kind: "adhoc", Visibility: "hidden",
		// The agent classification check (migration 0080) names the chat
		// surface "composer"; threads are that surface, moved.
		ManagedBy: "composer", Metadata: metadata,
	}
	mandate := service.NewMandate{
		Objective: draft.Objective, Guidance: guidance, Authority: authority, Metadata: metadata,
	}
	return agent, mandate
}

// withoutPolling drops status read-backs the runtime already delivers. A
// browser run's completion signal wakes the task with its status and result
// summary, so granting browser.get_run only invites the agent to poll a run in
// a loop.
func withoutPolling(capabilities []string) []string {
	return slices.DeleteFunc(slices.Clone(capabilities), func(capability string) bool {
		return capability == "browser.get_run"
	})
}

// refused reports whether the runtime definitively declined a change, so
// nothing was created or applied and retrying unchanged cannot succeed. Any
// other failure may be transient, and the saved state stays put for a retry.
func refused(err error) bool {
	var (
		compile      *ontology.Error
		availability *service.CapabilityAvailabilityError
		unknown      *service.CapabilityUnknownError
		notGranted   *service.CapabilityNotGrantedError
		amendment    *service.AmendmentConflictError
		limit        *workspacelimits.LimitError
		plan         *storage.PlanLimitError
	)
	switch {
	case errors.As(err, &compile):
		return compile.Code != ontology.CodeInternal
	case errors.As(err, &availability), errors.As(err, &unknown), errors.As(err, &notGranted),
		errors.As(err, &amendment), errors.As(err, &limit), errors.As(err, &plan):
		return true
	}
	return errors.Is(err, service.ErrModelUnsupported) || errors.Is(err, service.ErrModelNotAllowed) ||
		errors.Is(err, service.ErrInvalidCapabilityConfig) || errors.Is(err, service.ErrInvalidAgentClassification) ||
		errors.Is(err, service.ErrAgentNotFound) || errors.Is(err, storage.ErrConfigurationConflict) ||
		errors.Is(err, storage.ErrNotFound) || errors.Is(err, ErrUnavailable)
}

// record writes one audit row for a change the thread made on the person's
// behalf. The audit middleware cannot see these: the request it records is the
// thread operation, not the agent or mandate it created. A failed write is
// logged, not returned; the change already happened.
func (s *Service) record(ctx context.Context, p reqctx.Principal, operationID, action, targetType, targetID string) {
	event, err := audit.NewEvent(p, audit.Change{
		Action: action, OperationID: operationID, TargetType: targetType, TargetID: targetID,
		RequestID: reqctx.RequestID(ctx), Status: 200,
	})
	if err != nil {
		s.log.Error("threads: build audit event", "action", action, "error", err)
		return
	}
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.deps.Store.InsertAuditEvent(write, event); err != nil {
		s.log.Error("threads: record audit event", "action", action, "error", err)
	}
}

// dueBy is the job's deadline: the one the start card sent, else the end of
// the day the draft took from the conversation. A draft date is read in
// UTC; the start card sends the person's own end of day.
func dueBy(deadline *time.Time, due string) *time.Time {
	if deadline != nil {
		t := deadline.UTC()
		return &t
	}
	day, err := time.Parse(time.DateOnly, due)
	if err != nil {
		return nil
	}
	end := day.Add(24*time.Hour - time.Second)
	return &end
}
