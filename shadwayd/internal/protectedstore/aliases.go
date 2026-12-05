package protectedstore

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// AliasRef is one task-scoped alias binding: the model-facing handle and the
// masked, model-safe metadata a prompt may show for it. ValueID is the immutable
// version the alias resolves to; it is a reference, safe to persist in task state,
// but it is a runtime detail the model never sees. The inventory the compiler
// renders is built from these, and it deliberately carries no projected value: the
// model learns a value is on file, its kind, and when it was verified, nothing more.
type AliasRef struct {
	Alias      string
	SlotKey    string
	ValueID    string
	Kind       protecteddata.Kind
	Exposure   protecteddata.Exposure
	HasDisplay bool
	VerifiedAt time.Time
	ExpiresAt  time.Time
}

// SubjectsForActor returns every subject in an org that an actor may act on. The
// runtime resolves a task's principal to their subjects this way before minting a
// protected inventory; the broker's per-disclosure membership check is the
// authoritative gate, so this is a discovery query, not an authorization one.
func (s *Store) SubjectsForActor(ctx context.Context, orgID, actorID string) ([]Subject, error) {
	rows, err := s.pool.Query(ctx, `
		select s.id, s.org_id, s.kind, s.display_name
		from protected.subjects s
		join protected.subject_memberships m on m.subject_id = s.id
		where s.org_id = $1 and m.actor_id = $2
		order by s.created_at`,
		orgID, actorID,
	)
	if err != nil {
		return nil, fmt.Errorf("protectedstore: subjects for actor: %w", err)
	}
	defer rows.Close()

	var out []Subject
	for rows.Next() {
		var subj Subject
		if err := rows.Scan(&subj.ID, &subj.OrgID, &subj.Kind, &subj.DisplayName); err != nil {
			return nil, fmt.Errorf("protectedstore: scan subject: %w", err)
		}
		out = append(out, subj)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("protectedstore: iterate subjects: %w", err)
	}
	return out, nil
}

