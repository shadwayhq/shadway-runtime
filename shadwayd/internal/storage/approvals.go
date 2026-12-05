package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ErrMandateTerminal is returned when a runtime tries to open or resolve an
// approval after the mandate has already reached a terminal state.
var ErrMandateTerminal = errors.New("storage: mandate is terminal")

// ErrApprovalNotPending is returned when a caller tries to change a decision
// that has already reached a different terminal outcome.
var ErrApprovalNotPending = errors.New("storage: approval is not pending")

// Approval is the secret-free public record of a human decision request.
// Workflow routing and notification identity remain internal fields; projections
// never expose them through the API or event stream.
// Approval kinds. See migration 0142.
const (
	// ApprovalKindAction is a paused action waiting for yes or no.
	ApprovalKindAction = "action"
	// ApprovalKindInput is a paused run waiting for a value.
	ApprovalKindInput = "input"
	// ApprovalKindDecision is a question with choices; the job keeps working.
	ApprovalKindDecision = "decision"
)

// MaxOpenDecisions is how many unanswered decisions one job may hold. A job
// that keeps asking without waiting for answers is stuck, and a person facing
// a pile of questions from one job answers none of them well.
const MaxOpenDecisions = 3

// ErrTooManyDecisions refuses a decision past MaxOpenDecisions.
var ErrTooManyDecisions = errors.New("storage: the job already has the most open decisions it may hold")

type Approval struct {
	ID              string
	OrgID           string
	Mode            string
	MandateID       string
	Status          string
	Question        string
	Action          []byte
	ActionDigest    string
	WorkflowID      string
	ResumeTopic     string
	RequestedAt     time.Time
	ExpiresAt       time.Time
	Decision        []byte
	Metadata        []byte
	UpdatedAt       time.Time
	NotificationKey string
	WakeDeliveredAt *time.Time
	// Route is the route a routed approval was raised under; nil when the
	// approval is not routed.
	Route *ApprovalRouteRecord
	// Kind is ApprovalKindAction, ApprovalKindInput or ApprovalKindDecision.
	Kind string
	// Prompt is a decision's question as asked, and Answer what was chosen.
	// Both are JSON objects owned by the service layer; nil for other kinds.
	Prompt []byte
	Answer []byte
	// MandateTitle is the job's short name, filled on reads that show the
	// approval to a person (GetApproval, ListApprovals); empty elsewhere.
	MandateTitle string
}

// NewApproval is a runtime-generated approval request. NotificationKey is the
// deterministic workflow-step identity that makes creation idempotent.
type NewApproval struct {
	ID              string
	TaskID          string
	Question        string
	Action          []byte
	ActionDigest    string
	WorkflowID      string
	ResumeTopic     string
	RequestedAt     time.Time
	ExpiresAt       time.Time
	Metadata        []byte
	NotificationKey string
	EventFor        ApprovalEventFactory
	// Route, when set, is the signed route the runtime raised the approval
	// under. It is recorded with the approval, before its event, so the
	// request is only ever mailed to the people the route names.
	Route *shadway.ApprovalRoute
	// Audience is who the paused action reaches, for grouping.
	Audience []string
	// Kind defaults to ApprovalKindAction. A decision needs Prompt and does
	// not pause the mandate.
	Kind   string
	Prompt []byte
}

