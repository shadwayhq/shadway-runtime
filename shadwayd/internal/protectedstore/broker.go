package protectedstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// Broker is the only path from a protected value's ciphertext to a sink. It sits
// on the isolated Store (same package, so it may call the unexported openValue)
// and turns a DisclosureIntent into a governed, idempotent, fully audited
// disclosure. Nothing else materializes a protected value.
//
// The two phases are deliberately separate. Authorize is a pure policy decision
// recorded as an immutable authorization; it holds no plaintext. Materialize
// executes an authorized decision as a small crash-safe state machine and is the
// only method that returns a Plaintext. Splitting them lets an approval sit for
// hours between the two without holding anything open.
type Broker struct {
	store *Store
	guard *Guard
}

// NewBroker returns a broker over store. It shares the store's isolated pool, key
// provider, and clock; it opens nothing of its own. guard receives a fingerprint
// of every full value materialized here, so the leak boundary can recognize that
// value if it later escapes into a durable surface or a model request. A nil
// guard disables that backstop; the structural guarantee stands regardless.
func NewBroker(store *Store, guard *Guard) *Broker { return &Broker{store: store, guard: guard} }

// Outcome is the routing result of Authorize: what the caller must do next.
type Outcome int

const (
	// OutcomeDenied: policy refused the disclosure. A denied authorization was
	// recorded. The caller must not proceed.
	OutcomeDenied Outcome = iota + 1
	// OutcomeNeedsApproval: no standing consent covers this intent, or the
	// matching rule asks to confirm each use. No authorization exists yet; the
	// caller pauses through the approval path and then calls ApproveDisclosure or
	// DenyDisclosure with the result.
	OutcomeNeedsApproval
	// OutcomeAuthorized: a live consent rule allowed the disclosure. An authorized
	// authorization was recorded and is returned in the Decision.
	OutcomeAuthorized
)

// Decision is the result of Authorize. Authorization is set only when the outcome
// is final (authorized or denied) and a row was persisted; for
// OutcomeNeedsApproval it is the zero value, because the decision is not yet made.
type Decision struct {
	Outcome Outcome
	Reason  string
	// Destination is the canonical destination for authorized and pending
	// decisions. It is safe routing metadata, never protected plaintext.
	Destination   string
	Authorization protecteddata.Authorization
}

// valueScope is the operational facts about a value the broker needs to decide a
// disclosure, read once without decrypting.
type valueScope struct {
	orgID     string
	mode      string
	subjectID string
	slotID    string
	kind      protecteddata.Kind
	live      bool // wrapped_dek is present, i.e. not crypto-erased
	deleted   bool
	expiresAt *time.Time
}

// Authorize decides one intent for one actor and, when the decision is final,
// records it. actorID is the principal the caller derived from the parent
// operation's mandate; the broker verifies it has membership over the value's
// subject rather than trusting the intent's scope. The intent's Destination is
// canonicalized here (the model proposes it; only the broker sets the verified
// form), so a matched consent rule and any later reader set rest on the broker's
// address, not the model's.
func (b *Broker) Authorize(ctx context.Context, intent protecteddata.DisclosureIntent, actorID string) (Decision, error) {
	scope, err := b.loadScope(ctx, intent.ValueID)
	if err != nil {
		return Decision{}, err
	}

	// Canonicalize before any policy check so the destination a rule matches and
	// the destination the audit records are the verified one, never the raw
	// proposal.
	canonical, err := canonicalizeDestination(intent.Sink, intent.Destination)
	if err != nil {
		return b.deny(ctx, intent, scope, "policy_default", fmt.Sprintf("destination: %v", err))
	}
	intent.Destination = canonical

	if err := intent.Validate(scope.kind); err != nil {
		return b.deny(ctx, intent, scope, "policy_default", err.Error())
	}
	if scope.deleted || !scope.live {
		return b.deny(ctx, intent, scope, "policy_default", "value is erased")
	}
	if scope.expiresAt != nil && !b.store.now().Before(*scope.expiresAt) {
		return b.deny(ctx, intent, scope, "policy_default", "value has expired")
	}
	if a := intent.Allowance; a != nil && a.Expired(b.store.now()) {
		return b.deny(ctx, intent, scope, "policy_default", "allowance has expired")
	}

	member, err := b.hasMembership(ctx, scope.subjectID, actorID)
	if err != nil {
		return Decision{}, err
	}
	if !member {
		return b.deny(ctx, intent, scope, "policy_default", "actor has no membership over the subject")
	}

	rule, err := b.matchConsentRule(ctx, scope, intent)
	if err != nil {
		return Decision{}, err
	}
	switch {
	case rule == nil:
		// No standing consent. The disclosure is not refused, only unproven: the
		// caller must obtain an approval. Nothing is recorded until it does.
		return Decision{Outcome: OutcomeNeedsApproval, Reason: "no consent rule matches; approval required", Destination: intent.Destination}, nil
	case rule.requiresApproval:
		return Decision{Outcome: OutcomeNeedsApproval, Reason: "consent rule requires confirmation each use", Destination: intent.Destination}, nil
	default:
		auth, err := b.record(ctx, intent, scope, protecteddata.StatusAuthorized, "consent_rule:"+rule.id, "authorized by standing consent")
		if err != nil {
			return Decision{}, err
		}
		return Decision{Outcome: OutcomeAuthorized, Reason: "authorized by standing consent", Destination: intent.Destination, Authorization: auth}, nil
	}
}

