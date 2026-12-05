package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/cursor"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/workspacelimits"
)

const (
	// suggestionWindow is how far back suggestions look for clean approvals.
	suggestionWindow = 30 * 24 * time.Hour
	// suggestionMinimum is how many clean approvals of one kind make a
	// suggestion worth a person's attention.
	suggestionMinimum = 3
	maxFeedbackNote   = 2000
)

// Autonomy scopes.
const (
	ScopeWorkspace = "workspace"
	ScopeMandate   = "mandate"
)

// Autonomy owns sentence rules: a workspace's defaults, the rules signed into
// each mandate, suggestions to ask less, and "this should have asked me".
// Changing a mandate's rules is always a signed amendment through Mandates;
// nothing here widens a running mandate on its own.
type Autonomy struct {
	store    *storage.Store
	mandates *Mandates
	clock    shadway.Clock
}

// NewAutonomy builds the autonomy use-cases. mandates signs amendments.
func NewAutonomy(store *storage.Store, mandates *Mandates, clock shadway.Clock) *Autonomy {
	return &Autonomy{store: store, mandates: mandates, clock: clock}
}

// RuleView is one rule as the API shows it.
type RuleView struct {
	Rule      shadway.AutonomyRule
	Currency  string
	Scope     string
	MandateID string
	Sentence  string
}

// RulePage is one cursor page of rules.
type RulePage struct {
	Rules      []RuleView
	HasMore    bool
	NextCursor string
}

// MandateRules returns the rules signed into a mandate's current authority.
func (s *Autonomy) MandateRules(ctx context.Context, orgID, mode, mandateID string, limit int, after string) (RulePage, error) {
	authority, _, err := s.mandateAuthority(ctx, orgID, mode, mandateID)
	if err != nil {
		return RulePage{}, err
	}
	return pageRules(mandateRuleViews(authority, mandateID), limit, after)
}

func mandateRuleViews(a gen.Authority, mandateID string) []RuleView {
	if a.Approval == nil || a.Approval.Autonomy == nil {
		return nil
	}
	out := make([]RuleView, 0, len(*a.Approval.Autonomy))
	for i, spec := range *a.Approval.Autonomy {
		rule, currency, err := ontology.CompileAutonomyRule(spec, fmt.Sprintf("autonomy[%d]", i))
		if err != nil {
			// Stored authority compiled when it was signed; a rule that no
			// longer does is skipped rather than failing the whole read.
			continue
		}
		out = append(out, ruleView(rule, currency, ScopeMandate, mandateID))
	}
	return out
}

// Preview is what a rule says and covers, without saving it.
type Preview struct {
	Sentence  string
	Scope     string
	MandateID string
	Covers    []string
	Overlaps  []string
	Widens    bool
}

// overlaps lists existing rules naming any of the same actions.
func overlaps(rule shadway.AutonomyRule, existing []RuleView) []string {
	var out []string
	for _, r := range existing {
		if r.Rule.Covers(rule.Action) || rule.Covers(r.Rule.Action) {
			out = append(out, r.Rule.ID)
		}
	}
	return out
}

// previewMandateRule shows a rule in plain words and what it would cover in
// one mandate.
func (s *Autonomy) previewMandateRule(ctx context.Context, orgID, mode, mandateID string, spec gen.AutonomyRuleSpec) (Preview, error) {
	rule, currency, err := ontology.CompileAutonomyRule(spec, "rule")
	if err != nil {
		return Preview{}, err
	}
	authority, signed, err := s.mandateAuthority(ctx, orgID, mode, mandateID)
	if err != nil {
		return Preview{}, err
	}
	var covers []string
	for _, allow := range signed.Allow {
		if allow.Action != "" && rule.Covers(allow.Action) && !slices.Contains(covers, allow.Action) {
			covers = append(covers, allow.Action)
		}
	}
	slices.Sort(covers)
	return Preview{
		Sentence: workspacelimits.Sentence(rule, currency), Scope: ScopeMandate, MandateID: mandateID,
		Covers: covers, Overlaps: overlaps(rule, mandateRuleViews(authority, mandateID)),
		Widens: rule.Effect == shadway.AutonomyRun,
	}, nil
}

