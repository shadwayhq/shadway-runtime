package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ErrNotReopenable means the mandate is not in a state a reopen can start
// from. Only completed, failed, and expired jobs reopen; a canceled job was
// ended on purpose, and a live job receives the message directly.
var ErrNotReopenable = errors.New("service: mandate cannot be reopened")

// organizationActorName is how work the runtime starts on the org's behalf
// is attributed in the audit trail.
const organizationActorName = "Inbound messages"

// ReopenRequest reopens a finished job because a contact wrote back.
type ReopenRequest struct {
	OrgID, Mode, MandateID string
	Reason                 string
	// Wake is the message the reopened run starts on.
	Wake agent.Signal
	// Message is the leased inbound message, settled in the reopen's own
	// transaction.
	Message storage.SettleLease
}

// ReopenMandate starts a new run of a finished mandate. The job keeps its
// objective, history, and authority, re-resolved against the agent's current
// capabilities and today's workspace limits, under a new authority version
// with a fresh expiry: the old signed expiry may have passed, and a run under
// it would expire on its first wake. The run starts on the triggering message.
//
// It returns the new run's task id. An error after the reopen committed (the
// start failed) still returns the task id; the created-mandate reconciler
// re-submits that run.
func (s *Mandates) ReopenMandate(ctx context.Context, r ReopenRequest) (string, error) {
	head, err := s.store.GetMandate(ctx, r.MandateID, r.OrgID, r.Mode)
	if err != nil {
		return "", err
	}
	switch gen.MandateStatus(head.Status) {
	case gen.MandateStatusCompleted, gen.MandateStatusFailed, gen.MandateStatusExpired:
	default:
		return "", ErrNotReopenable
	}
	var authority gen.Authority
	if err := json.Unmarshal(head.Authority, &authority); err != nil {
		return "", fmt.Errorf("service: decode authority of %s: %w", r.MandateID, err)
	}
	agentRevision, err := s.store.GetMandateAgentRevision(ctx, r.MandateID, r.OrgID, r.Mode)
	if err != nil {
		return "", err
	}
	granted := derefStringSlice(authority.Capabilities)
	if len(granted) == 0 {
		granted = agentRevision.Capabilities
	}
	capabilities, capabilityRevisionIDs, err := s.resolveCapabilities(ctx, r.OrgID, r.Mode, agentRevision.Capabilities, granted)
	if err != nil {
		return "", err
	}
	sources, err := s.resolveSources(ctx, r.OrgID, r.Mode, authority.Sources)
	if err != nil {
		return "", err
	}
	if authority, err = s.applyWorkspaceLimits(ctx, r.OrgID, r.Mode, authority); err != nil {
		return "", err
	}

	at := s.clock.Now().UTC()
	expiresAt, err := s.reopenExpiry(ctx, head, at)
	if err != nil {
		return "", err
	}
	version := int(head.AuthorityVersion) + 1
	compiled, err := ontology.Compile(ontology.Input{
		MandateID: r.MandateID, TaskID: r.MandateID, Version: version, Principal: r.OrgID,
		Family: agentRevision.Name, Objective: head.Objective, Guidance: head.Guidance,
		Deadline: zeroTime(head.Deadline), ExpiresAt: zeroTime(expiresAt),
		Authority: authority, Capabilities: capabilities, Sources: sources,
	})
	if err != nil {
		return "", err
	}
	signed, err := compiled.Mandate.Sign(s.signer)
	if err != nil {
		return "", fmt.Errorf("service: sign reopened authority for %s: %w", r.MandateID, err)
	}
	signedDocument, err := json.Marshal(signed)
	if err != nil {
		return "", fmt.Errorf("service: marshal reopened authority for %s: %w", r.MandateID, err)
	}
	authorityJSON, err := json.Marshal(authority)
	if err != nil {
		return "", fmt.Errorf("service: marshal reopened authority for %s: %w", r.MandateID, err)
	}
	actorID, err := s.store.OrganizationActor(ctx, r.OrgID, r.Mode, organizationActorName)
	if err != nil {
		return "", err
	}
	summary := lifecycleSummary("Reopened", r.Reason)
	event, err := lifecycleEvent(head, gen.MandateStatusCreated, summary, at)
	if err != nil {
		return "", err
	}
	wake := r.Wake
	taskID, err := s.store.ReopenMandate(ctx, storage.ReopenCommand{
		MandateID: r.MandateID, OrgID: r.OrgID, Mode: r.Mode,
		ExpectedStatus: head.Status, ExpectedVersion: head.AuthorityVersion,
		Authority: authorityJSON, SignedDocument: signedDocument,
		CapabilityRevisionIDs: capabilityRevisionIDs, ExpiresAt: expiresAt,
		ActorID: actorID, Summary: summary, At: at, Event: event,
		Seed: func(raw []byte) ([]byte, error) {
			var state agent.State
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &state); err != nil {
					return nil, err
				}
			}
			state.PendingWake = &wake
			return json.Marshal(state)
		},
		Message: r.Message,
	})
	if err != nil {
		return "", err
	}
	if err := s.starter.Start(ctx, taskID); err != nil {
		return taskID, fmt.Errorf("service: start reopened mandate %s: %w", r.MandateID, err)
	}
	return taskID, nil
}

// reopenExpiry gives the reopened job as long as it originally had, measured
// from now, within the plan's lifetime ceiling. A job created without an
// expiry keeps none unless the plan imposes one.
func (s *Mandates) reopenExpiry(ctx context.Context, head storage.Mandate, now time.Time) (*time.Time, error) {
	var expiresAt *time.Time
	if head.ExpiresAt != nil {
		lifetime := head.ExpiresAt.Sub(head.CreatedAt)
		if lifetime <= 0 {
			lifetime = time.Hour
		}
		t := now.Add(lifetime)
		expiresAt = &t
	}
	plan, err := s.store.GetPlanEntitlement(ctx, head.OrgID)
	if errors.Is(err, storage.ErrNotFound) {
		return expiresAt, nil
	}
	if err != nil {
		return nil, err
	}
	if plan.Limits.MaxLifetimeSeconds > 0 {
		ceiling := now.Add(time.Duration(plan.Limits.MaxLifetimeSeconds) * time.Second)
		if expiresAt == nil || expiresAt.After(ceiling) {
			expiresAt = &ceiling
		}
	}
	return expiresAt, nil
}