// ApproveDisclosure records an authorized decision for an intent a person just
// approved through the approval path. When remember is set it also writes a
// consent rule so later intents for the same subject, slot, sink, and destination
// auto-authorize. It re-derives scope and re-canonicalizes rather than trusting
// the intent that was paused, since an approval can resolve much later.
func (b *Broker) ApproveDisclosure(ctx context.Context, intent protecteddata.DisclosureIntent, actorID, approvalID string, remember bool) (protecteddata.Authorization, error) {
	scope, err := b.loadScope(ctx, intent.ValueID)
	if err != nil {
		return protecteddata.Authorization{}, err
	}
	canonical, err := canonicalizeDestination(intent.Sink, intent.Destination)
	if err != nil {
		return protecteddata.Authorization{}, fmt.Errorf("protectedstore: approve disclosure: destination: %w", err)
	}
	intent.Destination = canonical
	if err := intent.Validate(scope.kind); err != nil {
		return protecteddata.Authorization{}, fmt.Errorf("protectedstore: approve disclosure: %w", err)
	}
	if scope.deleted || !scope.live {
		return protecteddata.Authorization{}, errors.New("protectedstore: approve disclosure: value is erased")
	}
	if scope.expiresAt != nil && !b.store.now().Before(*scope.expiresAt) {
		return protecteddata.Authorization{}, errors.New("protectedstore: approve disclosure: value has expired")
	}

	var auth protecteddata.Authorization
	err = b.store.tx(ctx, func(tx pgx.Tx) error {
		if remember {
			if err := b.insertConsentRule(ctx, tx, scope, intent, actorID); err != nil {
				return err
			}
		}
		var e error
		auth, e = b.recordTx(ctx, tx, intent, scope, protecteddata.StatusAuthorized, "approval:"+approvalID, "authorized by user approval")
		return e
	})
	if err != nil {
		return protecteddata.Authorization{}, err
	}
	return auth, nil
}

// DenyDisclosure records that a person refused an intent at the approval path. The
// denial is a first-class immutable authorization so the audit shows the request
// and its refusal, not silence.
func (b *Broker) DenyDisclosure(ctx context.Context, intent protecteddata.DisclosureIntent, approvalID, reason string) (protecteddata.Authorization, error) {
	scope, err := b.loadScope(ctx, intent.ValueID)
	if err != nil {
		return protecteddata.Authorization{}, err
	}
	if canonical, err := canonicalizeDestination(intent.Sink, intent.Destination); err == nil {
		intent.Destination = canonical
	}
	return b.record(ctx, intent, scope, protecteddata.StatusDenied, "approval:"+approvalID, reason)
}