// AddMandateRule signs one more rule into a mandate as an amendment.
func (s *Autonomy) AddMandateRule(ctx context.Context, orgID, mode, actorID, mandateID string, spec gen.AutonomyRuleSpec, expectedVersion int, reason string) (storage.Amendment, error) {
	if _, _, err := ontology.CompileAutonomyRule(spec, "rule"); err != nil {
		return storage.Amendment{}, err
	}
	authority, _, err := s.mandateAuthority(ctx, orgID, mode, mandateID)
	if err != nil {
		return storage.Amendment{}, err
	}
	approval := gen.ApprovalAuthority{}
	if authority.Approval != nil {
		approval = *authority.Approval
	}
	var rules []gen.AutonomyRuleSpec
	if approval.Autonomy != nil {
		rules = slices.Clone(*approval.Autonomy)
	}
	// Keep a caller's id only while it is unique in the mandate.
	if spec.Id == nil || slices.ContainsFunc(rules, func(r gen.AutonomyRuleSpec) bool { return r.Id != nil && *r.Id == *spec.Id }) {
		id := ids.New("aur")
		spec.Id = &id
	}
	rules = append(rules, spec)
	approval.Autonomy = &rules
	authority.Approval = &approval
	return s.mandates.CreateMandateAmendment(ctx, orgID, mode, actorID, mandateID, NewMandateAmendment{
		Authority: authority, Reason: reason, ExpectedVersion: expectedVersion,
	})
}

// mandateAuthority reads a mandate's stored public authority and its signed
// document, scoped to the tenant and mode.
func (s *Autonomy) mandateAuthority(ctx context.Context, orgID, mode, mandateID string) (gen.Authority, shadway.Mandate, error) {
	head, err := s.store.GetMandate(ctx, mandateID, orgID, mode)
	if err != nil {
		return gen.Authority{}, shadway.Mandate{}, err
	}
	var authority gen.Authority
	if len(head.Authority) > 0 {
		if err := json.Unmarshal(head.Authority, &authority); err != nil {
			return gen.Authority{}, shadway.Mandate{}, fmt.Errorf("service: decode authority of %s: %w", mandateID, err)
		}
	}
	task, err := s.store.LoadMandateForTask(ctx, mandateID)
	if err != nil {
		return gen.Authority{}, shadway.Mandate{}, err
	}
	var signed shadway.Mandate
	if err := json.Unmarshal(task.SignedDocument, &signed); err != nil {
		return gen.Authority{}, shadway.Mandate{}, fmt.Errorf("service: decode signed mandate %s: %w", mandateID, err)
	}
	return authority, signed, nil
}

// Suggestion is a "raise the limit?" offer built from clean approvals.
type Suggestion struct {
	Action       string
	Counterparty string
	Band         *gen.AutonomyAmountRange
	Approvals    int
	Sentence     string
	Rule         shadway.AutonomyRule
	Currency     string
	MandateID    string
}

// SuggestionPage is one page of suggestions.
type SuggestionPage struct {
	Suggestions []Suggestion
	HasMore     bool
	NextCursor  string
}

// bandCeilings are the upper bounds of the value bands, in minor units.
var bandCeilings = []int64{10_000, 100_000, 1_000_000}

// Suggestions finds actions people keep approving as asked and suggests a
// run rule for each kind: the same action, to a counterparty the person has
// dealt with (a known recipient, or nobody outside), up to its value band.
// Kinds a run rule already covers are left out.
func (s *Autonomy) Suggestions(ctx context.Context, orgID, mode, mandateID string, limit int, after string) (SuggestionPage, error) {
	offset, err := decodeOffset(after)
	if err != nil {
		return SuggestionPage{}, err
	}
	var existing []RuleView
	currency := workspacelimits.DefaultCurrency
	if mandateID != "" {
		authority, _, err := s.mandateAuthority(ctx, orgID, mode, mandateID)
		if err != nil {
			return SuggestionPage{}, err
		}
		existing = mandateRuleViews(authority, mandateID)
		if authority.Spend != nil {
			currency = strings.ToLower(authority.Spend.Maximum.Currency)
		}
	} else {
		// A workspace's rules only ever ask; it has no run rules for a
		// suggestion to be covered by.
		if limits, err := s.store.WorkspaceLimits(ctx, orgID); err == nil {
			currency = limits.Currency
		} else if !errors.Is(err, storage.ErrNotFound) {
			return SuggestionPage{}, err
		}
	}
	groups, err := s.store.CleanApprovalGroups(ctx, orgID, mode, mandateID, s.clock.Now().UTC().Add(-suggestionWindow), suggestionMinimum)
	if err != nil {
		return SuggestionPage{}, err
	}
	var all []Suggestion
	for _, g := range groups {
		sug := suggestionFor(g, currency, mandateID)
		if coveredByRun(sug.Rule, existing) {
			continue
		}
		all = append(all, sug)
	}
	if offset > len(all) {
		offset = len(all)
	}
	end := min(offset+limit, len(all))
	page := SuggestionPage{Suggestions: all[offset:end], HasMore: end < len(all)}
	if page.HasMore {
		page.NextCursor = encodeOffset(end)
	}
	return page, nil
}

