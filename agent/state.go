package agent

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/shadwayhq/shadway-runtime"
)

// Layered state (Phase 3): the structured places task knowledge lives besides
// the transcript. The long-lived thing is the MANDATE, not the LLM process —
// so what the task knows must survive in typed state a compiler can budget
// over, not only in an ever-growing history. These types are introduced ahead
// of the machinery that fills them: every zero value reproduces the legacy
// prompt, while [DefaultCompiler] carries populated facts, commitments, and
// counterparties across its bounded transcript window.

// FactStatus is how much trust a [Fact] has earned. The ladder matters more
// than the labels: an assertion is what something CLAIMED, verification is what
// we CONFIRMED, and the two must never be conflated — that separation is the
// same discipline the ledger applies to "we called the API" vs "it worked".
type FactStatus string

const (
	// FactObserved is an externally observed value that has not been verified.
	FactObserved FactStatus = "observed"
	// FactAsserted: stated by some source (a counterparty's email, a channel
	// result) and not independently confirmed.
	FactAsserted FactStatus = "asserted"
	// FactVerified: confirmed against an authoritative source (Phase 4's
	// reconciliation is the main producer).
	FactVerified FactStatus = "verified"
	// FactStale: was known, but its freshness window has lapsed; usable as a
	// hint, not as ground truth.
	FactStale FactStatus = "stale"
	// FactConflicted: two sources disagree. Recorded as a conflict rather than
	// silently overwritten — surfacing the disagreement is the point.
	FactConflicted FactStatus = "conflicted"
	// FactDerived was computed from other claims and inherits their trust.
	FactDerived FactStatus = "derived"
	// FactUnknown records that a key was checked but no value could be learned.
	FactUnknown FactStatus = "unknown"
	// FactContradicted is the Phase 8 spelling for a current projection backed by
	// two incompatible claims. FactConflicted remains accepted for checkpoints
	// written before Phase 8.
	FactContradicted FactStatus = "contradicted"
)

// ClaimOrigin records how a claim entered the mandate. It is orthogonal to the
// claim's verification state: observing a value does not make it trusted.
type ClaimOrigin string

const (
	ClaimObserved ClaimOrigin = "observed"
	ClaimAsserted ClaimOrigin = "asserted"
	ClaimDerived  ClaimOrigin = "derived"
	ClaimUnknown  ClaimOrigin = "unknown"
)

// ClaimState is the trust/freshness state assigned by verification and the
// deterministic freshness projection.
type ClaimState string

const (
	ClaimUnverified   ClaimState = "unverified"
	ClaimVerified     ClaimState = "verified"
	ClaimStale        ClaimState = "stale"
	ClaimContradicted ClaimState = "contradicted"
)

// Claim is an immutable assertion about one world-state key. Corrections and
// verification results append new records; they never rewrite this one.
type Claim struct {
	ID             string                  `json:"id"`
	Key            string                  `json:"key"`
	Value          any                     `json:"value,omitempty"`
	Origin         ClaimOrigin             `json:"origin"`
	State          ClaimState              `json:"state"`
	Provenance     []shadway.ProvenanceRef `json:"provenance"`
	ObservedAt     time.Time               `json:"observed_at"`
	ValidUntil     time.Time               `json:"valid_until,omitzero"`
	CounterpartyID string                  `json:"counterparty_id,omitempty"`
	ParentClaimIDs []string                `json:"parent_claim_ids,omitempty"`
}

// VerificationRecord is an append-only judgment over a claim.
type VerificationRecord struct {
	ID       string                     `json:"id"`
	ClaimID  string                     `json:"claim_id"`
	Method   shadway.VerificationMethod `json:"method"`
	Outcome  shadway.ObservationStatus  `json:"outcome"`
	Evidence []string                   `json:"evidence,omitempty"`
	At       time.Time                  `json:"at"`
}