// Materialize executes an authorized disclosure and returns its plaintext. It is
// the only method that yields a value, and it is a crash-safe state machine that
// holds no database transaction across the key-provider unwrap or the decrypt:
//
//	TX1  claim the attempt (idempotent on the intent's attempt key) + audit
//	     ── commit ──
//	     unwrap the data key and open the ciphertext outside any transaction
//	TX2  mark the attempt materialized + audit
//	     ── commit ──
//
// A replay of the same child operation resolves to the same attempt key, finds
// the claimed row, and decrypts again to the same plaintext; a different child
// operation is a different attempt needing its own authorization. authorizationID
// must name an authorized, unexpired authorization. The caller owns the returned
// Plaintext and must Clear it once the sink has consumed it.
func (b *Broker) Materialize(ctx context.Context, authorizationID string) (protecteddata.Plaintext, error) {
	intent, scope, err := b.loadAuthorizedIntent(ctx, authorizationID)
	if err != nil {
		return protecteddata.Plaintext{}, err
	}
	// An approval can sit for hours between authorize and materialize, so the
	// allowance is judged again here, right before anything is decrypted. A
	// purchase whose window has closed must not settle on a stale approval.
	if a := intent.Allowance; a != nil && a.Expired(b.store.now()) {
		return protecteddata.Plaintext{}, errors.New("protectedstore: materialize: allowance has expired")
	}
	if scope.expiresAt != nil && !b.store.now().Before(*scope.expiresAt) {
		return protecteddata.Plaintext{}, errors.New("protectedstore: materialize: value has expired")
	}
	attemptKey := string(intent.AttemptKey())

	// TX1: claim the attempt. On a replay the row already exists and this is a
	// no-op insert; the requested event is recorded only the first time.
	if err := b.store.tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			insert into protected.attempts (
				attempt_key, authorization_id, org_id, mode, subject_id, value_id, status, requested_at)
			values ($1, $2, $3, $4, $5, $6, 'requested', $7)
			on conflict (attempt_key) do nothing`,
			attemptKey, authorizationID, scope.orgID, scope.mode, scope.subjectID, intent.ValueID, b.store.now(),
		)
		if err != nil {
			return fmt.Errorf("protectedstore: claim attempt: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return nil // replay: already claimed, do not double-record
		}
		return b.recordDisclosureEvent(ctx, tx, scope, intent, "requested", authorizationID)
	}); err != nil {
		return protecteddata.Plaintext{}, err
	}

	// Decrypt outside any transaction. exists needs no bytes at all, so it never
	// touches the ciphertext.
	out, err := b.materializeBytes(ctx, intent)
	if err != nil {
		// A decrypt failure is retryable under the same attempt key; record it and
		// surface it so the caller can decide whether to retry.
		_ = b.failAttempt(ctx, attemptKey, scope, intent, authorizationID, err)
		return protecteddata.Plaintext{}, err
	}

	// TX2: mark materialized. Guard against downgrading an attempt that a prior
	// run already carried further (delivered/unknown).
	if err := b.store.tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			update protected.attempts
			set status = 'materialized', materialized_at = $2, last_error = ''
			where attempt_key = $1 and status in ('requested', 'failed')`,
			attemptKey, b.store.now(),
		)
		if err != nil {
			return fmt.Errorf("protectedstore: mark materialized: %w", err)
		}
		if tag.RowsAffected() == 0 {
			// Already materialized (or carried further) by an earlier run. The
			// replay still returns the freshly decrypted plaintext, but the audit
			// records the transition once.
			return nil
		}
		return b.recordDisclosureEvent(ctx, tx, scope, intent, "materialized", authorizationID)
	}); err != nil {
		protecteddata.NewPlaintext(out).Clear()
		return protecteddata.Plaintext{}, err
	}
	return protecteddata.NewPlaintext(out), nil
}

// MarkDelivered records that the sink consumed the disclosed value. Call it after
// the sink call returns success.
func (b *Broker) MarkDelivered(ctx context.Context, authorizationID string) error {
	return b.finishAttempt(ctx, authorizationID, "delivered")
}

// MarkUnknown records that the sink call returned without a clear result, so the
// value may or may not have been delivered. The attempt must not be retried
// blindly; a person decides.
func (b *Broker) MarkUnknown(ctx context.Context, authorizationID string) error {
	return b.finishAttempt(ctx, authorizationID, "delivery_unknown")
}