func suggestionFor(g storage.ApprovalGroup, currency, mandateID string) Suggestion {
	rule := shadway.AutonomyRule{Effect: shadway.AutonomyRun, Action: g.Action}
	who := "internal"
	rule.Recipients = []shadway.RecipientClass{shadway.RecipientInternal}
	if g.Counterparty != "" {
		who = "known"
		rule.Recipients = []shadway.RecipientClass{shadway.RecipientKnown}
	}
	sug := Suggestion{Action: g.Action, Counterparty: g.Counterparty, Approvals: g.Approved, Currency: currency, MandateID: mandateID}
	if g.Band >= 0 {
		ceiling := g.MaxAmount
		if g.Band < len(bandCeilings) {
			ceiling = bandCeilings[g.Band]
		}
		var floor int64
		if g.Band > 0 && g.Band <= len(bandCeilings) {
			floor = bandCeilings[g.Band-1]
		}
		rule.MaxAmountMinor = &ceiling
		sug.Band = &gen.AutonomyAmountRange{Minimum: &floor, Maximum: &ceiling, Currency: currency}
	}
	sug.Rule = rule
	var b strings.Builder
	b.WriteString("Let Shadway use " + g.Action + " for " + who + " recipients")
	if rule.MaxAmountMinor != nil {
		b.WriteString(" up to " + workspacelimits.FormatMoney(*rule.MaxAmountMinor, currency))
	}
	b.WriteString(" without asking? You approved " + strconv.Itoa(g.Approved) + " like this")
	if g.Counterparty != "" {
		b.WriteString(" for " + g.Counterparty)
	}
	b.WriteString(" in the last 30 days and rejected none.")
	sug.Sentence = b.String()
	return sug
}

// coveredByRun reports whether an existing run rule already lets the
// suggested rule's actions run at least as widely.
func coveredByRun(suggested shadway.AutonomyRule, existing []RuleView) bool {
	for _, r := range existing {
		rule := r.Rule
		if rule.Effect != shadway.AutonomyRun || !rule.Covers(suggested.Action) {
			continue
		}
		if len(rule.ContentTypes) > 0 || rule.MinAmountMinor != nil {
			continue
		}
		if len(rule.Recipients) > 0 && !slices.ContainsFunc(suggested.Recipients, func(c shadway.RecipientClass) bool {
			return slices.Contains(rule.Recipients, c)
		}) {
			continue
		}
		if rule.MaxAmountMinor != nil && (suggested.MaxAmountMinor == nil || *rule.MaxAmountMinor < *suggested.MaxAmountMinor) {
			continue
		}
		return true
	}
	return false
}

// FeedbackRequest is "this should have asked me" on one executed action.
type FeedbackRequest struct {
	MandateID       string
	EventID         string
	Note            string
	Apply           bool
	ExpectedVersion int
}

// FeedbackResult is recorded feedback, the tightening rule it offers, and the
// amendment that signed it when the person applied it.
type FeedbackResult struct {
	Feedback  storage.AutonomyFeedback
	Preview   Preview
	Amendment *storage.Amendment
}

