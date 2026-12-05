package protectedstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// Store is the isolated repository for protected data. It owns its own pgx pool,
// which connects as the protected role (shadwayd_protected) against schema
// `protected`. Nothing outside this package holds this pool, and the application
// role the rest of the service uses cannot reach the schema at all, so ciphertext
// has exactly one door: the methods on this type.
//
// The one method that returns plaintext, openValue, is unexported. Only the
// broker in this package (P4) may call it; a value never leaves the package as
// cleartext through any exported method.
type Store struct {
	pool *pgxpool.Pool
	kp   KeyProvider
	now  func() time.Time
}

// CryptoEraseExpired destroys wrapped data keys for expired values and blobs.
// Ciphertext may remain for audit/retention, but without its DEK it is
// permanently unreadable. The operation is idempotent and bounded per sweep.
func (s *Store) CryptoEraseExpired(ctx context.Context, at time.Time, limit int) (int64, error) {
	if limit <= 0 {
		limit = 1000
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("protectedstore: begin expiry sweep: %w", err)
	}
	defer tx.Rollback(ctx)
	var total int64
	for _, table := range []string{"protected.values", "protected.blobs"} {
		command, err := tx.Exec(ctx, `with expired as (
			select id from `+table+`
			where expires_at is not null and expires_at <= $1 and wrapped_dek is not null
			order by expires_at limit $2 for update skip locked
		)
		update `+table+` item
		set wrapped_dek = null, deleted_at = coalesce(deleted_at, $1)
		from expired where item.id = expired.id`, at, limit)
		if err != nil {
			return total, fmt.Errorf("protectedstore: erase expired data: %w", err)
		}
		total += command.RowsAffected()
	}
	if err := tx.Commit(ctx); err != nil {
		return total, fmt.Errorf("protectedstore: commit expiry sweep: %w", err)
	}
	return total, nil
}

// Subject is a person, household, or business a set of protected values belongs
// to. Its display name labels the folder, not its contents, so it is plaintext.
type Subject struct {
	ID          string
	OrgID       string
	Kind        string
	DisplayName string
}

// ValueMeta is the operational metadata of one value version. It never carries
// the value or a projection of it: it is what the broker and the audit surfaces
// may see without decrypting. Zero-value timestamps mean the column is null.
type ValueMeta struct {
	ID           string
	OrgID        string
	Mode         string
	SubjectID    string
	SlotID       string
	SlotKey      string
	Version      int
	Kind         protecteddata.Kind
	Class        protecteddata.DataClass
	Exposure     protecteddata.Exposure
	HasDisplay   bool
	VerifiedAt   time.Time
	ExpiresAt    time.Time
	SupersededBy string
	DeletedAt    time.Time
	CreatedAt    time.Time
}

// SlotMeta names a slot and its current value's metadata, for rendering a
// subject's inventory. It is the masked, model-safe view of what is on file.
type SlotMeta struct {
	SlotID  string
	Key     string
	Current ValueMeta
}

// PutValueParams is a request to store a new value version under a subject's
// slot. Plaintext is the value; Display is the optional masked or derived form a
// person may be shown (last4, issuer), sealed under the same data key with its
// own AAD. The caller owns both byte slices; PutValue does not retain them.
type PutValueParams struct {
	OrgID     string
	Mode      string
	SubjectID string
	SlotKey   protecteddata.SlotKey
	Kind      protecteddata.Kind
	Plaintext []byte
	Display   []byte
	// ActorID attributes the access event. Empty is allowed for a system write.
	ActorID    string
	VerifiedAt time.Time
	ExpiresAt  time.Time
}

// MaxPoolConns is the protected pool's fixed size. Protected values are
// captured and disclosed a few at a time; a small fixed pool keeps this plane
// from crowding the app's connection budget. config.ProtectedPoolConns counts
// it toward each process's budget and a test holds the two equal.
const MaxPoolConns = 4

// NewStore opens the protected pool and returns a ready Store. dsn must name the
// protected role; kp wraps and unwraps the per-value data keys; now stamps rows
// and events. The pool is pinged so a bad DSN or an unreachable database fails
// here, at boot, not on the first disclosure.
func NewStore(ctx context.Context, dsn string, kp KeyProvider, now func() time.Time) (*Store, error) {
	if kp == nil {
		return nil, errors.New("protectedstore: key provider is required")
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("protectedstore: parse database URL: %w", err)
	}
	pc.MaxConns = MaxPoolConns
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("protectedstore: open pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("protectedstore: ping: %w", err)
	}
	return &Store{pool: pool, kp: kp, now: now}, nil
}

