package protectedstore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// ConsentRule is one standing permission a person granted: "this subject's value
// under this slot may go to this destination, in this projection." It is the
// user-visible half of disclosure policy. Revoking it (stamping RevokedAt) stops
// the broker from auto-authorizing later intents against it, immediately.
type ConsentRule struct {
	ID               string
	OrgID            string
	Mode             string
	SubjectID        string
	SlotID           string
	SlotKey          string
	Sink             protecteddata.Sink
	Destination      string
	Projection       protecteddata.Projection
	RequiresApproval bool
	// SpendCap is the ceiling a payment rule permits, and is nil for every other
	// sink. Only MaxAmount, Currency, and MerchantID carry meaning: a standing
	// cap belongs to no single checkout and has no expiry of its own.
	SpendCap  *protecteddata.Allowance
	CreatedBy string
	CreatedAt time.Time
	RevokedAt time.Time
}

// AddConsentRuleParams is a request to record a standing permission directly, from
// the Permissions surface rather than as a side effect of an approval. The sink,
// destination pattern, and projection are validated against the value's kind so a
// person cannot grant a projection the kind never allows.
type AddConsentRuleParams struct {
	OrgID            string
	Mode             string
	SubjectID        string
	SlotKey          protecteddata.SlotKey
	Sink             protecteddata.Sink
	DestinationPtn   string
	Projection       protecteddata.Projection
	RequiresApproval bool
	// SpendCap is required when Sink is [protecteddata.SinkPayment] and must be
	// nil otherwise.
	SpendCap  *protecteddata.Allowance
	CreatedBy string
}

// ErrSpendCapRequired reports a payment consent rule offered without a ceiling,
// or a ceiling attached to a sink that cannot spend. Permission to pay is only
// meaningful with an amount attached, so the store refuses the rule rather than
// storing one the broker would have to interpret.
var ErrSpendCapRequired = errors.New("protectedstore: a payment consent rule requires a spend cap, and no other sink may carry one")

// RuleError reports a consent rule the caller got wrong: a slot with no live
// value, a projection the kind never allows, or a destination that is not an
// address for its sink. Param names the offending request field so the API can
// return it as a 400 rather than a fault.
type RuleError struct {
	Param   string
	Message string
}

func (e *RuleError) Error() string {
	return "protectedstore: consent rule: " + e.Message
}

// canonicalPattern stores a rule's destination in the same form the broker
// canonicalizes a proposed disclosure to, so what a person types ("https://
// portal.example.com/login") is the pattern that later matches. A leading "*."
// keeps its wildcard and must name a bare domain.
func canonicalPattern(sink protecteddata.Sink, raw string) (string, error) {
	domain, wildcard := strings.CutPrefix(strings.TrimSpace(raw), "*.")
	if !wildcard {
		return canonicalizeDestination(sink, raw)
	}
	if sink == protecteddata.SinkPhoneCounterparty || sink == protecteddata.SinkUpload {
		return "", fmt.Errorf("a %s destination cannot be a wildcard", sink)
	}
	if domain == "" || strings.ContainsAny(domain, "/:* ") || !strings.Contains(domain, ".") {
		return "", fmt.Errorf("not a domain: %q", domain)
	}
	return "*." + strings.ToLower(domain), nil
}