// ResolvePersonalSubject returns the stable organization-owned person subject
// and ensures the current actor owns it. On upgrade it adopts only an unshared
// person subject already owned by this actor; household/business or shared
// subjects are never selected implicitly. The mapping keeps key rotation from
// stranding protected values while access events still name the actual key actor.
func (s *Store) ResolvePersonalSubject(ctx context.Context, orgID, actorID string) (Subject, error) {
	var subject Subject
	err := s.tx(ctx, func(tx pgx.Tx) error {
		// Serialize first-use resolution within an organization. Without this lock,
		// two new API keys could each create a candidate before one wins the mapping.
		if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended($1, 0))`, orgID); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `
			select s.id, s.org_id, s.kind, s.display_name
			from protected.principal_subjects p
			join protected.subjects s on s.id = p.subject_id
			where p.org_id = $1`, orgID).Scan(&subject.ID, &subject.OrgID, &subject.Kind, &subject.DisplayName)
		if errors.Is(err, pgx.ErrNoRows) {
			var candidate string
			err = tx.QueryRow(ctx, `
				select s.id from protected.subjects s
				join protected.subject_memberships mine on mine.subject_id = s.id
				where s.org_id = $1 and s.kind = 'person' and mine.actor_id = $2 and mine.role = 'owner'
				  and (select count(*) from protected.subject_memberships all_members where all_members.subject_id = s.id) = 1
				order by s.created_at, s.id limit 1`, orgID, actorID).Scan(&candidate)
			if errors.Is(err, pgx.ErrNoRows) {
				candidate = ids.New("psub")
				_, err = tx.Exec(ctx, `insert into protected.subjects (id, org_id, kind, display_name, created_at, updated_at)
					values ($1, $2, 'person', '', $3, $3)`, candidate, orgID, s.now())
			}
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `insert into protected.principal_subjects (org_id, subject_id, created_at)
				values ($1, $2, $3) on conflict (org_id) do nothing`, orgID, candidate, s.now())
			if err != nil {
				return err
			}
			err = tx.QueryRow(ctx, `select s.id, s.org_id, s.kind, s.display_name
				from protected.principal_subjects p join protected.subjects s on s.id = p.subject_id
				where p.org_id = $1`, orgID).Scan(&subject.ID, &subject.OrgID, &subject.Kind, &subject.DisplayName)
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `insert into protected.subject_memberships (id, subject_id, actor_id, role, created_at)
			values ($1, $2, $3, 'owner', $4)
			on conflict (subject_id, actor_id) do update set role = 'owner'`, ids.New("psm"), subject.ID, actorID, s.now())
		return err
	})
	if err != nil {
		return Subject{}, fmt.Errorf("protectedstore: resolve personal subject: %w", err)
	}
	return subject, nil
}

// MintAliases ensures a stable, task-scoped alias for every current value the
// given subjects hold in this mode, and returns the full inventory. It is
// idempotent and stable: a slot that already has an alias for this task keeps it,
// so the handle the model saw on an earlier wake resolves to the same value on a
// replay or a later wake even after a supersede. Only slots without an alias yet
// get one minted, against whatever version is current now.
//
// The returned refs are masked and model-safe; ValueID is included for the
// disclosure path to resolve later but must never be rendered to the model.
func (s *Store) MintAliases(ctx context.Context, orgID, mode, taskID string, subjectIDs []string) ([]AliasRef, error) {
	if len(subjectIDs) == 0 {
		return nil, nil
	}

	// The current, live value under each of the subjects' slots in this mode. A
	// crypto-erased value is skipped: there is nothing to disclose, so the model
	// should not be told it is on file. Ordered by key for deterministic alias
	// assignment across a replay.
	rows, err := s.pool.Query(ctx, `
		select v.slot_id, s.key, v.id, v.kind, v.exposure,
		       v.display_ciphertext is not null, v.verified_at, v.expires_at
		from protected.slots s
		join protected.values v on v.id = s.current_value_id
		where s.subject_id = any($1) and s.mode = $2 and v.mode = $2 and v.deleted_at is null
		  and (v.expires_at is null or v.expires_at > now())
		order by s.key, v.slot_id`,
		subjectIDs, mode,
	)
	if err != nil {
		return nil, fmt.Errorf("protectedstore: load inventory: %w", err)
	}
	defer rows.Close()

	type slotRow struct {
		slotID, key, valueID string
		kind                 protecteddata.Kind
		exposure             protecteddata.Exposure
		hasDisplay           bool
		verifiedAt           *time.Time
		expiresAt            *time.Time
	}
	var slots []slotRow
	for rows.Next() {
		var (
			r              slotRow
			kind, exposure string
		)
		if err := rows.Scan(&r.slotID, &r.key, &r.valueID, &kind, &exposure,
			&r.hasDisplay, &r.verifiedAt, &r.expiresAt); err != nil {
			return nil, fmt.Errorf("protectedstore: scan inventory: %w", err)
		}
		r.kind, r.exposure = protecteddata.Kind(kind), protecteddata.Exposure(exposure)
		slots = append(slots, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("protectedstore: iterate inventory: %w", err)
	}
	if len(slots) == 0 {
		return nil, nil
	}

	// Assign aliases inside one transaction so a concurrent wake of the same task
	// cannot mint a second, conflicting handle for the same slot. Existing bindings
	// are loaded first and preserved, both the handle and the value it was pinned
	// to: the inventory must show exactly what the alias resolves to, which after a
	// supersede is the pinned version, not the slot's newer current one.
	assigned := make(map[string]aliasBinding, len(slots)) // slot_id -> binding
	err = s.tx(ctx, func(tx pgx.Tx) error {
		existing, used, err := loadTaskAliases(ctx, tx, taskID)
		if err != nil {
			return err
		}
		for i, sl := range slots {
			if b, ok := existing[sl.slotID]; ok {
				assigned[sl.slotID] = b
				continue
			}
			alias := uniqueAlias(deriveAlias(sl.key), used)
			used[alias] = struct{}{}
			if _, err := tx.Exec(ctx, `
				insert into protected.aliases (
					id, org_id, mode, task_id, subject_id, slot_id, value_id, alias, created_at)
				select $1, $2, $3, $4, v.subject_id, $5, $6, $7, $8
				from protected.values v where v.id = $6
				on conflict (task_id, slot_id) do nothing`,
				ids.Derived("palia", taskID, i), orgID, mode, taskID,
				sl.slotID, sl.valueID, alias, s.now(),
			); err != nil {
				return fmt.Errorf("protectedstore: mint alias: %w", err)
			}
			assigned[sl.slotID] = aliasBinding{alias: alias, valueID: sl.valueID}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	out := make([]AliasRef, 0, len(slots))
	for _, sl := range slots {
		b := assigned[sl.slotID]
		ref := AliasRef{
			Alias:      b.alias,
			SlotKey:    sl.key,
			ValueID:    b.valueID,
			Kind:       sl.kind,
			Exposure:   sl.exposure,
			HasDisplay: sl.hasDisplay,
			VerifiedAt: derefTime(sl.verifiedAt),
			ExpiresAt:  derefTime(sl.expiresAt),
		}
		// A preserved binding may point at a version older than the slot's current
		// one; read that version's metadata so the inventory matches what resolves.
		if b.valueID != sl.valueID {
			m, err := s.Meta(ctx, b.valueID)
			if err != nil {
				return nil, err
			}
			ref.Kind, ref.Exposure, ref.HasDisplay = m.Kind, m.Exposure, m.HasDisplay
			ref.VerifiedAt, ref.ExpiresAt = m.VerifiedAt, m.ExpiresAt
		}
		out = append(out, ref)
	}
	return out, nil
}

// ResolveAlias maps a task-scoped alias back to its pinned value's metadata. The
// disclosure path calls it to turn the model's handle into the value id it builds
// an intent from. An unknown alias is an error, not an empty result: the model
// naming a handle that was never minted for its task is a policy violation, not a
// miss.
func (s *Store) ResolveAlias(ctx context.Context, taskID, alias string) (ValueMeta, error) {
	var valueID string
	err := s.pool.QueryRow(ctx,
		`select value_id from protected.aliases where task_id = $1 and alias = $2`,
		taskID, alias,
	).Scan(&valueID)
	if err != nil {
		return ValueMeta{}, fmt.Errorf("protectedstore: resolve alias %q: %w", alias, err)
	}
	return s.Meta(ctx, valueID)
}

// aliasBinding is a preserved alias for a slot: the handle and the exact value
// version it was pinned to when first minted.
type aliasBinding struct{ alias, valueID string }

// loadTaskAliases reads the aliases already minted for a task: the slot ->
// (handle, pinned value) map to preserve, and the set of handles already in use so
// a new mint never collides with one.
func loadTaskAliases(ctx context.Context, tx pgx.Tx, taskID string) (map[string]aliasBinding, map[string]struct{}, error) {
	rows, err := tx.Query(ctx,
		`select slot_id, alias, value_id from protected.aliases where task_id = $1`, taskID)
	if err != nil {
		return nil, nil, fmt.Errorf("protectedstore: load task aliases: %w", err)
	}
	defer rows.Close()

	bySlot := map[string]aliasBinding{}
	used := map[string]struct{}{}
	for rows.Next() {
		var slotID, alias, valueID string
		if err := rows.Scan(&slotID, &alias, &valueID); err != nil {
			return nil, nil, fmt.Errorf("protectedstore: scan task alias: %w", err)
		}
		bySlot[slotID] = aliasBinding{alias: alias, valueID: valueID}
		used[alias] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("protectedstore: iterate task aliases: %w", err)
	}
	return bySlot, used, nil
}

// deriveAlias turns a dotted slot key into a model-friendly handle: the last two
// segments joined by an underscore, which reads naturally ("aetna.member_id" ->
// "aetna_member_id") without leaking the whole taxonomy. The result is normalized
// to protecteddata.aliasPattern; uniqueAlias resolves any collision.
func deriveAlias(slotKey string) string {
	segments := strings.Split(slotKey, ".")
	if n := len(segments); n > 2 {
		segments = segments[n-2:]
	}
	alias := strings.Join(segments, "_")
	// The alias must start with a letter and hold only lower-case word characters.
	// Slot keys already satisfy the character class, but a leading digit or an
	// over-long key would not, so fix both.
	alias = strings.Trim(alias, "_")
	if alias == "" || alias[0] < 'a' || alias[0] > 'z' {
		alias = "v_" + alias
	}
	if len(alias) > 64 {
		alias = alias[:64]
	}
	return alias
}

// uniqueAlias returns candidate if it is free, or the first "candidate_2",
// "candidate_3", ... that is. The suffix stays within the 64-byte alias limit by
// trimming the base when needed.
func uniqueAlias(candidate string, used map[string]struct{}) string {
	if _, taken := used[candidate]; !taken {
		return candidate
	}
	for n := 2; ; n++ {
		suffix := "_" + strconv.Itoa(n)
		base := candidate
		if len(base)+len(suffix) > 64 {
			base = base[:64-len(suffix)]
		}
		next := base + suffix
		if _, taken := used[next]; !taken {
			return next
		}
	}
}