// Close releases the pool. Call once, at shutdown.
func (s *Store) Close() { s.pool.Close() }

// Ping verifies the protected database is reachable.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.pool.Ping(ctx); err != nil {
		return fmt.Errorf("protectedstore: ping: %w", err)
	}
	return nil
}

// CreateSubject inserts a subject and returns it. kind is person, household, or
// business; the database rejects anything else.
func (s *Store) CreateSubject(ctx context.Context, orgID, kind, displayName string) (Subject, error) {
	subj := Subject{ID: ids.New("psub"), OrgID: orgID, Kind: kind, DisplayName: displayName}
	if _, err := s.pool.Exec(ctx, `
		insert into protected.subjects (id, org_id, kind, display_name, created_at, updated_at)
		values ($1, $2, $3, $4, $5, $5)`,
		subj.ID, subj.OrgID, subj.Kind, subj.DisplayName, s.now(),
	); err != nil {
		return Subject{}, fmt.Errorf("protectedstore: create subject: %w", err)
	}
	return subj, nil
}

// AddMembership records that an actor may act on a subject's values in a role
// (owner, member, viewer). The broker reads this to derive an actor's authority
// before any disclosure. It is idempotent on (subject, actor): a repeat updates
// the role rather than failing.
func (s *Store) AddMembership(ctx context.Context, subjectID, actorID, role string) error {
	if _, err := s.pool.Exec(ctx, `
		insert into protected.subject_memberships (id, subject_id, actor_id, role, created_at)
		values ($1, $2, $3, $4, $5)
		on conflict (subject_id, actor_id) do update set role = excluded.role`,
		ids.New("psm"), subjectID, actorID, role, s.now(),
	); err != nil {
		return fmt.Errorf("protectedstore: add membership: %w", err)
	}
	return nil
}

// PutValue stores a new immutable version of a slot's value and repoints the slot
// at it. Every put is a new version: the first creates the slot at version 1, and
// each later put supersedes the previous version (stamps its superseded_by) so no
// value is ever overwritten in place. The value and its optional display form are
// sealed under one fresh data key. class and exposure come from the kind's
// default policy, so a caller cannot store a value under a looser posture than
// its kind allows.
func (s *Store) PutValue(ctx context.Context, p PutValueParams) (ValueMeta, error) {
	if len(p.Plaintext) == 0 {
		return ValueMeta{}, errors.New("protectedstore: value plaintext is empty")
	}
	policy := protecteddata.DefaultPolicy(p.Kind)
	valueID := ids.New("prv")

	aad := ValueAAD{Org: p.OrgID, Mode: p.Mode, SubjectID: p.SubjectID, ValueID: valueID, Kind: p.Kind}
	valueCT, displayCT, wrapped, err := s.seal(ctx, p.Mode, aad, p.Plaintext, p.Display)
	if err != nil {
		return ValueMeta{}, err
	}

	var meta ValueMeta
	err = s.tx(ctx, func(tx pgx.Tx) error {
		now := s.now()
		var slotID string
		var prevCurrent *string
		if err := tx.QueryRow(ctx, `
			insert into protected.slots (id, subject_id, mode, key, created_at, updated_at)
			values ($1, $2, $3, $4, $5, $5)
			on conflict (subject_id, mode, key) do update set updated_at = $5
			returning id, current_value_id`,
			ids.New("pslt"), p.SubjectID, p.Mode, p.SlotKey.String(), now,
		).Scan(&slotID, &prevCurrent); err != nil {
			return fmt.Errorf("upsert slot: %w", err)
		}

		var version int
		if err := tx.QueryRow(ctx,
			`select coalesce(max(version), 0) + 1 from protected.values where slot_id = $1`,
			slotID,
		).Scan(&version); err != nil {
			return fmt.Errorf("next version: %w", err)
		}

		if _, err := tx.Exec(ctx, `
			insert into protected.values (
				id, org_id, mode, subject_id, slot_id, version, kind, class, exposure,
				ciphertext, display_ciphertext, key_provider, kek_id, kek_version, wrapped_dek,
				verified_at, expires_at, created_at)
			values ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)`,
			valueID, p.OrgID, p.Mode, p.SubjectID, slotID, version,
			string(p.Kind), string(policy.Class), string(policy.Exposure),
			valueCT, displayCT, wrapped.Provider, wrapped.KEKID, wrapped.KEKVersion, wrapped.Wrapped,
			nullTime(p.VerifiedAt), nullTime(p.ExpiresAt), now,
		); err != nil {
			return fmt.Errorf("insert value: %w", err)
		}

		event := "created"
		if prevCurrent != nil {
			if _, err := tx.Exec(ctx,
				`update protected.values set superseded_by = $1 where id = $2`,
				valueID, *prevCurrent,
			); err != nil {
				return fmt.Errorf("supersede previous: %w", err)
			}
			event = "superseded"
		}
		if _, err := tx.Exec(ctx,
			`update protected.slots set current_value_id = $1, updated_at = $2 where id = $3`,
			valueID, now, slotID,
		); err != nil {
			return fmt.Errorf("repoint slot: %w", err)
		}
		if err := recordEvent(ctx, tx, p.OrgID, p.Mode, p.SubjectID, valueID, event, p.ActorID); err != nil {
			return err
		}

		meta = ValueMeta{
			ID: valueID, OrgID: p.OrgID, Mode: p.Mode, SubjectID: p.SubjectID,
			SlotID: slotID, SlotKey: p.SlotKey.String(), Version: version,
			Kind: p.Kind, Class: policy.Class, Exposure: policy.Exposure,
			HasDisplay: displayCT != nil, VerifiedAt: p.VerifiedAt, ExpiresAt: p.ExpiresAt,
			CreatedAt: now,
		}
		return nil
	})
	if err != nil {
		return ValueMeta{}, err
	}
	return meta, nil
}