// AddConsentRule records a standing permission and returns it. It resolves the
// slot under the subject and rejects a projection the slot's kind does not allow,
// so the Permissions surface cannot create a rule the broker would never honor.
func (s *Store) AddConsentRule(ctx context.Context, p AddConsentRuleParams) (ConsentRule, error) {
	var (
		slotID string
		kind   string
	)
	err := s.pool.QueryRow(ctx, `
		select sl.id, v.kind
		from protected.slots sl
		join protected.values v on v.id = sl.current_value_id
		where sl.subject_id = $1 and sl.mode = $2 and sl.key = $3
		  and v.mode = $2 and v.deleted_at is null
		  and (v.expires_at is null or v.expires_at > now())`,
		p.SubjectID, p.Mode, p.SlotKey.String(),
	).Scan(&slotID, &kind)
	if errors.Is(err, pgx.ErrNoRows) {
		return ConsentRule{}, &RuleError{Param: "slot", Message: fmt.Sprintf("no value is saved under %q", p.SlotKey)}
	}
	if err != nil {
		return ConsentRule{}, fmt.Errorf("protectedstore: consent rule: resolve slot: %w", err)
	}
	if !p.Sink.Valid() {
		return ConsentRule{}, &RuleError{Param: "sink", Message: fmt.Sprintf("unknown sink %q", p.Sink)}
	}
	if !protecteddata.ProjectionAllowed(protecteddata.Kind(kind), p.Projection) {
		return ConsentRule{}, &RuleError{Param: "projection", Message: fmt.Sprintf("a %s value can't be shared as %s", kind, p.Projection)}
	}
	pattern, err := canonicalPattern(p.Sink, p.DestinationPtn)
	if err != nil {
		return ConsentRule{}, &RuleError{Param: "destination", Message: err.Error()}
	}
	p.DestinationPtn = pattern
	if (p.Sink == protecteddata.SinkPayment) != (p.SpendCap != nil) {
		return ConsentRule{}, ErrSpendCapRequired
	}
	if p.SpendCap != nil {
		// Reuse the allowance's own validation for the three fields a cap uses, by
		// standing in the parts a standing cap does not have. This keeps one
		// definition of a well formed amount, currency, and merchant.
		probe := *p.SpendCap
		probe.Reason, probe.CheckoutSessionID, probe.ExpiresAt = protecteddata.AllowanceReasonOneTime, "cap", s.now()
		if err := probe.Validate(); err != nil {
			return ConsentRule{}, &RuleError{Param: "spend_cap", Message: err.Error()}
		}
	}

	rule := ConsentRule{
		ID: ids.New("pcr"), OrgID: p.OrgID, Mode: p.Mode, SubjectID: p.SubjectID, SlotID: slotID, SlotKey: p.SlotKey.String(),
		Sink: p.Sink, Destination: p.DestinationPtn, Projection: p.Projection,
		RequiresApproval: p.RequiresApproval, SpendCap: p.SpendCap,
		CreatedBy: p.CreatedBy, CreatedAt: s.now(),
	}
	var (
		maxAmount            *int64
		currency, merchantID *string
	)
	if sc := rule.SpendCap; sc != nil {
		maxAmount, currency, merchantID = &sc.MaxAmount, &sc.Currency, &sc.MerchantID
	}
	if _, err := s.pool.Exec(ctx, `
		insert into protected.consent_rules (
			id, org_id, mode, subject_id, slot_id, sink, destination_pattern, projection,
			requires_approval, created_by, created_at,
			allowance_max_amount, allowance_currency, allowance_merchant_id)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)`,
		rule.ID, rule.OrgID, rule.Mode, rule.SubjectID, rule.SlotID, string(rule.Sink), rule.Destination,
		string(rule.Projection), rule.RequiresApproval, rule.CreatedBy, rule.CreatedAt,
		maxAmount, currency, merchantID,
	); err != nil {
		return ConsentRule{}, fmt.Errorf("protectedstore: insert consent rule: %w", err)
	}
	return rule, nil
}