// finishAttempt stamps a terminal delivery outcome and records the matching
// event. It is idempotent: a repeat for an attempt already in that state changes
// nothing and returns nil.
func (b *Broker) finishAttempt(ctx context.Context, authorizationID, outcome string) error {
	intent, scope, err := b.loadAuthorizedIntent(ctx, authorizationID)
	if err != nil {
		return err
	}
	attemptKey := string(intent.AttemptKey())
	return b.store.tx(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			update protected.attempts
			set status = $2, delivered_at = $3
			where attempt_key = $1 and status <> $2`,
			attemptKey, outcome, b.store.now(),
		)
		if err != nil {
			return fmt.Errorf("protectedstore: mark %s: %w", outcome, err)
		}
		if tag.RowsAffected() == 0 {
			return nil // already in this state: idempotent
		}
		return b.recordDisclosureEvent(ctx, tx, scope, intent, outcome, authorizationID)
	})
}

// failAttempt stamps an attempt failed with its error and records the event, in
// its own transaction. The failure is retryable under the same attempt key.
func (b *Broker) failAttempt(ctx context.Context, attemptKey string, scope valueScope, intent protecteddata.DisclosureIntent, authorizationID string, cause error) error {
	return b.store.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			update protected.attempts set status = 'failed', last_error = $2 where attempt_key = $1`,
			attemptKey, truncate(cause.Error(), 1024),
		); err != nil {
			return fmt.Errorf("protectedstore: mark failed: %w", err)
		}
		return b.recordDisclosureEvent(ctx, tx, scope, intent, "failed", authorizationID)
	})
}

// materializeBytes produces the projected plaintext for an intent. exists is
// answered without decrypting; full and last4 open the value; the remaining
// projections need structured display metadata and are not yet wired here.
func (b *Broker) materializeBytes(ctx context.Context, intent protecteddata.DisclosureIntent) ([]byte, error) {
	if intent.Projection == protecteddata.ProjectionExists {
		return []byte("true"), nil
	}
	raw, err := b.store.openValue(ctx, intent.ValueID)
	if err != nil {
		return nil, err
	}
	defer zero(raw)
	switch intent.Projection {
	case protecteddata.ProjectionFull:
		out := make([]byte, len(raw))
		copy(out, raw)
		// Register the full value with the leak boundary so an accidental capture
		// of it into a durable surface or a model request is caught for a bounded
		// window. Only full values are registered; a last4 collides with ordinary
		// text and is covered by shape patterns instead.
		if b.guard != nil {
			b.guard.Register(out)
		}
		return out, nil
	case protecteddata.ProjectionLast4:
		n := len(raw)
		if n > 4 {
			n = 4
		}
		out := make([]byte, n)
		copy(out, raw[len(raw)-n:])
		return out, nil
	default:
		return nil, fmt.Errorf("protectedstore: projection %q not supported by the broker yet", intent.Projection)
	}
}

// loadScope reads a value's operational scope without decrypting.
func (b *Broker) loadScope(ctx context.Context, valueID string) (valueScope, error) {
	var (
		s          valueScope
		kind       string
		hasWrapped bool
		deletedAt  *time.Time
		expiresAt  *time.Time
	)
	err := b.store.pool.QueryRow(ctx, `
		select org_id, mode, subject_id, slot_id, kind, wrapped_dek is not null, deleted_at, expires_at
		from protected.values where id = $1`,
		valueID,
	).Scan(&s.orgID, &s.mode, &s.subjectID, &s.slotID, &kind, &hasWrapped, &deletedAt, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return valueScope{}, fmt.Errorf("protectedstore: value %s not found", valueID)
	}
	if err != nil {
		return valueScope{}, fmt.Errorf("protectedstore: load value scope: %w", err)
	}
	s.kind, s.live, s.deleted, s.expiresAt = protecteddata.Kind(kind), hasWrapped, deletedAt != nil, expiresAt
	return s, nil
}

