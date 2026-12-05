package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ApprovalRouteRecord is the route one routed ask was raised under, and how far
// it has escalated. Exactly one of ApprovalID and NeedID is set.
type ApprovalRouteRecord struct {
	ID          string
	OrgID       string
	Mode        string
	ApprovalID  string
	NeedID      string
	Route       shadway.ApprovalRoute
	NotifyAt    *time.Time
	EscalatedAt *time.Time
}

// Escalated reports whether the backup has been asked.
func (r ApprovalRouteRecord) Escalated() bool { return r.EscalatedAt != nil }

// ApprovalRoute returns the route an approval was raised under, or ErrNotFound
// for an unrouted approval.
func (s *Store) ApprovalRoute(ctx context.Context, approvalID string) (ApprovalRouteRecord, error) {
	row, err := s.q.GetApprovalRouteByApproval(ctx, &approvalID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ApprovalRouteRecord{}, ErrNotFound
	}
	if err != nil {
		return ApprovalRouteRecord{}, fmt.Errorf("storage: get approval route %s: %w", approvalID, err)
	}
	return routeFromRow(row)
}

// NeedRoute returns the route an approval need was raised under, or
// ErrNotFound for an unrouted need.
func (s *Store) NeedRoute(ctx context.Context, needID string) (ApprovalRouteRecord, error) {
	row, err := s.q.GetApprovalRouteByNeed(ctx, &needID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ApprovalRouteRecord{}, ErrNotFound
	}
	if err != nil {
		return ApprovalRouteRecord{}, fmt.Errorf("storage: get need route %s: %w", needID, err)
	}
	return routeFromRow(row)
}

// ApprovalRoutes returns the routes of the listed approvals keyed by approval
// id. Unrouted approvals are absent.
func (s *Store) ApprovalRoutes(ctx context.Context, approvalIDs []string) (map[string]ApprovalRouteRecord, error) {
	if len(approvalIDs) == 0 {
		return nil, nil
	}
	rows, err := s.q.ListApprovalRoutesByApprovals(ctx, approvalIDs)
	if err != nil {
		return nil, fmt.Errorf("storage: list approval routes: %w", err)
	}
	out := make(map[string]ApprovalRouteRecord, len(rows))
	for _, row := range rows {
		rec, err := routeFromRow(row)
		if err != nil {
			return nil, err
		}
		out[rec.ApprovalID] = rec
	}
	return out, nil
}

// AssigneeUsers resolves an assignee to the people who fill it now.
func (s *Store) AssigneeUsers(ctx context.Context, orgID, mode string, a shadway.Assignee) ([]string, error) {
	users, err := s.q.AssigneeUsers(ctx, sqlcgen.AssigneeUsersParams{Ref: a.Ref, Kind: string(a.Kind), OrgID: orgID, Mode: mode})
	if err != nil {
		return nil, fmt.Errorf("storage: resolve assignee: %w", err)
	}
	return users, nil
}

// EscalateDueApprovals asks the backup of every routed ask whose delay has
// passed and that is still pending. It returns how many due routes it took,
// escalated or settled, so a caller drains a backlog in batches. A live
// approval's backup is mailed about the original request event; the claim and
// the mail are one transaction, so a crash can neither mail twice nor lose the
// escalation.
func (s *Store) EscalateDueApprovals(ctx context.Context, now time.Time, limit int32) (int, error) {
	claimed := 0
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ClaimDueEscalations(ctx, sqlcgen.ClaimDueEscalationsParams{Now: now, MaxRows: limit})
		if err != nil {
			return fmt.Errorf("storage: claim due escalations: %w", err)
		}
		claimed = len(rows)
		for _, row := range rows {
			if !row.Open {
				continue
			}
			if row.ApprovalID == nil || row.Mode != "live" || row.BackupKind == nil || row.BackupRef == nil {
				continue
			}
			eventID, err := q.ApprovalRequestedEventID(ctx, *row.ApprovalID)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("storage: find approval event %s: %w", *row.ApprovalID, err)
			}
			users, err := q.AssigneeUsers(ctx, sqlcgen.AssigneeUsersParams{
				Ref: *row.BackupRef, Kind: *row.BackupKind, OrgID: row.OrgID, Mode: row.Mode,
			})
			if err != nil {
				return fmt.Errorf("storage: resolve backup: %w", err)
			}
			if err := q.EnqueueApprovalAssigneeDeliveries(ctx, sqlcgen.EnqueueApprovalAssigneeDeliveriesParams{
				EventID: eventID, OrgID: row.OrgID, Users: users,
			}); err != nil {
				return fmt.Errorf("storage: mail backup for %s: %w", *row.ApprovalID, err)
			}
		}
		return nil
	})
	return claimed, err
}