// ListConsentRules returns one page of the given subjects' consent rules, newest
// first, over a stable (created_at, id) keyset so a cursor resumes exactly after
// the last row of the previous page. It backs the Permissions list a person
// reviews. subjectIDs is the caller's own subjects; limit bounds the page.
func (s *Store) ListConsentRules(
	ctx context.Context,
	orgID, mode string,
	subjectIDs []string,
	afterCreated *time.Time,
	afterID *string,
	limit int32,
) ([]ConsentRule, error) {
	rows, err := s.pool.Query(ctx, `
		select r.id, r.org_id, r.mode, r.subject_id, r.slot_id, sl.key, r.sink,
		       r.destination_pattern, r.projection, r.requires_approval,
		       r.created_by, r.created_at, r.revoked_at,
		       r.allowance_max_amount, r.allowance_currency, r.allowance_merchant_id
		from protected.consent_rules r
		join protected.slots sl on sl.id = r.slot_id
		where r.org_id = $1 and r.mode = $2 and r.subject_id = any($3)
		  and ($4::timestamptz is null or (r.created_at, r.id) < ($4, $5))
		order by r.created_at desc, r.id desc
		limit $6`,
		orgID, mode, subjectIDs, afterCreated, afterID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("protectedstore: list consent rules: %w", err)
	}
	defer rows.Close()

	var out []ConsentRule
	for rows.Next() {
		var (
			r                    ConsentRule
			sink, projection     string
			revokedAt            *time.Time
			maxAmount            *int64
			currency, merchantID *string
		)
		if err := rows.Scan(&r.ID, &r.OrgID, &r.Mode, &r.SubjectID, &r.SlotID, &r.SlotKey, &sink,
			&r.Destination, &projection, &r.RequiresApproval,
			&r.CreatedBy, &r.CreatedAt, &revokedAt,
			&maxAmount, &currency, &merchantID); err != nil {
			return nil, fmt.Errorf("protectedstore: scan consent rule: %w", err)
		}
		r.Sink, r.Projection = protecteddata.Sink(sink), protecteddata.Projection(projection)
		r.RevokedAt = derefTime(revokedAt)
		if maxAmount != nil && currency != nil && merchantID != nil {
			r.SpendCap = &protecteddata.Allowance{
				MaxAmount: *maxAmount, Currency: *currency, MerchantID: *merchantID,
			}
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("protectedstore: iterate consent rules: %w", err)
	}
	return out, nil
}

// RevokeConsentRule retires a standing permission by stamping revoked_at. It is
// scoped by org so one tenant cannot revoke another's rule, and idempotent: a
// second revoke of an already-revoked rule changes nothing and returns nil. An
// unknown rule under the org is an error.
func (s *Store) RevokeConsentRule(ctx context.Context, orgID, mode, ruleID, actorID string) error {
	tag, err := s.pool.Exec(ctx, `
		update protected.consent_rules r set revoked_at = $5
		from protected.subject_memberships m
		where r.id = $1 and r.org_id = $2 and r.mode = $3 and r.revoked_at is null
		  and m.subject_id = r.subject_id and m.actor_id = $4 and m.role = 'owner'`,
		ruleID, orgID, mode, actorID, s.now(),
	)
	if err != nil {
		return fmt.Errorf("protectedstore: revoke consent rule: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}
	// No row updated: either already revoked, or not this org's rule. Tell the two
	// apart so a caller sees a real "not found" rather than a silent success.
	var exists bool
	if err := s.pool.QueryRow(ctx, `
		select exists(
		  select 1 from protected.consent_rules r
		  join protected.subject_memberships m on m.subject_id = r.subject_id
		  where r.id = $1 and r.org_id = $2 and r.mode = $3
		    and m.actor_id = $4 and m.role = 'owner'
		)`,
		ruleID, orgID, mode, actorID,
	).Scan(&exists); err != nil {
		return fmt.Errorf("protectedstore: revoke consent rule: %w", err)
	}
	if !exists {
		return fmt.Errorf("protectedstore: consent rule %s not found", ruleID)
	}
	return nil // already revoked: idempotent
}

// AccessEvent is one entry in a value's audit trail: what happened, who caused it,
// and when. It never holds a value or a projection of one, only that an event
// occurred. It is the record a person reviews to see how a protected value has
// been used.
type AccessEvent struct {
	ID          string
	Event       string
	ActorID     string
	OperationID string
	Detail      []byte
	CreatedAt   time.Time
}

// ListAccessEvents returns one page of a value's audit trail, newest first, over a
// stable (created_at, id) keyset. Audit history is normally read as "what happened
// recently", and a cursor pages backward from there. It is scoped by org so one
// tenant cannot read another's trail, and never returns a value.
func (s *Store) ListAccessEvents(
	ctx context.Context,
	orgID, mode, valueID, actorID string,
	afterCreated *time.Time,
	afterID *string,
	limit int32,
) ([]AccessEvent, error) {
	rows, err := s.pool.Query(ctx, `
		select id, event, actor_id, operation_id, detail, created_at
		from protected.access_events e
		where e.org_id = $1 and e.mode = $2 and e.value_id = $3
		  and exists (
		    select 1 from protected.values v
		    join protected.subject_memberships m on m.subject_id = v.subject_id
		    where v.id = e.value_id and m.actor_id = $4
		  )
		  and ($5::timestamptz is null or (e.created_at, e.id) < ($5, $6))
		order by e.created_at desc, e.id desc
		limit $7`,
		orgID, mode, valueID, actorID, afterCreated, afterID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("protectedstore: list access events: %w", err)
	}
	defer rows.Close()

	var out []AccessEvent
	for rows.Next() {
		var e AccessEvent
		if err := rows.Scan(&e.ID, &e.Event, &e.ActorID, &e.OperationID, &e.Detail, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("protectedstore: scan access event: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("protectedstore: iterate access events: %w", err)
	}
	return out, nil
}
