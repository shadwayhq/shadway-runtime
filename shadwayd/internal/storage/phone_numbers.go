package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Phone-number assignment statuses. provisioning is the newborn state before the
// backing resource settles; the middle states drive the per-agent binding
// lifecycle; released is terminal. assigning/unassigning are the in-flight states
// a crash can strand, which the converger re-drives.
const (
	PhoneProvisioning = "provisioning"
	PhoneAvailable    = "available"
	PhoneAssigning    = "assigning"
	PhoneAssigned     = "assigned"
	PhoneDraining     = "draining"
	PhoneUnassigning  = "unassigning"
	PhoneQuarantined  = "quarantined"
	PhoneReleased     = "released"
)

// ErrPhonePoolEmpty means no available number could be claimed — the caller must
// provision a new one rather than draw from the pool.
var ErrPhonePoolEmpty = errors.New("storage: phone pool empty")

// ErrPhoneStateConflict means a guarded transition found the row in a different
// status than the caller expected — a stale convergence pass that lost the race.
var ErrPhoneStateConflict = errors.New("storage: phone number state conflict")

// PhoneNumber is one number in the org pool: its E.164, its backing managed
// resource, and its per-agent assignment. The pn_ id is the public resource id.
type PhoneNumber struct {
	ID               string
	OrgID            string
	Mode             string
	ResourceID       string
	E164             string
	AssignmentStatus string
	AssignedAgentID  string
	DesiredAgentID   string
	VoiceAgentRef    string
	QuarantinedUntil *time.Time
	LastError        string
	// The number's profile: the name it shows as when calling (and whether
	// carriers have it yet), whether it is the workspace's default, what
	// happens when someone calls it, and where it rings.
	DisplayName       string
	DisplayNameStatus string
	IsDefault         bool
	InboundMode       string
	Greeting          string
	NumberType        string
	Locality          string
	Region            string
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// Inbound modes: Shadway answers and continues the caller's job, or takes a
// message.
const (
	InboundAnswer    = "answer"
	InboundVoicemail = "voicemail"
)

// Caller-name listing states.
const (
	DisplayNameNone    = "none"
	DisplayNamePending = "pending"
	DisplayNameListed  = "listed"
	DisplayNameFailed  = "failed"
)

// NewPhoneNumber opens a pool row for a number whose candidate E.164 is already
// chosen and whose backing managed resource is provisioning.
type NewPhoneNumber struct {
	OrgID            string
	Mode             string
	ResourceID       string
	E164             string
	AssignmentStatus string
}

// CreatePhoneNumber opens a pool row, minting its pn_ id.
func (s *Store) CreatePhoneNumber(ctx context.Context, n NewPhoneNumber) (PhoneNumber, error) {
	status := n.AssignmentStatus
	if status == "" {
		status = PhoneProvisioning
	}
	row, err := s.q.CreatePhoneNumber(ctx, sqlcgen.CreatePhoneNumberParams{
		ID: ids.New("pn"), OrgID: n.OrgID, Mode: n.Mode,
		ResourceID: n.ResourceID, E164: n.E164, AssignmentStatus: status,
	})
	if err != nil {
		return PhoneNumber{}, fmt.Errorf("storage: create phone number: %w", err)
	}
	return phoneNumberFromRow(row), nil
}

// GetPhoneNumber reads one number within an organization and mode.
func (s *Store) GetPhoneNumber(ctx context.Context, id, orgID, mode string) (PhoneNumber, error) {
	row, err := s.q.GetPhoneNumber(ctx, sqlcgen.GetPhoneNumberParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return PhoneNumber{}, ErrNotFound
	}
	if err != nil {
		return PhoneNumber{}, fmt.Errorf("storage: get phone number %s: %w", id, err)
	}
	return phoneNumberFromRow(row), nil
}

// GetPhoneNumberByResource resolves a backing managed-resource id to its pool row,
// so the provisioner can settle E.164 and status once Telnyx and Retell are done.
func (s *Store) GetPhoneNumberByResource(ctx context.Context, resourceID string) (PhoneNumber, error) {
	row, err := s.q.GetPhoneNumberByResource(ctx, resourceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return PhoneNumber{}, ErrNotFound
	}
	if err != nil {
		return PhoneNumber{}, fmt.Errorf("storage: get phone number by resource %s: %w", resourceID, err)
	}
	return phoneNumberFromRow(row), nil
}

// GetPhoneNumberByE164 resolves an inbound call's receiving number to its pool row
// — the inbound decision hook's first step in scoping the call to a tenant.
func (s *Store) GetPhoneNumberByE164(ctx context.Context, e164 string) (PhoneNumber, error) {
	row, err := s.q.GetPhoneNumberByE164(ctx, e164)
	if errors.Is(err, pgx.ErrNoRows) {
		return PhoneNumber{}, ErrNotFound
	}
	if err != nil {
		return PhoneNumber{}, fmt.Errorf("storage: get phone number by e164 %s: %w", e164, err)
	}
	return phoneNumberFromRow(row), nil
}

// GetPhoneNumberByAgent resolves an agent to the number bound to it — the runtime
// resolution behind a task's resource pin and inbound routing. ErrNotFound when
// the agent holds no settled binding.
func (s *Store) GetPhoneNumberByAgent(ctx context.Context, agentID, orgID, mode string) (PhoneNumber, error) {
	row, err := s.q.GetPhoneNumberByAgent(ctx, sqlcgen.GetPhoneNumberByAgentParams{
		AssignedAgentID: strPtr(agentID), OrgID: orgID, Mode: mode,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return PhoneNumber{}, ErrNotFound
	}
	if err != nil {
		return PhoneNumber{}, fmt.Errorf("storage: get phone number for agent %s: %w", agentID, err)
	}
	return phoneNumberFromRow(row), nil
}

// ListPhoneNumbers returns up to limit numbers for a tenant scope, newest first,
// resuming strictly after the (afterCreated, afterID) cursor. Empty statuses means
// no status filter.
func (s *Store) ListPhoneNumbers(ctx context.Context, orgID, mode string, statuses []string, limit int32, afterCreated *time.Time, afterID *string) ([]PhoneNumber, error) {
	rows, err := s.q.ListPhoneNumbers(ctx, sqlcgen.ListPhoneNumbersParams{
		OrgID: orgID, Mode: mode, Statuses: nonNilStrings(statuses),
		AfterCreated: afterCreated, AfterID: afterID, Limit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list phone numbers for %s/%s: %w", orgID, mode, err)
	}
	out := make([]PhoneNumber, len(rows))
	for i, row := range rows {
		out[i] = phoneNumberFromRow(row)
	}
	return out, nil
}

// CountActivePhoneNumbers counts the numbers a tenant holds that are not yet
// released — the quota denominator. Read inside the reservation transaction.
func (s *Store) CountActivePhoneNumbers(ctx context.Context, orgID, mode string) (int64, error) {
	n, err := s.q.CountActivePhoneNumbers(ctx, sqlcgen.CountActivePhoneNumbersParams{OrgID: orgID, Mode: mode})
	if err != nil {
		return 0, fmt.Errorf("storage: count active phone numbers for %s/%s: %w", orgID, mode, err)
	}
	return n, nil
}

// ClaimAvailablePhoneNumber atomically takes the oldest available number toward
// desiredAgentID, moving it into 'assigning'. ErrPhonePoolEmpty when none is free.
func (s *Store) ClaimAvailablePhoneNumber(ctx context.Context, orgID, mode, desiredAgentID string) (PhoneNumber, error) {
	row, err := s.q.ClaimAvailablePhoneNumber(ctx, sqlcgen.ClaimAvailablePhoneNumberParams{
		OrgID: orgID, Mode: mode, DesiredAgentID: strPtr(desiredAgentID),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return PhoneNumber{}, ErrPhonePoolEmpty
	}
	if err != nil {
		return PhoneNumber{}, fmt.Errorf("storage: claim available phone number for %s/%s: %w", orgID, mode, err)
	}
	return phoneNumberFromRow(row), nil
}

// PhoneNumberTransition is one guarded state change: the row must still be in From
// for the change to land. The caller supplies the complete assignment fields for
// the target state; empty agent ids clear the columns, and a non-empty E164 sets
// it while empty leaves it unchanged.
type PhoneNumberTransition struct {
	ID               string
	OrgID            string
	Mode             string
	From             string
	To               string
	AssignedAgentID  string
	DesiredAgentID   string
	QuarantinedUntil *time.Time
	E164             string
	LastError        string
}

// TransitionPhoneNumber applies a guarded state change, returning
// ErrPhoneStateConflict when the row is no longer in the expected From status.
func (s *Store) TransitionPhoneNumber(ctx context.Context, t PhoneNumberTransition) (PhoneNumber, error) {
	row, err := s.q.TransitionPhoneNumber(ctx, sqlcgen.TransitionPhoneNumberParams{
		ID: t.ID, OrgID: t.OrgID, Mode: t.Mode, FromStatus: t.From, ToStatus: t.To,
		AssignedAgentID: strPtr(t.AssignedAgentID), DesiredAgentID: strPtr(t.DesiredAgentID),
		QuarantinedUntil: t.QuarantinedUntil, E164: t.E164, LastError: t.LastError,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return PhoneNumber{}, ErrPhoneStateConflict
	}
	if err != nil {
		return PhoneNumber{}, fmt.Errorf("storage: transition phone number %s %s->%s: %w", t.ID, t.From, t.To, err)
	}
	return phoneNumberFromRow(row), nil
}

// ListDrainingPhoneNumbers returns numbers waiting for their last task pin to
// clear before they can be unbound.
func (s *Store) ListDrainingPhoneNumbers(ctx context.Context, limit int32) ([]PhoneNumber, error) {
	rows, err := s.q.ListDrainingPhoneNumbers(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list draining phone numbers: %w", err)
	}
	out := make([]PhoneNumber, len(rows))
	for i, row := range rows {
		out[i] = phoneNumberFromRow(row)
	}
	return out, nil
}

// ListExpiredQuarantinePhoneNumbers returns quarantined numbers whose cooldown has
// elapsed as of now, so the sweep can return them to the pool.
func (s *Store) ListExpiredQuarantinePhoneNumbers(ctx context.Context, now time.Time, limit int32) ([]PhoneNumber, error) {
	rows, err := s.q.ListExpiredQuarantinePhoneNumbers(ctx, sqlcgen.ListExpiredQuarantinePhoneNumbersParams{Now: now, Limit: limit})
	if err != nil {
		return nil, fmt.Errorf("storage: list expired quarantine phone numbers: %w", err)
	}
	out := make([]PhoneNumber, len(rows))
	for i, row := range rows {
		out[i] = phoneNumberFromRow(row)
	}
	return out, nil
}

// CountActiveTaskPinsForResource counts task pins on a resource still held by
// unfinished mandates — the guard against unbinding or releasing a live number.
func (s *Store) CountActiveTaskPinsForResource(ctx context.Context, resourceID string) (int64, error) {
	n, err := s.q.CountActiveTaskPinsForResource(ctx, resourceID)
	if err != nil {
		return 0, fmt.Errorf("storage: count active task pins for resource %s: %w", resourceID, err)
	}
	return n, nil
}

func phoneNumberFromRow(row sqlcgen.PhoneNumber) PhoneNumber {
	return PhoneNumber{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode,
		ResourceID: row.ResourceID, E164: row.E164, AssignmentStatus: row.AssignmentStatus,
		AssignedAgentID: derefStr(row.AssignedAgentID), DesiredAgentID: derefStr(row.DesiredAgentID),
		VoiceAgentRef: row.VoiceAgentRef, QuarantinedUntil: row.QuarantinedUntil,
		LastError: row.LastError, DisplayName: row.DisplayName, DisplayNameStatus: row.DisplayNameStatus,
		IsDefault: row.IsDefault, InboundMode: row.InboundMode, Greeting: row.Greeting,
		NumberType: row.NumberType, Locality: row.Locality, Region: row.Region,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

// PhoneNumberProfile is what a person sets on a number.
type PhoneNumberProfile struct {
	DisplayName       string
	DisplayNameStatus string
	InboundMode       string
	Greeting          string
	NumberType        string
	Locality          string
	Region            string
}

// UpdatePhoneNumberProfile writes a number's profile.
func (s *Store) UpdatePhoneNumberProfile(ctx context.Context, id, orgID, mode string, p PhoneNumberProfile) (PhoneNumber, error) {
	row, err := s.q.UpdatePhoneNumberProfile(ctx, sqlcgen.UpdatePhoneNumberProfileParams{
		ID: id, OrgID: orgID, Mode: mode, DisplayName: p.DisplayName, DisplayNameStatus: p.DisplayNameStatus,
		InboundMode: p.InboundMode, Greeting: p.Greeting, NumberType: p.NumberType,
		Locality: p.Locality, Region: p.Region,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return PhoneNumber{}, ErrNotFound
	}
	if err != nil {
		return PhoneNumber{}, fmt.Errorf("storage: update phone number %s: %w", id, err)
	}
	return phoneNumberFromRow(row), nil
}

// SetDefaultPhoneNumber makes one number the workspace's default outbound
// number, unsetting the previous default in the same transaction.
func (s *Store) SetDefaultPhoneNumber(ctx context.Context, id, orgID, mode string) (PhoneNumber, error) {
	var out sqlcgen.PhoneNumber
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.ClearDefaultPhoneNumber(ctx, sqlcgen.ClearDefaultPhoneNumberParams{OrgID: orgID, Mode: mode}); err != nil {
			return fmt.Errorf("storage: clear default number: %w", err)
		}
		var err error
		out, err = q.SetDefaultPhoneNumber(ctx, sqlcgen.SetDefaultPhoneNumberParams{ID: id, OrgID: orgID, Mode: mode})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: set default number %s: %w", id, err)
		}
		return nil
	})
	if err != nil {
		return PhoneNumber{}, err
	}
	return phoneNumberFromRow(out), nil
}

// GetDefaultPhoneNumber reads the workspace's default number.
func (s *Store) GetDefaultPhoneNumber(ctx context.Context, orgID, mode string) (PhoneNumber, error) {
	row, err := s.q.GetDefaultPhoneNumber(ctx, sqlcgen.GetDefaultPhoneNumberParams{OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return PhoneNumber{}, ErrNotFound
	}
	if err != nil {
		return PhoneNumber{}, fmt.Errorf("storage: get default number: %w", err)
	}
	return phoneNumberFromRow(row), nil
}