// loadAuthorizedIntent loads an authorization's stored intent and the value's
// current scope, and refuses anything but a live authorized decision. Expiry is
// judged here, at use time, against expires_at.
func (b *Broker) loadAuthorizedIntent(ctx context.Context, authorizationID string) (protecteddata.DisclosureIntent, valueScope, error) {
	var (
		raw       []byte
		status    string
		valueID   string
		expiresAt *time.Time
	)
	err := b.store.pool.QueryRow(ctx,
		`select intent, status, value_id, expires_at from protected.authorizations where id = $1`,
		authorizationID,
	).Scan(&raw, &status, &valueID, &expiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return protecteddata.DisclosureIntent{}, valueScope{}, fmt.Errorf("protectedstore: authorization %s not found", authorizationID)
	}
	if err != nil {
		return protecteddata.DisclosureIntent{}, valueScope{}, fmt.Errorf("protectedstore: load authorization: %w", err)
	}
	if protecteddata.DisclosureStatus(status) != protecteddata.StatusAuthorized {
		return protecteddata.DisclosureIntent{}, valueScope{}, fmt.Errorf("protectedstore: authorization %s is %s, not authorized", authorizationID, status)
	}
	if expiresAt != nil && !expiresAt.After(b.store.now()) {
		return protecteddata.DisclosureIntent{}, valueScope{}, fmt.Errorf("protectedstore: authorization %s expired", authorizationID)
	}
	var intent protecteddata.DisclosureIntent
	if err := json.Unmarshal(raw, &intent); err != nil {
		return protecteddata.DisclosureIntent{}, valueScope{}, fmt.Errorf("protectedstore: decode intent: %w", err)
	}
	scope, err := b.loadScope(ctx, valueID)
	if err != nil {
		return protecteddata.DisclosureIntent{}, valueScope{}, err
	}
	return intent, scope, nil
}

// hasMembership reports whether an actor may act on a subject's values at all.
// Disclosure requires membership in any role; role-specific limits are a later
// refinement.
func (b *Broker) hasMembership(ctx context.Context, subjectID, actorID string) (bool, error) {
	var ok bool
	if err := b.store.pool.QueryRow(ctx,
		`select exists(select 1 from protected.subject_memberships where subject_id = $1 and actor_id = $2)`,
		subjectID, actorID,
	).Scan(&ok); err != nil {
		return false, fmt.Errorf("protectedstore: check membership: %w", err)
	}
	return ok, nil
}

// consentRule is a matched standing-consent row.
type consentRule struct {
	id               string
	requiresApproval bool
}

// matchConsentRule returns the live consent rule that permits this intent, or nil
// if none does. It loads the candidate rules for the subject, slot, and sink and
// matches projection and destination in Go, where the destination-pattern rule is
// explicit and testable.
func (b *Broker) matchConsentRule(ctx context.Context, scope valueScope, intent protecteddata.DisclosureIntent) (*consentRule, error) {
	rows, err := b.store.pool.Query(ctx, `
		select id, destination_pattern, projection, requires_approval,
		       allowance_max_amount, allowance_currency, allowance_merchant_id
		from protected.consent_rules
		where subject_id = $1 and mode = $2 and slot_id = $3 and sink = $4 and revoked_at is null
		order by created_at desc`,
		scope.subjectID, scope.mode, scope.slotID, string(intent.Sink),
	)
	if err != nil {
		return nil, fmt.Errorf("protectedstore: load consent rules: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			id, pattern, projection string
			requiresApproval        bool
			maxAmount               *int64
			currency, merchantID    *string
		)
		if err := rows.Scan(&id, &pattern, &projection, &requiresApproval,
			&maxAmount, &currency, &merchantID); err != nil {
			return nil, fmt.Errorf("protectedstore: scan consent rule: %w", err)
		}
		if projection != string(intent.Projection) {
			continue
		}
		if !destinationMatches(pattern, intent.Destination) {
			continue
		}
		if !spendWithinRule(intent, maxAmount, currency, merchantID) {
			continue
		}
		return &consentRule{id: id, requiresApproval: requiresApproval}, nil
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("protectedstore: iterate consent rules: %w", err)
	}
	return nil, nil
}

// spendWithinRule reports whether a rule's stored cap covers this intent. A
// non-payment intent has no allowance and is unaffected. A payment intent may
// only ride a rule that carries a cap in the same currency at the same merchant,
// for at least as much: a remembered $5 approval must never settle a $5,000
// purchase. A rule whose cap columns are missing cannot cover a payment, so it
// fails closed rather than matching on destination alone.
func spendWithinRule(intent protecteddata.DisclosureIntent, maxAmount *int64, currency, merchantID *string) bool {
	if intent.Allowance == nil {
		return true
	}
	if maxAmount == nil || currency == nil || merchantID == nil {
		return false
	}
	return intent.Allowance.Within(protecteddata.Allowance{
		MaxAmount:  *maxAmount,
		Currency:   *currency,
		MerchantID: *merchantID,
	})
}