// ExtendApproval moves a pending approval's deadline to until under a "keep
// waiting" route and returns the approval's status afterwards. An approval
// already decided keeps its outcome, which the caller reads from the status.
func (s *Store) ExtendApproval(ctx context.Context, notificationKey string, until time.Time) (string, error) {
	status, err := s.q.ExtendApproval(ctx, sqlcgen.ExtendApprovalParams{Until: until, NotificationKey: notificationKey})
	if errors.Is(err, pgx.ErrNoRows) {
		status, err = s.q.GetApprovalStatusByNotificationKey(ctx, notificationKey)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
	}
	if err != nil {
		return "", fmt.Errorf("storage: extend approval %s: %w", notificationKey, err)
	}
	return status, nil
}

// SkipApproval closes a still-pending approval as skipped at its deadline and
// appends the matching event, returning the status that won. A person's
// answer that got there first is kept and reported instead.
func (s *Store) SkipApproval(ctx context.Context, notificationKey string, at time.Time, eventFor ApprovalEventFactory) (string, error) {
	if eventFor == nil {
		return "", errors.New("storage: approval skip event factory is required")
	}
	status := ""
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.LockApprovalByNotificationKey(ctx, notificationKey)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock approval notification %s: %w", notificationKey, err)
		}
		current := approvalFromRow(row)
		status = current.Status
		if current.Status != "pending" {
			return nil
		}
		if at.Before(current.ExpiresAt) {
			return errors.New("storage: cannot skip an approval before its deadline")
		}
		updated, err := q.ResolveApproval(ctx, sqlcgen.ResolveApprovalParams{
			ID: current.ID, Status: "skipped", Decision: nil, UpdatedAt: at,
		})
		if err != nil {
			return fmt.Errorf("storage: skip approval %s: %w", current.ID, err)
		}
		approval := approvalFromRow(updated)
		status = approval.Status
		if err := loadApprovalRoute(ctx, q, &approval); err != nil {
			return err
		}
		event, err := eventFor(approval)
		if err != nil {
			return fmt.Errorf("storage: shape skipped approval event %s: %w", approval.ID, err)
		}
		event.OrgID = approval.OrgID
		event.Mode = approval.Mode
		event.MandateID = approval.MandateID
		event.DedupeKey = "approval.resolved:" + approval.ID
		if _, err := appendEvent(ctx, q, event); err != nil {
			return fmt.Errorf("storage: append skipped approval event %s: %w", approval.ID, err)
		}
		return nil
	})
	return status, err
}