// CreateApproval creates and projects a runtime approval request atomically. A
// repeated notification returns the original row with created=false.
func (s *Store) CreateApproval(ctx context.Context, approval NewApproval) (Approval, bool, error) {
	if approval.ID == "" {
		return Approval{}, false, errors.New("storage: approval ID is required")
	}
	if approval.EventFor == nil {
		return Approval{}, false, errors.New("storage: approval event factory is required")
	}
	if approval.NotificationKey == "" {
		return Approval{}, false, errors.New("storage: approval notification key is required")
	}
	if approval.ActionDigest == "" {
		return Approval{}, false, errors.New("storage: approval action digest is required")
	}
	// The approval's question, action, and metadata are shown to a person and
	// stored verbatim. A protected value belongs in none of them; the alias does.
	if approval.Kind == "" {
		approval.Kind = ApprovalKindAction
	}
	if approval.Kind == ApprovalKindDecision && len(approval.Prompt) == 0 {
		return Approval{}, false, errors.New("storage: a decision needs its prompt")
	}
	if err := s.checkDurable(ctx, "approval", approval.Metadata, approval.Action, []byte(approval.Question), approval.Prompt); err != nil {
		return Approval{}, false, err
	}
	var result Approval
	created := false
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		scope, err := q.GetTaskApprovalScope(ctx, approval.TaskID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: resolve approval task %s: %w", approval.TaskID, err)
		}
		if isTerminalMandateStatus(scope.MandateStatus) {
			return ErrMandateTerminal
		}
		if approval.Kind == ApprovalKindDecision {
			// A replay of an ask that already landed is not a new question.
			if existing, err := q.GetApprovalByNotificationKey(ctx, approval.NotificationKey); err == nil {
				if existing.MandateID != scope.MandateID {
					return errors.New("storage: approval notification identity crossed tenant scope")
				}
				result = approvalFromRow(existing)
				return loadApprovalRoute(ctx, q, &result)
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("storage: read approval notification %s: %w", approval.NotificationKey, err)
			}
			open, err := q.CountOpenDecisions(ctx, scope.MandateID)
			if err != nil {
				return fmt.Errorf("storage: count open decisions for %s: %w", scope.MandateID, err)
			}
			if open >= MaxOpenDecisions {
				return ErrTooManyDecisions
			}
		}

		row, err := q.InsertApproval(ctx, sqlcgen.InsertApprovalParams{
			ID:              approval.ID,
			OrgID:           scope.OrgID,
			Mode:            scope.Mode,
			MandateID:       scope.MandateID,
			Question:        approval.Question,
			Action:          approval.Action,
			ActionDigest:    approval.ActionDigest,
			WorkflowID:      approval.WorkflowID,
			ResumeTopic:     approval.ResumeTopic,
			RequestedAt:     approval.RequestedAt,
			ExpiresAt:       approval.ExpiresAt,
			Metadata:        approval.Metadata,
			NotificationKey: approval.NotificationKey,
			Audience:        nonNilStrings(approval.Audience),
			Kind:            approval.Kind,
			Prompt:          approval.Prompt,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			existing, getErr := q.GetApprovalByNotificationKey(ctx, approval.NotificationKey)
			if getErr != nil {
				return fmt.Errorf("storage: reload approval notification %s: %w", approval.NotificationKey, getErr)
			}
			if existing.OrgID != scope.OrgID || existing.Mode != scope.Mode ||
				existing.MandateID != scope.MandateID {
				return errors.New("storage: approval notification identity crossed tenant scope")
			}
			result = approvalFromRow(existing)
			return loadApprovalRoute(ctx, q, &result)
		}
		if err != nil {
			return fmt.Errorf("storage: insert approval for task %s: %w", approval.TaskID, err)
		}
		result = approvalFromRow(row)
		approvalID := result.ID
		if approval.Route != nil {
			if err := insertRoute(ctx, q, scope.OrgID, scope.Mode, &approvalID, nil, *approval.Route, approval.RequestedAt); err != nil {
				return err
			}
			if err := loadApprovalRoute(ctx, q, &result); err != nil {
				return err
			}
		}

		// A paused request becomes the mandate's head: the job is stopped on it.
		// A decision leaves the head alone, because the job keeps working.
		if approval.Kind != ApprovalKindDecision {
			rows, err := q.SetMandateCurrentApproval(ctx, sqlcgen.SetMandateCurrentApprovalParams{
				ID:                scope.MandateID,
				CurrentApprovalID: &approvalID,
				CurrentSummary:    approval.Question,
				UpdatedAt:         approval.RequestedAt,
			})
			if err != nil {
				return fmt.Errorf("storage: project approval %s onto mandate: %w", result.ID, err)
			}
			if rows != 1 {
				return ErrMandateTerminal
			}
		}

		// The request event is what the email is rendered from, so it names
		// the job the way the person saw it.
		titles, err := q.MandateTitles(ctx, []string{scope.MandateID})
		if err != nil {
			return fmt.Errorf("storage: read job title for %s: %w", result.ID, err)
		}
		if len(titles) == 1 {
			result.MandateTitle = titles[0].Title
		}
		event, err := approval.EventFor(result)
		if err != nil {
			return fmt.Errorf("storage: shape approval request event %s: %w", result.ID, err)
		}
		event.OrgID = scope.OrgID
		event.Mode = scope.Mode
		event.MandateID = scope.MandateID
		event.DedupeKey = "mandate.approval_requested:" + approval.NotificationKey
		if _, err := appendEvent(ctx, q, event); err != nil {
			return fmt.Errorf("storage: append approval request event %s: %w", result.ID, err)
		}
		created = true
		return nil
	})
	return result, created, err
}