// Conflict preserves both incompatible claims until an explicit resolution
// appends a new claim. Neither side is overwritten.
type Conflict struct {
	ID              string `json:"id"`
	Key             string `json:"key"`
	LeftClaimID     string `json:"left_claim_id"`
	RightClaimID    string `json:"right_claim_id"`
	ResolvedClaimID string `json:"resolved_claim_id,omitempty"`
	Resolution      string `json:"resolution"`
}

// Fact is one typed statement about the world: "the quoted price is 390",
// "the account is already cancelled". Facts carry provenance so the compiler
// (and an auditor) can weigh them by where they came from, not just what they
// say.
type Fact struct {
	ID string `json:"id,omitempty"`
	// Key identifies the fact within the task ("supplier_a.quote_minor"). Keys
	// are the task family's vocabulary; the SDK only stores and carries them.
	Key    string     `json:"key"`
	Value  any        `json:"value"`
	Status FactStatus `json:"status"`
	// Source is where this value came from — a ledger entry hash, an event's
	// correlation key, a result proof — so provenance is a pointer into the
	// durable record, not prose.
	Source string `json:"source,omitempty"`
	// ObservedAt is when the source produced the value (captured from step
	// results, never the wall clock in the workflow body).
	ObservedAt     time.Time `json:"observed_at,omitzero"`
	ValidUntil     time.Time `json:"valid_until,omitzero"`
	ClaimID        string    `json:"claim_id,omitempty"`
	CounterpartyID string    `json:"counterparty_id,omitempty"`
}

// WorldState is the task's typed knowledge, as an ordered list — a slice, not
// a map, because compilers iterate it inside the workflow body and Go map
// order would break replay determinism.
type WorldState struct {
	Claims        []Claim              `json:"claims,omitempty"`
	Verifications []VerificationRecord `json:"verifications,omitempty"`
	Conflicts     []Conflict           `json:"conflicts,omitempty"`
	Facts         []Fact               `json:"facts,omitempty"`
}

// AddClaim appends c and updates the current fact projection. IDs are required
// and idempotent; reusing an ID with different content is rejected. A verified
// disagreement produces a full two-sided conflict instead of overwriting.
func (w *WorldState) AddClaim(c Claim) error {
	if c.ID == "" || c.Key == "" {
		return fmt.Errorf("agent: claim id and key are required")
	}
	for _, existing := range w.Claims {
		if existing.ID != c.ID {
			continue
		}
		if reflect.DeepEqual(existing, c) {
			return nil
		}
		return fmt.Errorf("agent: claim id %q already exists with different content", c.ID)
	}
	w.Claims = append(w.Claims, c)

	status := factStatusOf(c)
	incoming := Fact{
		ID: c.ID, ClaimID: c.ID, Key: c.Key, Value: c.Value, Status: status,
		ObservedAt: c.ObservedAt, ValidUntil: c.ValidUntil, CounterpartyID: c.CounterpartyID,
	}
	if len(c.Provenance) > 0 {
		incoming.Source = c.Provenance[0].Kind + ":" + c.Provenance[0].Ref
	}
	for i := range w.Facts {
		current := w.Facts[i]
		if current.Key != c.Key {
			continue
		}
		if current.Status == FactVerified && c.State != ClaimVerified {
			return nil // an unverified claim cannot displace verified truth
		}
		if current.Status == FactVerified && c.State == ClaimVerified && !reflect.DeepEqual(current.Value, c.Value) {
			w.Facts[i].Status = FactContradicted
			conflictID := "conflict:" + current.ClaimID + ":" + c.ID
			w.Conflicts = append(w.Conflicts, Conflict{
				ID: conflictID, Key: c.Key, LeftClaimID: current.ClaimID,
				RightClaimID: c.ID, Resolution: "open",
			})
			return nil
		}
		w.Facts[i] = incoming
		return nil
	}
	w.Facts = append(w.Facts, incoming)
	return nil
}