// Meta returns one value's operational metadata by id. It never decrypts.
func (s *Store) Meta(ctx context.Context, valueID string) (ValueMeta, error) {
	m, err := scanMeta(s.pool.QueryRow(ctx, selectMetaByID, valueID))
	if err != nil {
		return ValueMeta{}, fmt.Errorf("protectedstore: value meta: %w", err)
	}
	return m, nil
}

// ListInventory returns one page of the given subjects' slots, each with its
// current value's metadata, newest first over a stable (created_at, id) keyset.
// It is the source for the protected inventory: masked, model-safe, no ciphertext.
// subjectIDs is the caller's own subjects; limit bounds the page.
func (s *Store) ListInventory(
	ctx context.Context,
	mode string,
	subjectIDs []string,
	afterCreated *time.Time,
	afterID *string,
	limit int32,
) ([]SlotMeta, error) {
	rows, err := s.pool.Query(ctx, `
		select s.id, s.key,
		       v.id, v.org_id, v.mode, v.subject_id, v.slot_id, v.version,
		       v.kind, v.class, v.exposure, v.display_ciphertext is not null,
		       v.verified_at, v.expires_at, v.superseded_by, v.deleted_at, v.created_at
		from protected.slots s
		join protected.values v on v.id = s.current_value_id
		where s.subject_id = any($1) and s.mode = $2 and v.mode = $2
		  and v.deleted_at is null
		  and (v.expires_at is null or v.expires_at > now())
		  and ($3::timestamptz is null or (v.created_at, v.id) < ($3, $4))
		order by v.created_at desc, v.id desc
		limit $5`,
		subjectIDs, mode, afterCreated, afterID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("protectedstore: list inventory: %w", err)
	}
	defer rows.Close()

	var out []SlotMeta
	for rows.Next() {
		var sm SlotMeta
		m, err := scanSlotRow(rows, &sm)
		if err != nil {
			return nil, fmt.Errorf("protectedstore: scan slot: %w", err)
		}
		sm.Current = m
		out = append(out, sm)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("protectedstore: iterate slots: %w", err)
	}
	return out, nil
}

