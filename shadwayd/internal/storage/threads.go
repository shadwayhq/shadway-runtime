package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ErrProtectedContent marks a thread message the protected-data boundary
// refused to store, such as a pasted card number. Nothing was written.
var ErrProtectedContent = errors.New("storage: message withheld by the protected-data boundary")

// ThreadScope is whose threads a call may touch: one person (actor) inside one
// organization and mode. Threads are private to the person who started them.
type ThreadScope struct {
	OrgID        string
	Mode         string
	OwnerActorID string
}

// Thread is one thread row. Its JSON documents stay raw here: the threads
// package owns their shape, and storage only moves them.
type Thread struct {
	ID                    string
	OrgID                 string
	Mode                  string
	OwnerActorID          string
	ClientID              string
	Title                 string
	State                 string
	Revision              int
	Version               int64
	Draft                 []byte
	Summary               []byte
	MandateID             *string
	MandateIDs            []string
	Launch                []byte
	TurnID                *string
	TurnClientID          *string
	TurnStartedAt         *time.Time
	TurnOwner             *string
	TurnError             *string
	WatchMandateID        *string
	NarratedSeq           int64
	Narrations            int
	NarrationClaimedUntil *time.Time
	// JobDigest is the job summary the thread last showed; see the narrator.
	JobDigest *string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ThreadMessage is one transcript entry.
type ThreadMessage struct {
	Seq       int
	ID        string
	Role      string
	Kind      string
	Body      string
	ReplyTo   *string
	CreatedAt time.Time
}

// ThreadListItem is the slice of a thread the recents list shows.
type ThreadListItem struct {
	ID        string
	Title     string
	State     string
	MandateID *string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// NewThread is a thread about to be created with its first message.
type NewThread struct {
	ID       string
	ClientID string
	Title    string
	// State defaults to drafting.
	State string
}

// DueNarration is a thread whose watched mandate has events it has not
// narrated yet, up to Head.
type DueNarration struct {
	ThreadID    string
	Scope       ThreadScope
	MandateID   string
	NarratedSeq int64
	Head        int64
}

// ThreadTx is one transaction holding a thread's row lock. The threads package
// decides what changes; ThreadTx only reads and writes inside the lock, so
// every decision is made against the row as it is now.
type ThreadTx struct {
	ctx    context.Context
	store  *Store
	q      *sqlcgen.Queries
	thread Thread
}

// Thread returns the locked row as it was read.
func (tx *ThreadTx) Thread() Thread { return tx.thread }

// Messages returns the whole transcript, oldest first.
func (tx *ThreadTx) Messages() ([]ThreadMessage, error) {
	return listThreadMessages(tx.ctx, tx.q, tx.thread.ID)
}

// Message returns the message with the given id, or ErrNotFound.
func (tx *ThreadTx) Message(id string) (ThreadMessage, error) {
	row, err := tx.q.GetThreadMessage(tx.ctx, sqlcgen.GetThreadMessageParams{ThreadID: tx.thread.ID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return ThreadMessage{}, ErrNotFound
	}
	if err != nil {
		return ThreadMessage{}, fmt.Errorf("storage: get thread message: %w", err)
	}
	return threadMessageFromRow(row), nil
}

// ReplyTo returns Shadway's reply to the person's message clientID, or
// ErrNotFound when it has not been answered.
func (tx *ThreadTx) ReplyTo(clientID string) (ThreadMessage, error) {
	row, err := tx.q.GetThreadReply(tx.ctx, sqlcgen.GetThreadReplyParams{ThreadID: tx.thread.ID, ReplyTo: &clientID})
	if errors.Is(err, pgx.ErrNoRows) {
		return ThreadMessage{}, ErrNotFound
	}
	if err != nil {
		return ThreadMessage{}, fmt.Errorf("storage: get thread reply: %w", err)
	}
	return threadMessageFromRow(row), nil
}

// Append adds a message after the last one and returns it with its sequence.
// The body passes the protected-data boundary first; a refused body returns
// ErrProtectedContent and writes nothing.
func (tx *ThreadTx) Append(m ThreadMessage) (ThreadMessage, error) {
	if err := tx.store.checkDurable(tx.ctx, "thread_message", []byte(m.Body)); err != nil {
		return ThreadMessage{}, fmt.Errorf("%w: %v", ErrProtectedContent, err)
	}
	last, err := tx.q.LastThreadMessageSeq(tx.ctx, tx.thread.ID)
	if err != nil {
		return ThreadMessage{}, fmt.Errorf("storage: last thread message: %w", err)
	}
	m.Seq = int(last) + 1
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Now().UTC()
	}
	if err := tx.q.InsertThreadMessage(tx.ctx, sqlcgen.InsertThreadMessageParams{
		ThreadID: tx.thread.ID, Seq: int32(m.Seq), ID: m.ID, Role: m.Role, Kind: m.Kind,
		Body: m.Body, ReplyTo: m.ReplyTo, CreatedAt: m.CreatedAt,
	}); err != nil {
		return ThreadMessage{}, fmt.Errorf("storage: append thread message: %w", err)
	}
	return m, nil
}

// Save writes the thread's mutable columns. The JSON documents are screened by
// the protected-data boundary like the transcript: they hold model output that
// becomes durable.
func (tx *ThreadTx) Save(t Thread) error {
	if err := tx.store.checkDurable(tx.ctx, "thread", t.Draft, t.Summary); err != nil {
		return fmt.Errorf("%w: %v", ErrProtectedContent, err)
	}
	mandateIDs := t.MandateIDs
	if mandateIDs == nil {
		mandateIDs = []string{}
	}
	if err := tx.q.UpdateThread(tx.ctx, sqlcgen.UpdateThreadParams{
		ID: tx.thread.ID, Title: t.Title, State: t.State, Revision: int32(t.Revision), Version: t.Version,
		Draft: t.Draft, Summary: t.Summary,
		MandateID: t.MandateID, MandateIds: mandateIDs, Launch: t.Launch,
		TurnID: t.TurnID, TurnClientID: t.TurnClientID, TurnStartedAt: t.TurnStartedAt,
		TurnOwner: t.TurnOwner, TurnError: t.TurnError,
		WatchMandateID: t.WatchMandateID, NarratedSeq: t.NarratedSeq, Narrations: int32(t.Narrations),
		NarrationClaimedUntil: t.NarrationClaimedUntil, UpdatedAt: t.UpdatedAt, JobDigest: t.JobDigest,
	}); err != nil {
		return fmt.Errorf("storage: update thread %s: %w", tx.thread.ID, err)
	}
	tx.thread = t
	return nil
}

// CreateThread creates a thread for its first message, or finds the one an
// earlier attempt with the same client id created, and runs fn under its lock.
// The insert and fn commit together, so a thread never exists without the
// first message fn records.
func (s *Store) CreateThread(ctx context.Context, scope ThreadScope, n NewThread, fn func(*ThreadTx) error) error {
	state := n.State
	if state == "" {
		state = "drafting"
	}
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.InsertThread(ctx, sqlcgen.InsertThreadParams{
			ID: n.ID, OrgID: scope.OrgID, Mode: scope.Mode, OwnerActorID: scope.OwnerActorID,
			ClientID: n.ClientID, Title: n.Title, State: state,
		}); err != nil {
			return fmt.Errorf("storage: insert thread: %w", err)
		}
		row, err := q.LockThreadByClient(ctx, sqlcgen.LockThreadByClientParams{
			OrgID: scope.OrgID, Mode: scope.Mode, OwnerActorID: scope.OwnerActorID, ClientID: n.ClientID,
		})
		if err != nil {
			return fmt.Errorf("storage: lock new thread: %w", err)
		}
		return fn(&ThreadTx{ctx: ctx, store: s, q: q, thread: threadFromRow(row)})
	})
}