// MarkStale applies freshness at a caller-captured time. Claims remain
// immutable; only the current projection changes.
func (w *WorldState) MarkStale(now time.Time) {
	for i := range w.Facts {
		f := &w.Facts[i]
		if !f.ValidUntil.IsZero() && !now.Before(f.ValidUntil) && f.Status != FactContradicted && f.Status != FactConflicted {
			f.Status = FactStale
		}
	}
}

// ResolveConflict closes an open conflict with a verified claim already
// present in the world and promotes that claim into the current projection.
func (w *WorldState) ResolveConflict(conflictID, claimID string) error {
	var selected *Claim
	for i := range w.Claims {
		if w.Claims[i].ID == claimID && w.Claims[i].State == ClaimVerified {
			selected = &w.Claims[i]
			break
		}
	}
	if selected == nil {
		return fmt.Errorf("agent: resolution claim %q is not verified", claimID)
	}
	for i := range w.Conflicts {
		conflict := &w.Conflicts[i]
		if conflict.ID != conflictID {
			continue
		}
		if conflict.Resolution != "open" {
			if conflict.ResolvedClaimID == claimID {
				return nil
			}
			return fmt.Errorf("agent: conflict %q already resolved", conflictID)
		}
		if selected.Key != conflict.Key {
			return fmt.Errorf("agent: resolution claim key %q does not match conflict key %q", selected.Key, conflict.Key)
		}
		conflict.Resolution = "resolved"
		conflict.ResolvedClaimID = claimID
		for j := range w.Facts {
			if w.Facts[j].Key == selected.Key {
				w.Facts[j] = Fact{ID: selected.ID, ClaimID: selected.ID, Key: selected.Key, Value: selected.Value,
					Status: FactVerified, ObservedAt: selected.ObservedAt, ValidUntil: selected.ValidUntil,
					CounterpartyID: selected.CounterpartyID}
				return nil
			}
		}
		return nil
	}
	return fmt.Errorf("agent: conflict %q not found", conflictID)
}

func factStatusOf(c Claim) FactStatus {
	switch c.State {
	case ClaimVerified:
		return FactVerified
	case ClaimStale:
		return FactStale
	case ClaimContradicted:
		return FactContradicted
	}
	switch c.Origin {
	case ClaimObserved:
		return FactObserved
	case ClaimDerived:
		return FactDerived
	case ClaimUnknown:
		return FactUnknown
	default:
		return FactAsserted
	}
}

// Upsert merges one incoming fact under conflict-not-overwrite semantics:
//
//   - a new key is appended;
//   - the same value again refreshes status, provenance, and time (whichever
//     source spoke last, they agree);
//   - a DIFFERENT value over an existing verified or conflicted fact marks
//     the fact conflicted rather than silently picking a winner — two
//     verified sources disagreeing is a finding to surface, not a race to
//     lose. The newer value and provenance are kept (the status is the flag;
//     full both-sides conflict records are Phase 8);
//   - a different value over an asserted or stale fact simply replaces it:
//     verification correcting an unconfirmed claim, or fresh knowledge
//     superseding lapsed knowledge, is the system working as intended.
func (w *WorldState) Upsert(f Fact) {
	for i := range w.Facts {
		if w.Facts[i].Key != f.Key {
			continue
		}
		prev := w.Facts[i]
		if !reflect.DeepEqual(prev.Value, f.Value) &&
			(prev.Status == FactVerified || prev.Status == FactConflicted) {
			f.Status = FactConflicted
		}
		w.Facts[i] = f
		return
	}
	w.Facts = append(w.Facts, f)
}