// insertConsentRule writes a standing rule permitting the exact canonical
// destination the approval covered, so later identical intents auto-authorize.
// For a payment it also stores the approved amount as the standing cap, so
// "remember this" means "up to what I just approved", not "any amount here".
func (b *Broker) insertConsentRule(ctx context.Context, tx pgx.Tx, scope valueScope, intent protecteddata.DisclosureIntent, actorID string) error {
	var (
		maxAmount            *int64
		currency, merchantID *string
	)
	if a := intent.Allowance; a != nil {
		maxAmount, currency, merchantID = &a.MaxAmount, &a.Currency, &a.MerchantID
	}
	if _, err := tx.Exec(ctx, `
		insert into protected.consent_rules (
			id, org_id, mode, subject_id, slot_id, sink, destination_pattern, projection, requires_approval,
			created_by, created_at, allowance_max_amount, allowance_currency, allowance_merchant_id)
		values ($1, $2, $3, $4, $5, $6, $7, $8, false, $9, $10, $11, $12, $13)`,
		ids.New("pcr"), scope.orgID, scope.mode, scope.subjectID, scope.slotID,
		string(intent.Sink), intent.Destination, string(intent.Projection), actorID, b.store.now(),
		maxAmount, currency, merchantID,
	); err != nil {
		return fmt.Errorf("protectedstore: insert consent rule: %w", err)
	}
	return nil
}

// deny records a denied authorization and returns the matching Decision, so the
// caller gets one shape whether policy denied or a rule authorized.
func (b *Broker) deny(ctx context.Context, intent protecteddata.DisclosureIntent, scope valueScope, decidedBy, reason string) (Decision, error) {
	auth, err := b.record(ctx, intent, scope, protecteddata.StatusDenied, decidedBy, reason)
	if err != nil {
		return Decision{}, err
	}
	return Decision{Outcome: OutcomeDenied, Reason: reason, Authorization: auth}, nil
}

// record persists one immutable authorization and its access event in a single
// transaction, so the audit entry commits with the decision it describes.
func (b *Broker) record(ctx context.Context, intent protecteddata.DisclosureIntent, scope valueScope, status protecteddata.DisclosureStatus, decidedBy, reason string) (protecteddata.Authorization, error) {
	var auth protecteddata.Authorization
	err := b.store.tx(ctx, func(tx pgx.Tx) error {
		var e error
		auth, e = b.recordTx(ctx, tx, intent, scope, status, decidedBy, reason)
		return e
	})
	if err != nil {
		return protecteddata.Authorization{}, err
	}
	return auth, nil
}

// recordTx persists an authorization and its access event inside a caller's
// transaction. The event names the child operation and the decision, never a
// value or a projection of one.
func (b *Broker) recordTx(ctx context.Context, tx pgx.Tx, intent protecteddata.DisclosureIntent, scope valueScope, status protecteddata.DisclosureStatus, decidedBy, reason string) (protecteddata.Authorization, error) {
	auth := protecteddata.Authorization{
		ID:        ids.New("pauth"),
		Intent:    intent,
		Status:    status,
		DecidedBy: decidedBy,
		Reason:    truncate(reason, 512),
	}
	payload, err := json.Marshal(intent)
	if err != nil {
		return protecteddata.Authorization{}, fmt.Errorf("protectedstore: encode intent: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		insert into protected.authorizations (
			id, org_id, mode, subject_id, value_id, intent, status, decided_by, reason, created_at)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		auth.ID, scope.orgID, scope.mode, scope.subjectID, intent.ValueID,
		payload, string(status), decidedBy, auth.Reason, b.store.now(),
	); err != nil {
		return protecteddata.Authorization{}, fmt.Errorf("protectedstore: insert authorization: %w", err)
	}
	event := "authorized"
	if status == protecteddata.StatusDenied {
		event = "denied"
	}
	if err := b.recordDisclosureEvent(ctx, tx, scope, intent, event, auth.ID); err != nil {
		return protecteddata.Authorization{}, err
	}
	return auth, nil
}