// GetApproval reads one approval within an organization and mode.
func (s *Store) GetApproval(ctx context.Context, id, orgID, mode string) (Approval, error) {
	row, err := s.q.GetApproval(ctx, sqlcgen.GetApprovalParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return Approval{}, ErrNotFound
	}
	if err != nil {
		return Approval{}, fmt.Errorf("storage: get approval %s: %w", id, err)
	}
	approval := approvalFromRow(row)
	if err := loadApprovalRoute(ctx, s.q, &approval); err != nil {
		return Approval{}, err
	}
	one := []Approval{approval}
	if err := s.attachMandateTitles(ctx, one); err != nil {
		return Approval{}, err
	}
	return one[0], nil
}

// ApprovalFilter narrows a workspace approval listing.
type ApprovalFilter struct {
	Statuses []string
	Kinds    []string
	Mandate  string
}

// ListApprovals returns approvals newest first within a tenant and mode.
func (s *Store) ListApprovals(
	ctx context.Context,
	orgID string,
	mode string,
	filter ApprovalFilter,
	limit int32,
	afterRequested *time.Time,
	afterID *string,
) ([]Approval, error) {
	statuses := nonNilStrings(filter.Statuses)
	kinds := nonNilStrings(filter.Kinds)
	rows, err := s.q.ListApprovals(ctx, sqlcgen.ListApprovalsParams{
		OrgID:          orgID,
		Mode:           mode,
		Limit:          limit,
		Statuses:       statuses,
		Kinds:          kinds,
		MandateID:      strPtr(filter.Mandate),
		AfterRequested: afterRequested,
		AfterID:        afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list approvals for %s/%s: %w", orgID, mode, err)
	}
	approvals := make([]Approval, len(rows))
	for i, row := range rows {
		approvals[i] = approvalFromRow(row)
	}
	if err := s.attachApprovalRoutes(ctx, approvals); err != nil {
		return nil, err
	}
	if err := s.attachMandateTitles(ctx, approvals); err != nil {
		return nil, err
	}
	return approvals, nil
}

// PendingApprovalCount is how many requests wait on a person, by kind.
type PendingApprovalCount struct {
	Action, Input, Decision int
}

// Total is every pending request.
func (c PendingApprovalCount) Total() int { return c.Action + c.Input + c.Decision }

// CountPendingApprovals counts a workspace's pending requests by kind, leaving
// out questions whose job already ended, as ListApprovals does.
func (s *Store) CountPendingApprovals(ctx context.Context, orgID, mode string) (PendingApprovalCount, error) {
	rows, err := s.q.CountPendingApprovals(ctx, sqlcgen.CountPendingApprovalsParams{OrgID: orgID, Mode: mode})
	if err != nil {
		return PendingApprovalCount{}, fmt.Errorf("storage: count pending approvals for %s/%s: %w", orgID, mode, err)
	}
	var out PendingApprovalCount
	for _, r := range rows {
		switch r.Kind {
		case ApprovalKindAction:
			out.Action = int(r.N)
		case ApprovalKindInput:
			out.Input = int(r.N)
		case ApprovalKindDecision:
			out.Decision = int(r.N)
		}
	}
	return out, nil
}

// attachMandateTitles fills each approval's job title with one query.
func (s *Store) attachMandateTitles(ctx context.Context, approvals []Approval) error {
	if len(approvals) == 0 {
		return nil
	}
	ids := make([]string, 0, len(approvals))
	seen := make(map[string]bool, len(approvals))
	for _, a := range approvals {
		if !seen[a.MandateID] {
			seen[a.MandateID] = true
			ids = append(ids, a.MandateID)
		}
	}
	rows, err := s.q.MandateTitles(ctx, ids)
	if err != nil {
		return fmt.Errorf("storage: read job titles: %w", err)
	}
	titles := make(map[string]string, len(rows))
	for _, r := range rows {
		titles[r.ID] = r.Title
	}
	for i := range approvals {
		approvals[i].MandateTitle = titles[approvals[i].MandateID]
	}
	return nil
}

// ApprovalResolution is an authenticated actor's requested outcome. Inputs are
// already authenticated-encrypted by the service; the storage layer never sees
// their plaintext.
type ApprovalResolution struct {
	Status          string
	Decision        []byte
	InputCiphertext []byte
	InputExpiresAt  time.Time
	At              time.Time
	// Answer is a decision's answer JSON; nil for other kinds.
	Answer []byte
	// WakeFor, when set, shapes the wake that tells the job how the request
	// closed. It is enqueued in the resolving transaction, so a committed
	// answer always reaches its job. Like an event factory it must be pure.
	WakeFor ApprovalWakeFactory
}

// ApprovalWakeFactory shapes the wake for a closed request from the row that
// won. It returns nil when nothing should be woken.
type ApprovalWakeFactory func(Approval) (*WorkflowWake, error)

// ApprovalResolutionWrite reports the state that won the serialized decision.
// Applied is false for an idempotent replay of the same outcome.
type ApprovalResolutionWrite struct {
	Approval Approval
	Applied  bool
}

// ApprovalEventFactory shapes the public, secret-free resolution event from the
// row that actually won inside the transaction. It must be pure and perform no
// I/O because it executes while database locks are held.
type ApprovalEventFactory func(Approval) (outbox.Event, error)

// ResolveApproval serializes a decision against both the approval and mandate,
// stores any encrypted one-use input, and appends the matching public event in
// one transaction. Expired requests and requests belonging to terminal mandates
// fail closed into expired/canceled states instead of accepting a late answer.
func (s *Store) ResolveApproval(
	ctx context.Context,
	id string,
	orgID string,
	mode string,
	resolution ApprovalResolution,
	eventFor ApprovalEventFactory,
) (ApprovalResolutionWrite, error) {
	if resolution.Status != "approved" && resolution.Status != "rejected" {
		return ApprovalResolutionWrite{}, errors.New("storage: approval resolution must be approved or rejected")
	}
	if resolution.At.IsZero() {
		return ApprovalResolutionWrite{}, errors.New("storage: approval resolution time is required")
	}
	if eventFor == nil {
		return ApprovalResolutionWrite{}, errors.New("storage: approval resolution event factory is required")
	}
	// A decision's answer can carry a person's own words. It is stored and
	// shown, so a protected value must not ride in it.
	if err := s.checkDurable(ctx, "approval", resolution.Answer); err != nil {
		return ApprovalResolutionWrite{}, err
	}
	var result ApprovalResolutionWrite
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.LockApprovalForResolution(ctx, sqlcgen.LockApprovalForResolutionParams{
			ID: id, OrgID: orgID, Mode: mode,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock approval %s: %w", id, err)
		}

		current := approvalFromLockedRow(row)
		if current.Status != "pending" {
			if current.Status != resolution.Status {
				return ErrApprovalNotPending
			}
			result.Approval = current
			return loadApprovalRoute(ctx, q, &result.Approval)
		}

		// A route with a no-answer rule is closed by the runtime when the rule
		// applies, not by the clock here: an answer that lands between the
		// deadline and the rule still counts, and the runtime collects it.
		ruled := false
		if route, err := q.GetApprovalRouteByApproval(ctx, &id); err == nil {
			ruled = route.OnTimeout != ""
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("storage: read approval route %s: %w", id, err)
		}

		status := resolution.Status
		decision := resolution.Decision
		inputCiphertext := resolution.InputCiphertext
		answer := resolution.Answer
		switch {
		case isTerminalMandateStatus(row.MandateStatus):
			status = "canceled"
			decision = nil
			inputCiphertext = nil
			answer = nil
		case !ruled && !resolution.At.Before(current.ExpiresAt):
			status = "expired"
			decision = nil
			inputCiphertext = nil
			answer = nil
		}

		updated, err := q.ResolveApproval(ctx, sqlcgen.ResolveApprovalParams{
			ID: id, Status: status, Decision: decision, UpdatedAt: resolution.At, Answer: answer,
		})
		if err != nil {
			return fmt.Errorf("storage: resolve approval %s: %w", id, err)
		}
		result.Approval = approvalFromRow(updated)
		result.Applied = true
		if err := loadApprovalRoute(ctx, q, &result.Approval); err != nil {
			return err
		}

		if status == "approved" && len(inputCiphertext) > 0 {
			if err := q.InsertApprovalInput(ctx, sqlcgen.InsertApprovalInputParams{
				ApprovalID: id,
				Ciphertext: inputCiphertext,
				ExpiresAt:  resolution.InputExpiresAt,
			}); err != nil {
				return fmt.Errorf("storage: store approval input %s: %w", id, err)
			}
		}

		event, err := eventFor(result.Approval)
		if err != nil {
			return fmt.Errorf("storage: shape approval event %s: %w", id, err)
		}
		event.OrgID = current.OrgID
		event.Mode = current.Mode
		event.MandateID = current.MandateID
		event.DedupeKey = "approval.resolved:" + id
		if _, err := appendEvent(ctx, q, event); err != nil {
			return fmt.Errorf("storage: append approval event %s: %w", id, err)
		}
		return enqueueResolutionWake(ctx, q, resolution.WakeFor, result.Approval)
	})
	return result, err
}