// applyObservation writes a reconciliation's learnings into the world state.
// Both confirmed and refuted observations carry VERIFIED knowledge — a
// confirmation verifies the intended effect, a refutation verifies what was
// found instead; only unknown teaches nothing and writes nothing. Keys are
// walked in sorted order because Output is a map and this runs in the
// workflow body, where iteration order must be replay-stable.
func applyObservation(st *State, action shadway.Action, obs shadway.Observation, at time.Time, sourceID string) error {
	if obs.Status == shadway.ObservationUnknown {
		return nil
	}
	source := obs.Evidence
	if source == "" {
		source = "reconcile:" + action.Name
	}
	for _, key := range slices.Sorted(maps.Keys(obs.Output)) {
		claimID := sourceID + ":claim:" + key
		provenance := []shadway.ProvenanceRef{{Kind: "event", Ref: sourceID}}
		if obs.Evidence != "" {
			provenance = []shadway.ProvenanceRef{{Kind: "evidence", Ref: obs.Evidence}}
		}
		if err := st.World.AddClaim(Claim{
			ID: claimID, Key: key, Value: obs.Output[key], Origin: ClaimObserved, State: ClaimVerified,
			Provenance: provenance, ObservedAt: at,
		}); err != nil {
			return err
		}
		st.World.Verifications = append(st.World.Verifications, VerificationRecord{
			ID: sourceID + ":verification:" + key, ClaimID: claimID,
			Method: shadway.VerificationReadAfterWrite, Outcome: obs.Status,
			Evidence: []string{obs.Evidence}, At: at,
		})
		st.World.Upsert(Fact{
			ID:         claimID,
			ClaimID:    claimID,
			Key:        key,
			Value:      obs.Output[key],
			Status:     FactVerified,
			Source:     source,
			ObservedAt: at,
		})
	}
	return nil
}

// CommitmentDirection distinguishes promises the agent made from promises made
// to it.
type CommitmentDirection string

const (
	CommitmentMade     CommitmentDirection = "made"     // we promised the counterparty
	CommitmentReceived CommitmentDirection = "received" // the counterparty promised us
)

// Commitment is a promise that still binds future behavior: "we told supplier
// B we'd answer by Friday", "supplier A promised a revised quote". Commitments
// are what a multi-week task must not forget while it sleeps; a compiler
// surfaces the active ones every wake regardless of how old the transcript
// entry is. Lifecycle (offered/conditional/discharged) is Phase 8; v1 keeps a
// commitment present while binding and removed when discharged.
type Commitment struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	// Party is the counterparty the promise runs to or from.
	Party     string              `json:"party,omitempty"`
	Direction CommitmentDirection `json:"direction"`
	// By is the deadline the promise carries, if any.
	By             time.Time            `json:"by,omitzero"`
	Status         CommitmentStatus     `json:"status,omitempty"`
	Resolution     CommitmentResolution `json:"resolution,omitempty"`
	CounterpartyID string               `json:"counterparty_id,omitempty"`
	Evidence       []string             `json:"evidence,omitempty"`
	CreatedAt      time.Time            `json:"created_at,omitzero"`
	UpdatedAt      time.Time            `json:"updated_at,omitzero"`
	// Trust is how far the commitment's source can be believed, stamped by the
	// runtime from the event it was recorded from: "runtime" for the task's own
	// executed action, "unverified" for anything an outside party said.
	Trust string `json:"trust,omitempty"`
}

// CommitmentStatus is the closed Phase 8 lifecycle.
type CommitmentStatus string

const (
	CommitmentOffered     CommitmentStatus = "offered"
	CommitmentConditional CommitmentStatus = "conditional"
	CommitmentActive      CommitmentStatus = "active"
	CommitmentDischarged  CommitmentStatus = "discharged"
	CommitmentBreached    CommitmentStatus = "breached"
	CommitmentCanceled    CommitmentStatus = "canceled"
)

type CommitmentResolution string

const (
	CommitmentFulfilled CommitmentResolution = "fulfilled"
	CommitmentReleased  CommitmentResolution = "released"
)