// DeleteValue crypto-erases a value: it nulls the wrapped data key and stamps
// deleted_at, so the ciphertext can never be opened again even though the row and
// its audit links survive until the retention sweeper removes them. It is
// idempotent: deleting an already-erased value records nothing and returns nil.
func (s *Store) DeleteValue(ctx context.Context, orgID, mode, valueID, actorID string) error {
	return s.tx(ctx, func(tx pgx.Tx) error {
		// Erase only a value that is still live. A returned row means this call
		// did the erasing and must record it; no row means the value was already
		// erased or never existed, which the existence check below tells apart.
		var subjectID string
		err := tx.QueryRow(ctx, `
			update protected.values v
			set wrapped_dek = null, deleted_at = $2
			from protected.subject_memberships m
			where v.id = $1 and v.deleted_at is null
			  and v.org_id = $3 and v.mode = $4
			  and m.subject_id = v.subject_id and m.actor_id = $5 and m.role = 'owner'
			returning v.subject_id`,
			valueID, s.now(), orgID, mode, actorID,
		).Scan(&subjectID)
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			if e := tx.QueryRow(ctx, `
				select exists(
				  select 1 from protected.values v
				  join protected.subject_memberships m on m.subject_id = v.subject_id
				  where v.id = $1 and v.org_id = $2 and v.mode = $3
				    and m.actor_id = $4 and m.role = 'owner'
				)`, valueID, orgID, mode, actorID,
			).Scan(&exists); e != nil {
				return fmt.Errorf("protectedstore: delete value: %w", e)
			}
			if !exists {
				return fmt.Errorf("protectedstore: delete value %s: not found", valueID)
			}
			return nil // already erased: idempotent
		}
		if err != nil {
			return fmt.Errorf("protectedstore: delete value: %w", err)
		}
		return recordEvent(ctx, tx, orgID, mode, subjectID, valueID, "deleted", actorID)
	})
}

// openValue recovers a value's plaintext. It is the only path from ciphertext to
// cleartext and is unexported on purpose: only the broker (P4), inside this
// package, may call it. It rebuilds the value's AAD from the stored identity
// columns, unwraps the data key, and opens the ciphertext. A crypto-erased value
// (null wrapped_dek) cannot be opened.
func (s *Store) openValue(ctx context.Context, valueID string) ([]byte, error) {
	var (
		aad        ValueAAD
		wrapped    WrappedDEK
		ciphertext []byte
	)
	err := s.pool.QueryRow(ctx, `
		select org_id, mode, subject_id, id, kind,
		       ciphertext, key_provider, kek_id, kek_version, wrapped_dek
		from protected.values where id = $1`,
		valueID,
	).Scan(&aad.Org, &aad.Mode, &aad.SubjectID, &aad.ValueID, &aad.Kind,
		&ciphertext, &wrapped.Provider, &wrapped.KEKID, &wrapped.KEKVersion, &wrapped.Wrapped)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("protectedstore: open value %s: not found", valueID)
	}
	if err != nil {
		return nil, fmt.Errorf("protectedstore: load value: %w", err)
	}
	if wrapped.Wrapped == nil {
		return nil, fmt.Errorf("protectedstore: open value %s: crypto-erased", valueID)
	}
	return OpenValue(ctx, s.kp, aad, SealedValue{Ciphertext: ciphertext, DEK: wrapped})
}

// seal encrypts the value and, when present, its display form under one fresh
// data key that kp wraps. The display form is bound to a distinct AAD (the value
// id with a ":display" suffix) so it can never be substituted for the value
// ciphertext, while sharing the value's single wrapped key column.
func (s *Store) seal(ctx context.Context, mode string, aad ValueAAD, plaintext, display []byte) (valueCT, displayCT []byte, w WrappedDEK, err error) {
	dek, err := newDEK()
	if err != nil {
		return nil, nil, WrappedDEK{}, err
	}
	defer zero(dek)

	valueCT, err = gcmSeal(dek, aad.encode(), plaintext)
	if err != nil {
		return nil, nil, WrappedDEK{}, err
	}
	if len(display) > 0 {
		displayAAD := aad
		displayAAD.ValueID = aad.ValueID + ":display"
		displayCT, err = gcmSeal(dek, displayAAD.encode(), display)
		if err != nil {
			return nil, nil, WrappedDEK{}, err
		}
	}
	w, err = s.kp.Wrap(ctx, mode, dek)
	if err != nil {
		return nil, nil, WrappedDEK{}, err
	}
	return valueCT, displayCT, w, nil
}

// tx runs fn in one transaction, committing on success and rolling back on any
// error or panic (the deferred Rollback is a no-op after a successful commit).
func (s *Store) tx(ctx context.Context, fn func(pgx.Tx) error) error {
	t, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("protectedstore: begin tx: %w", err)
	}
	defer t.Rollback(ctx)
	if err := fn(t); err != nil {
		return err
	}
	if err := t.Commit(ctx); err != nil {
		return fmt.Errorf("protectedstore: commit tx: %w", err)
	}
	return nil
}

// selectMetaByID reads one value's operational columns. It deliberately selects
// no ciphertext.
const selectMetaByID = `
	select v.id, v.org_id, v.mode, v.subject_id, v.slot_id, s.key, v.version,
	       v.kind, v.class, v.exposure, v.display_ciphertext is not null,
	       v.verified_at, v.expires_at, v.superseded_by, v.deleted_at, v.created_at
	from protected.values v
	join protected.slots s on s.id = v.slot_id
	where v.id = $1`

