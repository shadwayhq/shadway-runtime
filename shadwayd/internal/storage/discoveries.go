package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// ErrDiscoveryStale reports a write against a discovery run that has moved
// on: a newer start bumped its generation, or another runner took the lease.
// The writer must drop its results instead of retrying.
var ErrDiscoveryStale = errors.New("storage: discovery run is stale")

// Discovery is one person's first-run read. The JSON columns are owned by the
// discovery package; storage only moves them.
type Discovery struct {
	ID          string
	OrgID       string
	Mode        string
	UserID      string
	State       string
	Stage       string
	Email       string
	DisplayName string
	TimeZone    string
	MailboxID   string
	WorkHint    string
	Counts      json.RawMessage
	Profile     json.RawMessage
	Found       json.RawMessage
	Ready       json.RawMessage
	Dismissed   []string
	Generation  int
	Attempts    int
	LeaseOwner  string
	LeaseUntil  *time.Time
	LastError   string
	StartedAt   time.Time
	UpdatedAt   time.Time
	FinishedAt  *time.Time
}

// DiscoveryStart is what a start writes. Stage is where the new run begins;
// the JSON fields are the results it keeps from the previous run (nil clears
// them), so a restart that only re-reads mail keeps the website conclusions.
type DiscoveryStart struct {
	OrgID       string
	Mode        string
	UserID      string
	Stage       string
	Email       string
	DisplayName string
	TimeZone    string
	MailboxID   string
	WorkHint    string
	Profile     json.RawMessage
	Ready       json.RawMessage
	Found       json.RawMessage
	Counts      json.RawMessage
}

// DiscoveryPatch is a runner's progress write. Nil fields are left unchanged.
type DiscoveryPatch struct {
	State     *string
	Stage     *string
	Counts    json.RawMessage
	Profile   json.RawMessage
	Found     json.RawMessage
	Ready     json.RawMessage
	LastError *string
	Finished  bool
}

const discoveryColumns = `id, org_id, mode, user_id, state, stage, email, display_name, time_zone,
 coalesce(mailbox_id, ''), work_hint, counts, profile, found, ready, dismissed, generation, attempts,
 coalesce(lease_owner, ''), lease_until, last_error, started_at, updated_at, finished_at`

func scanDiscovery(row pgx.Row) (Discovery, error) {
	var d Discovery
	err := row.Scan(&d.ID, &d.OrgID, &d.Mode, &d.UserID, &d.State, &d.Stage, &d.Email, &d.DisplayName, &d.TimeZone,
		&d.MailboxID, &d.WorkHint, &d.Counts, &d.Profile, &d.Found, &d.Ready, &d.Dismissed, &d.Generation, &d.Attempts,
		&d.LeaseOwner, &d.LeaseUntil, &d.LastError, &d.StartedAt, &d.UpdatedAt, &d.FinishedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Discovery{}, ErrNotFound
	}
	return d, err
}

// GetDiscovery returns the person's run, or ErrNotFound when they have none.
func (s *Store) GetDiscovery(ctx context.Context, orgID, mode, userID string) (Discovery, error) {
	return scanDiscovery(s.pool.QueryRow(ctx,
		`select `+discoveryColumns+` from discoveries where org_id = $1 and mode = $2 and user_id = $3`,
		orgID, mode, userID))
}

// StartDiscovery queues a run for the person. expectGeneration 0 creates the
// row; otherwise the row is restarted only if it is still at that generation,
// so two concurrent starts cannot both win. A lost race returns
// ErrDiscoveryStale and the caller re-reads.
func (s *Store) StartDiscovery(ctx context.Context, st DiscoveryStart, expectGeneration int) (Discovery, error) {
	orEmpty := func(raw json.RawMessage, empty string) []byte {
		if len(raw) == 0 {
			return []byte(empty)
		}
		return raw
	}
	var mailbox *string
	if st.MailboxID != "" {
		mailbox = &st.MailboxID
	}
	args := []any{st.OrgID, st.Mode, st.UserID, st.Stage, st.Email, st.DisplayName, st.TimeZone, mailbox, st.WorkHint,
		orEmpty(st.Profile, "{}"), orEmpty(st.Ready, "[]"), orEmpty(st.Found, "[]"), orEmpty(st.Counts, "{}")}
	if expectGeneration == 0 {
		d, err := scanDiscovery(s.pool.QueryRow(ctx, `insert into discoveries
 (id, org_id, mode, user_id, state, stage, email, display_name, time_zone, mailbox_id, work_hint, profile, ready, found, counts)
 values ($14, $1, $2, $3, 'queued', $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
 on conflict (org_id, mode, user_id) do nothing
 returning `+discoveryColumns, append(args, ids.New("dsc"))...))
		if errors.Is(err, ErrNotFound) {
			return Discovery{}, ErrDiscoveryStale
		}
		return d, err
	}
	d, err := scanDiscovery(s.pool.QueryRow(ctx, `update discoveries set
 state = 'queued', stage = $4, email = $5, display_name = $6, time_zone = $7, mailbox_id = $8, work_hint = $9,
 profile = $10, ready = $11, found = $12, counts = $13,
 generation = generation + 1, attempts = 0, lease_owner = null, lease_until = null, last_error = '',
 started_at = now(), updated_at = now(), finished_at = null
 where org_id = $1 and mode = $2 and user_id = $3 and generation = $14
 returning `+discoveryColumns, append(args, expectGeneration)...))
	if errors.Is(err, ErrNotFound) {
		return Discovery{}, ErrDiscoveryStale
	}
	return d, err
}