// enqueueResolutionWake records the wake a closed request owes its job, inside
// the transaction that closed it. A canceled request has no job left to tell.
func enqueueResolutionWake(ctx context.Context, q *sqlcgen.Queries, wakeFor ApprovalWakeFactory, approval Approval) error {
	if wakeFor == nil || approval.Status == "canceled" {
		return nil
	}
	wake, err := wakeFor(approval)
	if err != nil {
		return fmt.Errorf("storage: shape wake for approval %s: %w", approval.ID, err)
	}
	if wake == nil {
		return nil
	}
	if err := q.EnqueueWorkflowWake(ctx, sqlcgen.EnqueueWorkflowWakeParams{
		WorkflowID: wake.WorkflowID, Topic: wake.Topic, IdempotencyKey: wake.IdempotencyKey, Payload: wake.Payload,
	}); err != nil {
		return fmt.Errorf("storage: enqueue wake for approval %s: %w", approval.ID, err)
	}
	return nil
}

// ExpireApproval closes a still-pending approval when its durable workflow wait
// times out and appends the matching event atomically. A concurrently resolved
// or canceled request is already closed and makes this an idempotent no-op.
func (s *Store) ExpireApproval(
	ctx context.Context,
	notificationKey string,
	at time.Time,
	eventFor ApprovalEventFactory,
) error {
	if eventFor == nil {
		return errors.New("storage: approval expiration event factory is required")
	}
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.LockApprovalByNotificationKey(ctx, notificationKey)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("storage: lock approval notification %s: %w", notificationKey, err)
		}
		current := approvalFromRow(row)
		if current.Status != "pending" {
			return nil
		}
		if at.Before(current.ExpiresAt) {
			return errors.New("storage: cannot expire an approval before its deadline")
		}
		updated, err := q.ResolveApproval(ctx, sqlcgen.ResolveApprovalParams{
			ID: current.ID, Status: "expired", Decision: nil, UpdatedAt: at,
		})
		if err != nil {
			return fmt.Errorf("storage: expire approval %s: %w", current.ID, err)
		}
		approval := approvalFromRow(updated)
		if err := loadApprovalRoute(ctx, q, &approval); err != nil {
			return err
		}
		event, err := eventFor(approval)
		if err != nil {
			return fmt.Errorf("storage: shape expired approval event %s: %w", approval.ID, err)
		}
		event.OrgID = approval.OrgID
		event.Mode = approval.Mode
		event.MandateID = approval.MandateID
		event.DedupeKey = "approval.resolved:" + approval.ID
		if _, err := appendEvent(ctx, q, event); err != nil {
			return fmt.Errorf("storage: append expired approval event %s: %w", approval.ID, err)
		}
		return nil
	})
}