// Transition advances a commitment through the closed lifecycle.
func (c Commitment) Transition(to CommitmentStatus, resolution CommitmentResolution, at time.Time) (Commitment, error) {
	from := c.Status
	if from == "" {
		from = CommitmentActive // checkpoints written before Phase 8
	}
	allowed := map[CommitmentStatus][]CommitmentStatus{
		CommitmentOffered:     {CommitmentConditional, CommitmentActive, CommitmentCanceled},
		CommitmentConditional: {CommitmentActive, CommitmentCanceled, CommitmentBreached},
		CommitmentActive:      {CommitmentDischarged, CommitmentBreached, CommitmentCanceled},
	}
	if !slices.Contains(allowed[from], to) {
		return Commitment{}, fmt.Errorf("agent: invalid commitment transition %s -> %s", from, to)
	}
	if to == CommitmentDischarged {
		if resolution != CommitmentFulfilled && resolution != CommitmentReleased {
			return Commitment{}, fmt.Errorf("agent: discharged commitment requires fulfilled or released resolution")
		}
	} else if resolution != "" {
		return Commitment{}, fmt.Errorf("agent: resolution is only valid when discharging a commitment")
	}
	c.Status, c.Resolution, c.UpdatedAt = to, resolution, at
	return c, nil
}

type CounterpartyKind string

const (
	CounterpartyPerson       CounterpartyKind = "person"
	CounterpartyOrganization CounterpartyKind = "organization"
	CounterpartyUnknown      CounterpartyKind = "unknown"
)

type NegotiationState string

const (
	NegotiationIdentified  NegotiationState = "identified"
	NegotiationContacted   NegotiationState = "contacted"
	NegotiationNegotiating NegotiationState = "negotiating"
	NegotiationAgreed      NegotiationState = "agreed"
	NegotiationDisputed    NegotiationState = "disputed"
	NegotiationClosed      NegotiationState = "closed"
)

type CounterpartyChannel struct {
	Type       string                  `json:"type"`
	Value      string                  `json:"value"`
	VerifiedAt time.Time               `json:"verified_at,omitzero"`
	Provenance []shadway.ProvenanceRef `json:"provenance,omitempty"`
}

type Counterparty struct {
	ID          string                `json:"id"`
	DisplayName string                `json:"display_name,omitempty"`
	Kind        CounterpartyKind      `json:"kind"`
	Channels    []CounterpartyChannel `json:"channels,omitempty"`
	Negotiation NegotiationState      `json:"negotiation"`
	ActorID     string                `json:"actor_id,omitempty"`
}

// TransitionNegotiation advances the relationship state without allowing a
// settled/disputed relationship to silently jump backwards.
func (c Counterparty) TransitionNegotiation(to NegotiationState) (Counterparty, error) {
	allowed := map[NegotiationState][]NegotiationState{
		"":                     {NegotiationIdentified},
		NegotiationIdentified:  {NegotiationContacted, NegotiationClosed},
		NegotiationContacted:   {NegotiationNegotiating, NegotiationAgreed, NegotiationClosed},
		NegotiationNegotiating: {NegotiationAgreed, NegotiationDisputed, NegotiationClosed},
		NegotiationAgreed:      {NegotiationDisputed, NegotiationClosed},
		NegotiationDisputed:    {NegotiationNegotiating, NegotiationClosed},
	}
	if !slices.Contains(allowed[c.Negotiation], to) {
		return Counterparty{}, fmt.Errorf("agent: invalid negotiation transition %s -> %s", c.Negotiation, to)
	}
	c.Negotiation = to
	return c, nil
}

// ContinuationKind is what an open continuation waits for.
type ContinuationKind string