// ClaimDiscovery leases the oldest unsettled run whose lease is free. A run
// whose runner died is picked up again here once its lease lapses; one that
// has used maxAttempts is failed instead, so a run that crashes the process
// cannot loop forever.
func (s *Store) ClaimDiscovery(ctx context.Context, owner string, lease time.Duration, maxAttempts int) (Discovery, bool, error) {
	if _, err := s.pool.Exec(ctx, `update discoveries set state = 'failed', last_error = 'gave up after repeated attempts',
 lease_owner = null, lease_until = null, finished_at = now(), updated_at = now()
 where state in ('queued','running') and attempts >= $1 and (lease_until is null or lease_until < now())`, maxAttempts); err != nil {
		return Discovery{}, false, fmt.Errorf("storage: fail exhausted discoveries: %w", err)
	}
	d, err := scanDiscovery(s.pool.QueryRow(ctx, `update discoveries set state = 'running', lease_owner = $1,
 lease_until = now() + make_interval(secs => $2), attempts = attempts + 1, updated_at = now()
 where id = (select id from discoveries
   where state in ('queued','running') and (lease_until is null or lease_until < now())
   order by updated_at limit 1 for update skip locked)
 returning `+discoveryColumns, owner, lease.Seconds()))
	if errors.Is(err, ErrNotFound) {
		return Discovery{}, false, nil
	}
	if err != nil {
		return Discovery{}, false, fmt.Errorf("storage: claim discovery: %w", err)
	}
	return d, true, nil
}

// RenewDiscoveryLease extends a held lease. ErrDiscoveryStale means the run
// was restarted or taken over and the runner must stop.
func (s *Store) RenewDiscoveryLease(ctx context.Context, id, owner string, generation int, lease time.Duration) error {
	tag, err := s.pool.Exec(ctx, `update discoveries set lease_until = now() + make_interval(secs => $4)
 where id = $1 and lease_owner = $2 and generation = $3 and state = 'running'`, id, owner, generation, lease.Seconds())
	if err != nil {
		return fmt.Errorf("storage: renew discovery lease: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrDiscoveryStale
	}
	return nil
}

// SaveDiscovery writes a runner's progress under its lease and generation.
func (s *Store) SaveDiscovery(ctx context.Context, id, owner string, generation int, p DiscoveryPatch) error {
	tag, err := s.pool.Exec(ctx, `update discoveries set
 state = coalesce($4, state), stage = coalesce($5, stage),
 counts = coalesce($6, counts), profile = coalesce($7, profile), found = coalesce($8, found), ready = coalesce($9, ready),
 last_error = coalesce($10, last_error),
 finished_at = case when $11 then now() else finished_at end,
 lease_owner = case when $11 then null else lease_owner end,
 lease_until = case when $11 then null else lease_until end,
 updated_at = now()
 where id = $1 and lease_owner = $2 and generation = $3`,
		id, owner, generation, p.State, p.Stage, nullJSON(p.Counts), nullJSON(p.Profile), nullJSON(p.Found), nullJSON(p.Ready),
		p.LastError, p.Finished)
	if err != nil {
		return fmt.Errorf("storage: save discovery: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrDiscoveryStale
	}
	return nil
}

// DismissDiscoveryJob hides one suggested job from the person for good.
func (s *Store) DismissDiscoveryJob(ctx context.Context, orgID, mode, userID, jobID string) error {
	tag, err := s.pool.Exec(ctx, `update discoveries set dismissed = array_append(dismissed, $4), updated_at = now()
 where org_id = $1 and mode = $2 and user_id = $3 and not ($4 = any(dismissed))`, orgID, mode, userID, jobID)
	if err != nil {
		return fmt.Errorf("storage: dismiss discovery job: %w", err)
	}
	if tag.RowsAffected() == 0 {
		if _, err := s.GetDiscovery(ctx, orgID, mode, userID); err != nil {
			return err
		}
	}
	return nil
}

// nullJSON passes an absent patch field as SQL null so coalesce keeps the
// stored value.
func nullJSON(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return nil
	}
	return raw
}