// ExpireDueDecisions closes up to limit pending decisions whose deadline has
// passed, each with its event and the wake that tells its job nobody answered
// (or, for a job that already ended, as canceled with no wake).
// Nothing waits on a decision, so unlike a paused approval no workflow timeout
// closes it; this sweep does. Rows are claimed with skip locked, so several
// workers can sweep at once, and a decision answered meanwhile is no longer
// pending and is left alone. It reports how many it closed.
func (s *Store) ExpireDueDecisions(
	ctx context.Context,
	now time.Time,
	limit int32,
	eventFor ApprovalEventFactory,
	wakeFor ApprovalWakeFactory,
) (int, error) {
	if eventFor == nil {
		return 0, errors.New("storage: decision expiry event factory is required")
	}
	closed := 0
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		rows, err := q.ListDueDecisions(ctx, sqlcgen.ListDueDecisionsParams{Now: now, BatchLimit: limit})
		if err != nil {
			return fmt.Errorf("storage: list due decisions: %w", err)
		}
		for _, row := range rows {
			// A decision outlived by its job closes as canceled, with no wake.
			status := "expired"
			if isTerminalMandateStatus(row.MandateStatus) {
				status = "canceled"
			}
			updated, err := q.ResolveApproval(ctx, sqlcgen.ResolveApprovalParams{
				ID: row.ID, Status: status, UpdatedAt: now,
			})
			if err != nil {
				return fmt.Errorf("storage: expire decision %s: %w", row.ID, err)
			}
			approval := approvalFromRow(updated)
			if err := loadApprovalRoute(ctx, q, &approval); err != nil {
				return err
			}
			event, err := eventFor(approval)
			if err != nil {
				return fmt.Errorf("storage: shape expired decision event %s: %w", approval.ID, err)
			}
			event.OrgID = approval.OrgID
			event.Mode = approval.Mode
			event.MandateID = approval.MandateID
			event.DedupeKey = "approval.resolved:" + approval.ID
			if _, err := appendEvent(ctx, q, event); err != nil {
				return fmt.Errorf("storage: append expired decision event %s: %w", approval.ID, err)
			}
			if err := enqueueResolutionWake(ctx, q, wakeFor, approval); err != nil {
				return err
			}
			closed++
		}
		return nil
	})
	return closed, err
}