// WorkspaceApprovalRoutes returns the workspace's default routing in a mode
// and when it was last saved, or zero routing and nil when never saved.
func (s *Store) WorkspaceApprovalRoutes(ctx context.Context, orgID, mode string) (shadway.ApprovalRouting, *time.Time, error) {
	row, err := s.q.GetWorkspaceApprovalSettings(ctx, sqlcgen.GetWorkspaceApprovalSettingsParams{OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return shadway.ApprovalRouting{}, nil, nil
	}
	if err != nil {
		return shadway.ApprovalRouting{}, nil, fmt.Errorf("storage: get approval settings: %w", err)
	}
	var routes []shadway.ApprovalRoute
	if err := json.Unmarshal(row.Routes, &routes); err != nil {
		return shadway.ApprovalRouting{}, nil, fmt.Errorf("storage: decode default routes: %w", err)
	}
	updated := row.UpdatedAt
	return shadway.ApprovalRouting{Routes: routes}, &updated, nil
}

// PutWorkspaceApprovalRoutes replaces the workspace's default routing in a
// mode. The caller validates it.
func (s *Store) PutWorkspaceApprovalRoutes(ctx context.Context, orgID, mode, updatedBy string, routing shadway.ApprovalRouting) (time.Time, error) {
	routes := routing.Routes
	if routes == nil {
		routes = []shadway.ApprovalRoute{}
	}
	raw, err := json.Marshal(routes)
	if err != nil {
		return time.Time{}, fmt.Errorf("storage: encode default routes: %w", err)
	}
	row, err := s.q.PutWorkspaceApprovalRoutes(ctx, sqlcgen.PutWorkspaceApprovalRoutesParams{
		OrgID: orgID, Mode: mode, Routes: raw, UpdatedBy: updatedBy,
	})
	if err != nil {
		return time.Time{}, fmt.Errorf("storage: put default routes: %w", err)
	}
	return row.UpdatedAt, nil
}

// insertRoute records the route a routed ask was raised under. notify_at is
// the request time plus the route's delay, moved to the next working-hours
// opening when the route has hours, so a backup is not woken at night.
func insertRoute(ctx context.Context, q *sqlcgen.Queries, orgID, mode string, approvalID, needID *string, route shadway.ApprovalRoute, requestedAt time.Time) error {
	raw, err := json.Marshal(route)
	if err != nil {
		return fmt.Errorf("storage: encode approval route: %w", err)
	}
	params := sqlcgen.InsertApprovalRouteParams{
		ID: ids.New("rte"), OrgID: orgID, Mode: mode, ApprovalID: approvalID, NeedID: needID,
		Tier: string(route.Tier), AssigneeKind: string(route.Assignee.Kind), AssigneeRef: route.Assignee.Ref,
		OnTimeout: string(route.OnTimeout), Fallback: route.Fallback, Route: raw,
	}
	if route.Backup != nil {
		kind, ref := string(route.Backup.Kind), route.Backup.Ref
		params.BackupKind, params.BackupRef = &kind, &ref
		notifyAt := requestedAt.Add(route.NotifyAfter)
		if route.WorkingHours != nil {
			if open, ok := route.WorkingHours.NextOpen(notifyAt); ok {
				notifyAt = open
			}
		}
		params.NotifyAt = &notifyAt
	}
	if route.WorkingHours != nil {
		hours, err := json.Marshal(route.WorkingHours)
		if err != nil {
			return fmt.Errorf("storage: encode working hours: %w", err)
		}
		params.WorkingHours = hours
	}
	if err := q.InsertApprovalRoute(ctx, params); err != nil {
		return fmt.Errorf("storage: insert approval route: %w", err)
	}
	return nil
}

// routeNeed routes a just-opened approval need by its mandate's signed
// routing, the same way the loop routes its own pauses. A skip or fallback
// route with a timeout gives an open-ended need that deadline, so the need
// lapses (and its effect is denied) rather than waiting forever. It returns
// the need as it now reads.
func routeNeed(ctx context.Context, q *sqlcgen.Queries, op sqlcgen.Operation, need sqlcgen.OperationNeed) (sqlcgen.OperationNeed, error) {
	if need.Kind != NeedApproval || op.MandateID == nil {
		return need, nil
	}
	doc, err := q.CurrentSignedMandate(ctx, *op.MandateID)
	if errors.Is(err, pgx.ErrNoRows) {
		return need, nil
	}
	if err != nil {
		return need, fmt.Errorf("storage: read mandate routing %s: %w", *op.MandateID, err)
	}
	var mandate struct {
		Approvals shadway.ApprovalRouting `json:"approvals"`
	}
	if err := json.Unmarshal(doc, &mandate); err != nil {
		return need, fmt.Errorf("storage: decode mandate routing %s: %w", *op.MandateID, err)
	}
	if len(mandate.Approvals.Routes) == 0 {
		return need, nil
	}
	level := shadway.ConsequenceLevel("")
	if need.EffectIndex != nil {
		raw, err := q.GetEffectConsequence(ctx, sqlcgen.GetEffectConsequenceParams{OperationID: op.ID, EffectIndex: *need.EffectIndex})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return need, fmt.Errorf("storage: read effect consequence: %w", err)
		}
		var consequence shadway.Consequence
		if len(raw) > 0 && json.Unmarshal(raw, &consequence) == nil {
			level = consequence.Level
		}
	}
	route, ok := mandate.Approvals.RouteFor(level)
	if !ok {
		return need, nil
	}
	return applyRoute(ctx, q, op, need, route)
}