// UpdateThread runs fn with the scoped thread locked, committing whatever fn
// wrote when it returns nil. A thread outside the scope is ErrNotFound.
func (s *Store) UpdateThread(ctx context.Context, scope ThreadScope, id string, fn func(*ThreadTx) error) error {
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		row, err := q.LockThread(ctx, sqlcgen.LockThreadParams{
			ID: id, OrgID: scope.OrgID, Mode: scope.Mode, OwnerActorID: scope.OwnerActorID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock thread %s: %w", id, err)
		}
		return fn(&ThreadTx{ctx: ctx, store: s, q: q, thread: threadFromRow(row)})
	})
}

// GetThread reads a thread and its transcript from one snapshot, so the
// messages always match the revision beside them.
func (s *Store) GetThread(ctx context.Context, scope ThreadScope, id string) (Thread, []ThreadMessage, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Thread{}, nil, fmt.Errorf("storage: begin thread read: %w", err)
	}
	defer tx.Rollback(ctx)
	q := s.q.WithTx(tx)
	row, err := q.GetThread(ctx, sqlcgen.GetThreadParams{ID: id, OrgID: scope.OrgID, Mode: scope.Mode, OwnerActorID: scope.OwnerActorID})
	if errors.Is(err, pgx.ErrNoRows) {
		return Thread{}, nil, ErrNotFound
	}
	if err != nil {
		return Thread{}, nil, fmt.Errorf("storage: get thread %s: %w", id, err)
	}
	messages, err := listThreadMessages(ctx, q, id)
	if err != nil {
		return Thread{}, nil, err
	}
	return threadFromRow(row), messages, nil
}