// MarkApprovalWakeDelivered records that the durable workflow accepted the
// decision message. The send itself is idempotent, so a crash before this marker
// only causes the same logical message to be re-sent.
func (s *Store) MarkApprovalWakeDelivered(ctx context.Context, id string, at time.Time) error {
	if err := s.q.MarkApprovalWakeDelivered(ctx, sqlcgen.MarkApprovalWakeDeliveredParams{
		ID: id, WakeDeliveredAt: &at,
	}); err != nil {
		return fmt.Errorf("storage: mark approval wake delivered %s: %w", id, err)
	}
	return nil
}

// ApprovalInput is encrypted, short-lived human input plus the database-owned
// tenant scope used as authenticated-encryption context.
type ApprovalInput struct {
	ApprovalID string
	OrgID      string
	Mode       string
	Ciphertext []byte
	ExpiresAt  time.Time
}

// GetApprovalInput loads encrypted ephemeral input for the execution boundary.
func (s *Store) GetApprovalInput(ctx context.Context, id string) (ApprovalInput, error) {
	row, err := s.q.GetApprovalInput(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ApprovalInput{}, ErrNotFound
	}
	if err != nil {
		return ApprovalInput{}, fmt.Errorf("storage: get approval input %s: %w", id, err)
	}
	return ApprovalInput{
		ApprovalID: row.ApprovalID,
		OrgID:      row.OrgID,
		Mode:       row.Mode,
		Ciphertext: row.Ciphertext,
		ExpiresAt:  row.ExpiresAt,
	}, nil
}

