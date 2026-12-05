package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ErrReopenLost means the reopen did not apply: the mandate moved, its
// authority changed, or the routing lease on the message that triggered it
// was lost. Nothing was written.
var ErrReopenLost = errors.New("storage: reopen no longer applies")

// ReopenCommand reopens a finished mandate for an inbound message.
type ReopenCommand struct {
	MandateID, OrgID, Mode string
	ExpectedStatus         string
	ExpectedVersion        int32
	// Authority, SignedDocument, and CapabilityRevisionIDs are the new
	// authority version, signed with the fresh expiry.
	Authority             []byte
	SignedDocument        []byte
	CapabilityRevisionIDs []string
	ExpiresAt             *time.Time
	ActorID               string
	Summary               string
	At                    time.Time
	Event                 outbox.Event
	// Seed rewrites the previous run's state for the new run, which is how
	// the triggering message becomes the run's first wake.
	Seed func(state []byte) ([]byte, error)
	// Message settles the inbound message in the same transaction, so a
	// reopen and its routing outcome commit together or not at all.
	Message SettleLease
}

// SettleLease names a leased inbound message and how to settle it.
type SettleLease struct {
	ID, LeaseToken string
	ConversationID string
	Disposition    string
}

// ReopenMandate reopens a finished mandate and prepares its next run in one
// transaction: the status moves back to created, a new authority version
// with a fresh expiry is published, the new run inherits the previous run's
// state (rewritten by Seed), the triggering message is settled, and the job's
// activity on the conversation is bumped. It returns the new run's task id.
// Starting the run is the caller's post-commit step; the created-mandate
// reconciler re-submits it if that start is lost.
func (s *Store) ReopenMandate(ctx context.Context, cmd ReopenCommand) (string, error) {
	var taskID string
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := checkPlanReopen(ctx, q, cmd); err != nil {
			return err
		}
		version := cmd.ExpectedVersion + 1
		revisionIDs := cmd.CapabilityRevisionIDs
		if revisionIDs == nil {
			revisionIDs = []string{}
		}
		seq, err := q.ReopenTerminalMandate(ctx, sqlcgen.ReopenTerminalMandateParams{
			ExpiresAt: cmd.ExpiresAt, NextVersion: version, CapabilityRevisionIds: revisionIDs,
			Summary: cmd.Summary, At: cmd.At, ID: cmd.MandateID, OrgID: cmd.OrgID, Mode: cmd.Mode,
			ExpectedStatus: cmd.ExpectedStatus, ExpectedVersion: cmd.ExpectedVersion,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrReopenLost
		}
		if err != nil {
			return fmt.Errorf("storage: reopen %s: %w", cmd.MandateID, err)
		}
		if err := q.InsertAuthorityVersion(ctx, sqlcgen.InsertAuthorityVersionParams{
			MandateID: cmd.MandateID, Version: version, OrgID: cmd.OrgID, Mode: cmd.Mode,
			Authority: cmd.Authority, SignedDocument: cmd.SignedDocument, CreatedBy: cmd.ActorID,
		}); err != nil {
			return fmt.Errorf("storage: insert reopen authority for %s: %w", cmd.MandateID, err)
		}

		latest, err := q.LatestMandateTask(ctx, cmd.MandateID)
		if err != nil {
			return fmt.Errorf("storage: load reopen checkpoint for %s: %w", cmd.MandateID, err)
		}
		state := latest.State
		if cmd.Seed != nil {
			if state, err = cmd.Seed(state); err != nil {
				return fmt.Errorf("storage: seed reopened run for %s: %w", cmd.MandateID, err)
			}
		}
		run, err := q.NextMandateRun(ctx, cmd.MandateID)
		if err != nil {
			return fmt.Errorf("storage: allocate reopen run for %s: %w", cmd.MandateID, err)
		}
		taskID = fmt.Sprintf("%s/r%d", cmd.MandateID, run)
		if err := q.UpsertTask(ctx, sqlcgen.UpsertTaskParams{
			TaskID: taskID, MandateID: cmd.MandateID, OrgID: cmd.OrgID, Mode: cmd.Mode,
			Run: run, State: state, RuntimeStatus: "running",
		}); err != nil {
			return fmt.Errorf("storage: create reopened task %s: %w", taskID, err)
		}

		settled, err := q.SettleInboundMessage(ctx, sqlcgen.SettleInboundMessageParams{
			RouteStatus: RouteRouted, RouteDisposition: strPtr(cmd.Message.Disposition),
			MandateID: &cmd.MandateID, Now: cmd.At, ID: cmd.Message.ID, LeaseToken: cmd.Message.LeaseToken,
		})
		if err != nil {
			return fmt.Errorf("storage: settle reopening message: %w", err)
		}
		if settled == 0 {
			return ErrReopenLost
		}
		if err := q.LinkConversationJob(ctx, sqlcgen.LinkConversationJobParams{
			ConversationID: cmd.Message.ConversationID, MandateID: cmd.MandateID,
			OrgID: cmd.OrgID, Mode: cmd.Mode, Role: "participant", At: cmd.At,
		}); err != nil {
			return fmt.Errorf("storage: link reopened job: %w", err)
		}

		cmd.Event.DedupeKey = fmt.Sprintf("mandate.status_changed:%s:%d", cmd.MandateID, seq)
		if _, err := appendEvent(ctx, q, cmd.Event); err != nil {
			return fmt.Errorf("storage: append reopen event for %s: %w", cmd.MandateID, err)
		}
		return nil
	})
	return taskID, err
}