// ListThreads returns a page of the person's threads, most recently updated
// first, after the (afterUpdated, afterID) position when one is given.
func (s *Store) ListThreads(ctx context.Context, scope ThreadScope, limit int32, afterUpdated *time.Time, afterID *string) ([]ThreadListItem, error) {
	rows, err := s.q.ListThreads(ctx, sqlcgen.ListThreadsParams{
		OrgID: scope.OrgID, Mode: scope.Mode, OwnerActorID: scope.OwnerActorID,
		AfterUpdated: afterUpdated, AfterID: afterID, PageLimit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list threads: %w", err)
	}
	out := make([]ThreadListItem, len(rows))
	for i, r := range rows {
		out[i] = ThreadListItem{ID: r.ID, Title: r.Title, State: r.State, MandateID: r.MandateID, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
	}
	return out, nil
}

// ThreadVersion reads a thread's change counter by primary key. The caller
// has already proven the thread is in its scope.
func (s *Store) ThreadVersion(ctx context.Context, id string) (int64, error) {
	v, err := s.q.ThreadVersion(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("storage: thread version: %w", err)
	}
	return v, nil
}

// InterruptThreadTurns fails every reply owner still runs, recording code as
// the reason, and reports how many it failed.
func (s *Store) InterruptThreadTurns(ctx context.Context, owner, code string) (int64, error) {
	n, err := s.q.InterruptThreadTurns(ctx, sqlcgen.InterruptThreadTurnsParams{TurnOwner: &owner, TurnError: &code})
	if err != nil {
		return 0, fmt.Errorf("storage: interrupt thread replies: %w", err)
	}
	return n, nil
}

// DueThreadNarrations lists up to limit threads with events left to narrate.
func (s *Store) DueThreadNarrations(ctx context.Context, limit int32) ([]DueNarration, error) {
	rows, err := s.q.DueThreadNarrations(ctx, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: due thread narrations: %w", err)
	}
	out := make([]DueNarration, len(rows))
	for i, r := range rows {
		out[i] = DueNarration{
			ThreadID: r.ID, Scope: ThreadScope{OrgID: r.OrgID, Mode: r.Mode, OwnerActorID: r.OwnerActorID},
			MandateID: r.MandateID, NarratedSeq: r.NarratedSeq, Head: r.Head,
		}
	}
	return out, nil
}

// ClaimThreadNarration leases a thread's narration for lease, provided it is
// still at narratedSeq and no one else holds it. It reports whether this call
// won the lease.
func (s *Store) ClaimThreadNarration(ctx context.Context, id string, narratedSeq int64, lease time.Duration) (bool, error) {
	n, err := s.q.ClaimThreadNarration(ctx, sqlcgen.ClaimThreadNarrationParams{
		ID: id, NarratedSeq: narratedSeq, LeaseSeconds: int32(lease / time.Second),
	})
	if err != nil {
		return false, fmt.Errorf("storage: claim thread narration: %w", err)
	}
	return n == 1, nil
}

func listThreadMessages(ctx context.Context, q *sqlcgen.Queries, threadID string) ([]ThreadMessage, error) {
	rows, err := q.ListThreadMessages(ctx, threadID)
	if err != nil {
		return nil, fmt.Errorf("storage: list thread messages: %w", err)
	}
	out := make([]ThreadMessage, len(rows))
	for i, r := range rows {
		out[i] = threadMessageFromRow(r)
	}
	return out, nil
}

func threadMessageFromRow(r sqlcgen.ThreadMessage) ThreadMessage {
	return ThreadMessage{
		Seq: int(r.Seq), ID: r.ID, Role: r.Role, Kind: r.Kind, Body: r.Body,
		ReplyTo: r.ReplyTo, CreatedAt: r.CreatedAt.UTC(),
	}
}

func threadFromRow(r sqlcgen.Thread) Thread {
	return Thread{
		ID: r.ID, OrgID: r.OrgID, Mode: r.Mode, OwnerActorID: r.OwnerActorID, ClientID: r.ClientID,
		Title: r.Title, State: r.State, Revision: int(r.Revision), Version: r.Version,
		Draft: r.Draft, Summary: r.Summary,
		MandateID: r.MandateID, MandateIDs: r.MandateIds, Launch: r.Launch,
		TurnID: r.TurnID, TurnClientID: r.TurnClientID, TurnStartedAt: r.TurnStartedAt,
		TurnOwner: r.TurnOwner, TurnError: r.TurnError,
		WatchMandateID: r.WatchMandateID, NarratedSeq: r.NarratedSeq, Narrations: int(r.Narrations),
		NarrationClaimedUntil: r.NarrationClaimedUntil, JobDigest: r.JobDigest, CreatedAt: r.CreatedAt.UTC(), UpdatedAt: r.UpdatedAt.UTC(),
	}
}