// Feedback records that an action should have asked first. It offers an ask
// rule for that action on the mandate, signs it when asked to, and files an
// eval case so no later classifier change lets the same action run unasked.
// Tightening only: the rule it offers never lets anything run.
func (s *Autonomy) Feedback(ctx context.Context, orgID, mode, actorID string, in FeedbackRequest) (FeedbackResult, error) {
	in.Note = strings.TrimSpace(in.Note)
	if utf8.RuneCountInString(in.Note) > maxFeedbackNote {
		return FeedbackResult{}, &ontology.Error{Code: ontology.CodeInvalidParameter, Param: "note", Msg: "note must contain at most 2000 characters"}
	}
	if in.Apply && in.ExpectedVersion < 1 {
		return FeedbackResult{}, &ontology.Error{Code: ontology.CodeInvalidParameter, Param: "expected_version", Msg: "expected_version is required to apply the rule"}
	}
	authority, _, err := s.mandateAuthority(ctx, orgID, mode, in.MandateID)
	if err != nil {
		return FeedbackResult{}, err
	}
	event, err := s.store.GetMandateEvent(ctx, in.EventID, orgID, mode)
	if errors.Is(err, storage.ErrNotFound) || (err == nil && event.MandateID != in.MandateID) {
		return FeedbackResult{}, &ontology.Error{Code: ontology.CodeInvalidParameter, Param: "event", Msg: "no such event on this mandate"}
	}
	if err != nil {
		return FeedbackResult{}, err
	}
	action, execution, ok := executedAction(event)
	if !ok {
		return FeedbackResult{}, &ontology.Error{Code: ontology.CodeInvalidParameter, Param: "event", Msg: "the event is not an action that ran"}
	}

	rule := shadway.AutonomyRule{ID: ids.New("aur"), Effect: shadway.AutonomyAsk, Action: action}
	spec := ontology.AutonomySpecView(rule, "")
	preview, err := s.previewMandateRule(ctx, orgID, mode, in.MandateID, spec)
	if err != nil {
		return FeedbackResult{}, err
	}
	var inForce []gen.AutonomyRuleSpec
	if authority.Approval != nil && authority.Approval.Autonomy != nil {
		inForce = *authority.Approval.Autonomy
	}
	evalCase, err := json.Marshal(map[string]any{
		"version": 1, "source": "autonomy_feedback", "expected": "ask",
		"action": action, "execution": execution, "mandate": in.MandateID, "event": in.EventID,
		"mode": mode, "note": nilIfEmpty(in.Note), "rules_in_force": nonNilSpecs(inForce),
		"recorded_at": s.clock.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return FeedbackResult{}, fmt.Errorf("service: encode eval case: %w", err)
	}
	feedback, created, err := s.store.RecordAutonomyFeedback(ctx, storage.NewAutonomyFeedback{
		OrgID: orgID, Mode: mode, MandateID: in.MandateID, EventID: in.EventID, Action: action,
		Note: in.Note, Rule: rule, By: actorID, EvalCase: evalCase,
	})
	if err != nil {
		return FeedbackResult{}, err
	}
	result := FeedbackResult{Feedback: feedback, Preview: preview}
	if !in.Apply || (!created && feedback.AmendmentID != "") {
		return result, nil
	}
	amendment, err := s.AddMandateRule(ctx, orgID, mode, actorID, in.MandateID,
		ontology.AutonomySpecView(feedback.Rule, ""), in.ExpectedVersion, "This should have asked first: "+action)
	if err != nil {
		return FeedbackResult{}, err
	}
	if err := s.store.SetAutonomyFeedbackAmendment(ctx, feedback.ID, amendment.ID); err != nil {
		return FeedbackResult{}, err
	}
	result.Feedback.AmendmentID = amendment.ID
	result.Amendment = &amendment
	return result, nil
}

// executedAction reads the action name and execution id from an execution
// event. Only an action that started or completed ran.
func executedAction(e storage.MandateEvent) (action, execution string, ok bool) {
	if e.Type != "capability.execution_completed" && e.Type != "capability.execution_started" {
		return "", "", false
	}
	var data gen.CapabilityExecutionEventData
	if err := json.Unmarshal(e.Data, &data); err != nil || data.Execution.Capability == "" {
		return "", "", false
	}
	return data.Execution.Capability, data.Execution.Id, true
}

func ruleView(r shadway.AutonomyRule, currency, scope, mandateID string) RuleView {
	return RuleView{Rule: r, Currency: currency, Scope: scope, MandateID: mandateID, Sentence: workspacelimits.Sentence(r, currency)}
}

// pageRules pages an in-memory rule list; there are at most a few hundred.
func pageRules(rules []RuleView, limit int, after string) (RulePage, error) {
	offset, err := decodeOffset(after)
	if err != nil {
		return RulePage{}, err
	}
	if offset > len(rules) {
		offset = len(rules)
	}
	end := min(offset+limit, len(rules))
	page := RulePage{Rules: rules[offset:end], HasMore: end < len(rules)}
	if page.HasMore {
		page.NextCursor = encodeOffset(end)
	}
	return page, nil
}

// encodeOffset and decodeOffset carry a position in a computed list through
// the contract's opaque cursor.
func encodeOffset(n int) string {
	return cursor.Encode(time.Unix(int64(n), 0).UTC(), "offset")
}

func decodeOffset(after string) (int, error) {
	if after == "" {
		return 0, nil
	}
	at, id, err := cursor.Decode(after)
	if err != nil || id != "offset" || at.Unix() < 0 {
		return 0, fmt.Errorf("%w: not a list position", ErrInvalidCursor)
	}
	return int(at.Unix()), nil
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nonNilSpecs(s []gen.AutonomyRuleSpec) []gen.AutonomyRuleSpec {
	if s == nil {
		return []gen.AutonomyRuleSpec{}
	}
	return s
}