// applyRoute routes a need to route's assignee and gives a need that skips
// on no answer the route's deadline.
func applyRoute(ctx context.Context, q *sqlcgen.Queries, op sqlcgen.Operation, need sqlcgen.OperationNeed, route shadway.ApprovalRoute) (sqlcgen.OperationNeed, error) {
	needID := need.ID
	if err := insertRoute(ctx, q, op.OrgID, op.Mode, nil, &needID, route, need.RequestedAt); err != nil {
		return need, err
	}
	if need.ExpiresAt == nil && route.Timeout > 0 &&
		(route.OnTimeout == shadway.OnTimeoutSkip || route.OnTimeout == shadway.OnTimeoutFallback) {
		expires := need.RequestedAt.Add(route.Timeout)
		if err := q.SetNeedExpiry(ctx, sqlcgen.SetNeedExpiryParams{ID: need.ID, ExpiresAt: &expires}); err != nil {
			return need, fmt.Errorf("storage: set need expiry %s: %w", need.ID, err)
		}
		need.ExpiresAt = &expires
	}
	return need, nil
}

// enqueueRoutedApproval mails a routed approval to its assignee only. It
// reports false for an unrouted approval, which the caller mails the way it
// always has.
func enqueueRoutedApproval(ctx context.Context, q *sqlcgen.Queries, eventID string, ev outbox.Event) (bool, error) {
	var data struct {
		Approval struct {
			ID string `json:"id"`
		} `json:"approval"`
	}
	if err := json.Unmarshal(ev.Data, &data); err != nil || data.Approval.ID == "" {
		return false, nil
	}
	row, err := q.GetApprovalRouteByApproval(ctx, &data.Approval.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("storage: get approval route %s: %w", data.Approval.ID, err)
	}
	users, err := q.AssigneeUsers(ctx, sqlcgen.AssigneeUsersParams{
		Ref: row.AssigneeRef, Kind: row.AssigneeKind, OrgID: row.OrgID, Mode: row.Mode,
	})
	if err != nil {
		return false, fmt.Errorf("storage: resolve assignee: %w", err)
	}
	if err := q.EnqueueApprovalAssigneeDeliveries(ctx, sqlcgen.EnqueueApprovalAssigneeDeliveriesParams{
		EventID: eventID, OrgID: ev.OrgID, Users: users,
	}); err != nil {
		return false, fmt.Errorf("storage: mail approval assignees for %s: %w", eventID, err)
	}
	return true, nil
}

func roleHasPendingRoutes(ctx context.Context, q *sqlcgen.Queries, roleID, orgID, mode string) (bool, error) {
	inUse, err := q.RoleHasPendingRoutes(ctx, sqlcgen.RoleHasPendingRoutesParams{OrgID: orgID, Mode: mode, RoleID: roleID})
	if err != nil {
		return false, fmt.Errorf("storage: check role routes: %w", err)
	}
	return inUse, nil
}

func routeFromRow(row sqlcgen.ApprovalRoute) (ApprovalRouteRecord, error) {
	var route shadway.ApprovalRoute
	if err := json.Unmarshal(row.Route, &route); err != nil {
		return ApprovalRouteRecord{}, fmt.Errorf("storage: decode approval route %s: %w", row.ID, err)
	}
	return ApprovalRouteRecord{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode,
		ApprovalID: derefStr(row.ApprovalID), NeedID: derefStr(row.NeedID),
		Route: route, NotifyAt: row.NotifyAt, EscalatedAt: row.EscalatedAt,
	}, nil
}

// loadApprovalRoute attaches an approval's route, when it has one.
func loadApprovalRoute(ctx context.Context, q *sqlcgen.Queries, a *Approval) error {
	id := a.ID
	row, err := q.GetApprovalRouteByApproval(ctx, &id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("storage: get approval route %s: %w", a.ID, err)
	}
	rec, err := routeFromRow(row)
	if err != nil {
		return err
	}
	a.Route = &rec
	return nil
}

// attachApprovalRoutes attaches routes to a page of approvals in one query.
func (s *Store) attachApprovalRoutes(ctx context.Context, approvals []Approval) error {
	ids := make([]string, len(approvals))
	for i, a := range approvals {
		ids[i] = a.ID
	}
	routes, err := s.ApprovalRoutes(ctx, ids)
	if err != nil {
		return err
	}
	for i := range approvals {
		if rec, ok := routes[approvals[i].ID]; ok {
			approvals[i].Route = &rec
		}
	}
	return nil
}