const (
	// ContinuationExternalReply is a wait for the other party to respond on a
	// conversation an outbound message opened (an email reply, a return call).
	ContinuationExternalReply ContinuationKind = "external_reply"
	// ContinuationOperation is a wait for a durable operation to reach a state
	// the parent can act on. Unlike an external reply, nothing outside the
	// runtime satisfies it: the operation's own runtime wakes the task when it
	// terminates or needs the parent. Only a terminal operation status satisfies
	// the wait; a progress or need signal wakes the planner with the wait still
	// open (see the wake policy in the operation runtime).
	ContinuationOperation ContinuationKind = "operation"
	// ContinuationDecision is a wait for a person's answer to a question the
	// job asked (see [Asker]). Only that decision's answer or expiry
	// satisfies it.
	ContinuationDecision ContinuationKind = "decision"
)

// ContinuationStatus is the lifecycle of a continuation.
type ContinuationStatus string

const (
	// ContinuationOpen is a wait that may still be satisfied.
	ContinuationOpen ContinuationStatus = "open"
	// ContinuationSatisfied is a wait an inbound event fulfilled.
	ContinuationSatisfied ContinuationStatus = "satisfied"
	// ContinuationCancelled is a wait that can no longer be satisfied (its cause
	// was refuted, or the run moved on).
	ContinuationCancelled ContinuationStatus = "cancelled"
)

// Continuation is a causal wait: a specific action opened it, and only a
// specific inbound event can satisfy it. It is what makes "waiting for a reply"
// impossible to reach without a sent message, and what keeps an unrelated or
// self-authored inbound from waking a task that is waiting for something else.
type Continuation struct {
	// ID is the continuation's identity, assigned deterministically by the loop
	// so a replay recomputes it. A DirectiveAwait binds to it by this id.
	ID string `json:"id"`
	// CausedBy is the execution event id of the action that opened this wait —
	// the receipt the wait hangs from.
	CausedBy string `json:"caused_by"`
	// Kind and Capability classify the wait and the provider that owns it.
	Kind       ContinuationKind `json:"kind"`
	Capability string           `json:"capability,omitempty"`
	// Correlation is the key an inbound event must carry to satisfy this wait —
	// e.g. "thread:<id>" for a mailbox reply, the same key ingress correlates on.
	Correlation string `json:"correlation"`
	// OutboundMessageID is the provider id of the message that opened the wait,
	// used to recognize (and ignore) the task's own message echoing back.
	OutboundMessageID string `json:"outbound_message_id,omitempty"`
	// OperationID is the operation a [ContinuationOperation] wait hangs from. It
	// matches Correlation's "operation:<id>" and the id in State.Operations, and
	// it is what a runtime wake carries in its payload to satisfy the wait. Empty
	// for every other continuation kind.
	OperationID string `json:"operation_id,omitempty"`
	// Recipient is who the wait is on, for the public waiting_on ("a reply from
	// alex@brightline.example"). Derived from the action's resolved audience.
	Recipient string `json:"recipient,omitempty"`
	// DecisionID is the decision a [ContinuationDecision] wait hangs from, and
	// Subject its headline, which the planner sees so it does not ask again.
	DecisionID string `json:"decision_id,omitempty"`
	Subject    string `json:"subject,omitempty"`
	// OpenedAt is when the action that caused it executed.
	OpenedAt time.Time `json:"opened_at"`
	// Status is the wait's lifecycle; SatisfiedBy is the inbound message id that
	// fulfilled it, when satisfied.
	Status      ContinuationStatus `json:"status"`
	SatisfiedBy string             `json:"satisfied_by,omitempty"`
}

// WorkingState is the model's own small scratch space: the current plan and
// what it is waiting on. It is the ONLY model-writable layer (via
// [Plan.Working]) and is deliberately tiny — a paragraph, not a memory system.
// It exists so the planner's intent survives a three-week sleep in structured
// state instead of being re-derived from a transcript replay.
type WorkingState struct {
	// Plan is the model's current approach in its own words.
	Plan string `json:"plan,omitempty"`
	// AwaitingNote says what the task is parked on, when it parks ("waiting for
	// supplier B's reply to thread T").
	AwaitingNote string `json:"awaiting_note,omitempty"`
}