// selectMetaByIDScoped is selectMetaByID confined to one tenant. The public
// retrieve-by-id uses it so a value from another org or mode is indistinguishable
// from one that does not exist: the query simply returns no row, and the caller
// never learns the id was real.
const selectMetaByIDScoped = selectMetaByID + `
	  and v.org_id = $2 and v.mode = $3
	  and v.deleted_at is null
	  and (v.expires_at is null or v.expires_at > now())
	  and exists (
	    select 1 from protected.subject_memberships m
	    where m.subject_id = v.subject_id and m.actor_id = $4
	  )`

// MetaScoped reads one value's masked metadata within a tenant. On no match it
// returns pgx.ErrNoRows, which the service maps to a plain not-found so existence
// never leaks across tenants.
func (s *Store) MetaScoped(ctx context.Context, orgID, mode, valueID, actorID string) (ValueMeta, error) {
	m, err := scanMeta(s.pool.QueryRow(ctx, selectMetaByIDScoped, valueID, orgID, mode, actorID))
	if err != nil {
		return ValueMeta{}, err
	}
	return m, nil
}

// scanMeta reads a ValueMeta from a row shaped like selectMetaByID.
func scanMeta(row pgx.Row) (ValueMeta, error) {
	var (
		m            ValueMeta
		kind         string
		class        string
		exposure     string
		verifiedAt   *time.Time
		expiresAt    *time.Time
		supersededBy *string
		deletedAt    *time.Time
	)
	if err := row.Scan(&m.ID, &m.OrgID, &m.Mode, &m.SubjectID, &m.SlotID, &m.SlotKey, &m.Version,
		&kind, &class, &exposure, &m.HasDisplay,
		&verifiedAt, &expiresAt, &supersededBy, &deletedAt, &m.CreatedAt); err != nil {
		return ValueMeta{}, err
	}
	m.Kind, m.Class, m.Exposure = protecteddata.Kind(kind), protecteddata.DataClass(class), protecteddata.Exposure(exposure)
	m.VerifiedAt, m.ExpiresAt, m.DeletedAt = derefTime(verifiedAt), derefTime(expiresAt), derefTime(deletedAt)
	m.SupersededBy = derefStr(supersededBy)
	return m, nil
}

// scanSlotRow reads a joined slot+current-value row from ListSlots. It fills the
// SlotMeta's identity and returns the value's metadata.
func scanSlotRow(row pgx.Row, sm *SlotMeta) (ValueMeta, error) {
	var (
		m            ValueMeta
		kind         string
		class        string
		exposure     string
		verifiedAt   *time.Time
		expiresAt    *time.Time
		supersededBy *string
		deletedAt    *time.Time
	)
	if err := row.Scan(&sm.SlotID, &sm.Key,
		&m.ID, &m.OrgID, &m.Mode, &m.SubjectID, &m.SlotID, &m.Version,
		&kind, &class, &exposure, &m.HasDisplay,
		&verifiedAt, &expiresAt, &supersededBy, &deletedAt, &m.CreatedAt); err != nil {
		return ValueMeta{}, err
	}
	m.SlotKey = sm.Key
	m.Kind, m.Class, m.Exposure = protecteddata.Kind(kind), protecteddata.DataClass(class), protecteddata.Exposure(exposure)
	m.VerifiedAt, m.ExpiresAt, m.DeletedAt = derefTime(verifiedAt), derefTime(expiresAt), derefTime(deletedAt)
	m.SupersededBy = derefStr(supersededBy)
	return m, nil
}

// recordEvent appends one access event in the caller's transaction, so the audit
// entry commits with the row change it describes.
func recordEvent(ctx context.Context, tx pgx.Tx, orgID, mode, subjectID, valueID, event, actorID string) error {
	if _, err := tx.Exec(ctx, `
		insert into protected.access_events (org_id, mode, subject_id, value_id, event, actor_id, created_at)
		values ($1, $2, $3, $4, $5, $6, now())`,
		orgID, mode, subjectID, valueID, event, actorID,
	); err != nil {
		return fmt.Errorf("record access event: %w", err)
	}
	return nil
}

// nullTime maps the zero time to a nil pointer so an unset optional stores as
// SQL NULL rather than the zero instant.
func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func derefTime(p *time.Time) time.Time {
	if p == nil {
		return time.Time{}
	}
	return *p
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