// DeleteApprovalInput permanently removes an input after the provider call.
func (s *Store) DeleteApprovalInput(ctx context.Context, id string) error {
	if err := s.q.DeleteApprovalInput(ctx, id); err != nil {
		return fmt.Errorf("storage: delete approval input %s: %w", id, err)
	}
	return nil
}

// HasApprovalInput reports whether a decision has an unconsumed encrypted input.
func (s *Store) HasApprovalInput(ctx context.Context, id string) (bool, error) {
	exists, err := s.q.HasApprovalInput(ctx, id)
	if err != nil {
		return false, fmt.Errorf("storage: inspect approval input %s: %w", id, err)
	}
	return exists, nil
}

func approvalFromRow(row sqlcgen.Approval) Approval {
	return Approval{
		ID:              row.ID,
		OrgID:           row.OrgID,
		Mode:            row.Mode,
		MandateID:       row.MandateID,
		Status:          row.Status,
		Question:        row.Question,
		Action:          row.Action,
		ActionDigest:    row.ActionDigest,
		WorkflowID:      row.WorkflowID,
		ResumeTopic:     row.ResumeTopic,
		RequestedAt:     row.RequestedAt,
		ExpiresAt:       row.ExpiresAt,
		Decision:        row.Decision,
		Metadata:        row.Metadata,
		UpdatedAt:       row.UpdatedAt,
		NotificationKey: row.NotificationKey,
		WakeDeliveredAt: row.WakeDeliveredAt,
		Kind:            row.Kind,
		Prompt:          row.Prompt,
		Answer:          row.Answer,
	}
}

func approvalFromLockedRow(row sqlcgen.LockApprovalForResolutionRow) Approval {
	return Approval{
		ID:              row.ID,
		OrgID:           row.OrgID,
		Mode:            row.Mode,
		MandateID:       row.MandateID,
		Status:          row.Status,
		Question:        row.Question,
		Action:          row.Action,
		ActionDigest:    row.ActionDigest,
		WorkflowID:      row.WorkflowID,
		ResumeTopic:     row.ResumeTopic,
		RequestedAt:     row.RequestedAt,
		ExpiresAt:       row.ExpiresAt,
		Decision:        row.Decision,
		Metadata:        row.Metadata,
		UpdatedAt:       row.UpdatedAt,
		NotificationKey: row.NotificationKey,
		WakeDeliveredAt: row.WakeDeliveredAt,
		Kind:            row.Kind,
		Prompt:          row.Prompt,
		Answer:          row.Answer,
	}
}