// checkPlanReopen applies the plan limits a reopen can break: a blocked
// billing account, open-mandate capacity (the reopened job counts again), and
// the lifetime ceiling on its fresh expiry. A reopen is not a creation, so the
// daily creation limit does not apply.
func checkPlanReopen(ctx context.Context, q *sqlcgen.Queries, cmd ReopenCommand) error {
	if err := q.LockPlanOrganization(ctx, cmd.OrgID); err != nil {
		return err
	}
	if cmd.Mode == "live" {
		blocked, err := q.GetBillingUsageBlocked(ctx, cmd.OrgID)
		if err != nil {
			return err
		}
		if blocked {
			return &PlanLimitError{Reason: "billing_blocked"}
		}
	}
	row, err := q.GetEffectivePlan(ctx, cmd.OrgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	limits, err := decodePlanLimits(row.Limits)
	if err != nil {
		return err
	}
	usage, err := q.GetPlanCreationUsage(ctx, cmd.OrgID)
	if err != nil {
		return err
	}
	if usage.OpenMandates >= limits.OpenMandates {
		return &PlanLimitError{Reason: "open_mandates"}
	}
	if limits.MaxLifetimeSeconds > 0 {
		ceiling := usage.CheckedAt.Add(time.Duration(limits.MaxLifetimeSeconds) * time.Second)
		if cmd.ExpiresAt == nil || cmd.ExpiresAt.After(ceiling) {
			return &PlanLimitError{Reason: "mandate_lifetime"}
		}
	}
	return nil
}

// OrganizationActor returns the tenant's organization actor, minting it on
// first use.
func (s *Store) OrganizationActor(ctx context.Context, orgID, mode, displayName string) (string, error) {
	if err := s.q.EnsureOrganizationActor(ctx, sqlcgen.EnsureOrganizationActorParams{
		ID: ids.New("act"), OrgID: orgID, Mode: mode, DisplayName: displayName,
	}); err != nil {
		return "", fmt.Errorf("storage: mint organization actor: %w", err)
	}
	row, err := s.q.GetOrganizationActor(ctx, sqlcgen.GetOrganizationActorParams{OrgID: orgID, Mode: mode})
	if err != nil {
		return "", fmt.Errorf("storage: read organization actor: %w", err)
	}
	return row.ID, nil
}