// recordDisclosureEvent appends one disclosure access event in the caller's
// transaction. The detail is non-sensitive: the sink, the projection, and the
// authorization it belongs to. operation_id is the child operation, which ties
// the audit row to the exact disclosure action.
func (b *Broker) recordDisclosureEvent(ctx context.Context, tx pgx.Tx, scope valueScope, intent protecteddata.DisclosureIntent, event, authorizationID string) error {
	detail, err := json.Marshal(map[string]string{
		"authorization_id": authorizationID,
		"sink":             string(intent.Sink),
		"projection":       string(intent.Projection),
		"destination":      intent.Destination,
	})
	if err != nil {
		return fmt.Errorf("protectedstore: encode event detail: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		insert into protected.access_events (
			org_id, mode, subject_id, value_id, event, actor_id, operation_id, detail, created_at)
		values ($1, $2, $3, $4, $5, '', $6, $7, now())`,
		scope.orgID, scope.mode, scope.subjectID, intent.ValueID, event, intent.ChildOperationID, detail,
	); err != nil {
		return fmt.Errorf("protectedstore: record disclosure event: %w", err)
	}
	return nil
}

// e164 matches a canonical international phone number: a plus sign, a nonzero
// leading digit, and up to 14 more digits.
var e164 = regexp.MustCompile(`^\+[1-9]\d{1,14}$`)

// canonicalizeDestination normalizes a proposed sink destination to the one
// verified form the audit and any reader set will use, or errors if it is not a
// legitimate address for the sink. The destination string means something
// different per sink, which is why the sink must be known to canonicalize it.
func canonicalizeDestination(sink protecteddata.Sink, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("empty destination")
	}
	switch sink {
	case protecteddata.SinkBrowserField:
		return canonicalOrigin(raw)
	case protecteddata.SinkAPIField:
		return canonicalHost(raw)
	case protecteddata.SinkPhoneCounterparty:
		if !e164.MatchString(raw) {
			return "", fmt.Errorf("not an E.164 number: %q", raw)
		}
		return raw, nil
	case protecteddata.SinkUpload:
		return strings.ToLower(raw), nil
	case protecteddata.SinkPayment:
		// A payment's destination is the merchant being paid, canonicalized the
		// same way an API host is. The allowance names the merchant again as an
		// opaque processor id; the host is what a person recognizes in an approval
		// and what a consent rule pattern matches.
		return canonicalHost(raw)
	default:
		return "", fmt.Errorf("unknown sink %q", sink)
	}
}

// canonicalOrigin reduces a URL to scheme://host[:port], lowercased. A browser
// field's destination is the frame origin; path, query, and fragment are dropped.
func canonicalOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse origin: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("origin scheme must be http or https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return "", errors.New("origin has no host")
	}
	return strings.ToLower(u.Scheme + "://" + u.Host), nil
}

// canonicalHost reduces an API destination to its lowercased host. It accepts a
// bare host or a full URL and drops everything but the host[:port].
func canonicalHost(raw string) (string, error) {
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("parse host: %w", err)
		}
		if u.Host == "" {
			return "", errors.New("no host in destination")
		}
		return strings.ToLower(u.Host), nil
	}
	// A bare host must not carry a path or space.
	if strings.ContainsAny(raw, "/ ") {
		return "", fmt.Errorf("not a bare host: %q", raw)
	}
	return strings.ToLower(raw), nil
}

// destinationMatches reports whether a canonical destination is permitted by a
// consent rule's pattern. A leading "*." permits a domain and any subdomain of
// it; every other pattern is an exact match. Matching is case-insensitive because
// canonicalization already lowercased the destination.
func destinationMatches(pattern, destination string) bool {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	if suffix, ok := strings.CutPrefix(pattern, "*."); ok {
		// The host portion of the destination (origins carry a scheme prefix).
		host := destination
		if i := strings.Index(host, "://"); i >= 0 {
			host = host[i+3:]
		}
		return host == suffix || strings.HasSuffix(host, "."+suffix)
	}
	return pattern == destination
}

// truncate caps a stored, non-sensitive string at n bytes so an oversized reason
// or error can never overflow its column's check constraint.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
