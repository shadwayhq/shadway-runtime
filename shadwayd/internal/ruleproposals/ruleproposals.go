// Package ruleproposals turns a standing policy a person states in a
// conversation ("never call anyone before 9 their time") into a workspace rule
// they can add with one click. The rule is written by the same writer as the
// Rules page and saved through the same rules, so it applies to every job in
// the workspace at once. Only an admin adds a rule; anyone else asks one.
package ruleproposals

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ruleview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ErrAdminOnly is a decision only a workspace admin may make.
var ErrAdminOnly = errors.New("ruleproposals: only an admin can add rules")

// ErrNotYours is a decision on someone else's proposal.
var ErrNotYours = errors.New("ruleproposals: only the person it was proposed to can do that")

// CoveredError is a policy the workspace already has a rule for.
type CoveredError struct {
	// Sentence is the existing rule as it reads.
	Sentence string
}

func (e *CoveredError) Error() string { return "ruleproposals: already covered by " + e.Sentence }

// Service proposes, adds, dismisses and requests rules.
type Service struct {
	store *storage.Store
	rules *service.WorkspaceRules
	now   func() time.Time
}

// New builds the service.
func New(store *storage.Store, rules *service.WorkspaceRules, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{store: store, rules: rules, now: now}
}

// Propose writes sentence as a rule and records it on the reply that offers
// it. The id derives from the reply, so a retried reply finds the proposal
// its first attempt made rather than writing a second. A sentence rules can't
// express returns a *rulewriter.CannotError; one the workspace already has a
// rule for, a *CoveredError.
func (s *Service) Propose(ctx context.Context, p reqctx.Principal, threadID, messageID, sentence string) (storage.RuleProposal, error) {
	id := ids.Derived("rpr", threadID+"|"+messageID, 0)
	if existing, err := s.store.GetRuleProposal(ctx, p.OrgID, p.Mode, id); err == nil {
		return existing, nil
	} else if !errors.Is(err, storage.ErrNotFound) {
		return storage.RuleProposal{}, err
	}
	preview, note, err := s.rules.Write(ctx, p.OrgID, p.Mode, p.HumanUserID, sentence)
	if err != nil {
		return storage.RuleProposal{}, err
	}
	if preview.CoveredBy != "" {
		existing, err := s.rules.Get(ctx, p.OrgID, p.Mode, preview.CoveredBy)
		if err != nil {
			return storage.RuleProposal{}, err
		}
		return storage.RuleProposal{}, &CoveredError{Sentence: existing.Sentence}
	}
	if len(preview.Covers) > 0 {
		note, err = s.coversNote(ctx, p.OrgID, p.Mode, preview.Covers)
		if err != nil {
			return storage.RuleProposal{}, err
		}
	}
	rule := preview.Read.Rule
	rule.ID = ""
	ruleJSON, err := json.Marshal(rule)
	if err != nil {
		return storage.RuleProposal{}, fmt.Errorf("ruleproposals: encode rule: %w", err)
	}
	reading := ruleview.Project(preview.Read, p.Mode)
	reading.Id = ruleID(id)
	readingJSON, err := json.Marshal(reading)
	if err != nil {
		return storage.RuleProposal{}, fmt.Errorf("ruleproposals: encode reading: %w", err)
	}
	return s.store.InsertRuleProposal(ctx, storage.RuleProposal{
		ID: id, OrgID: p.OrgID, Mode: p.Mode, ThreadID: threadID, MessageID: messageID, ProposedBy: p.ActorID,
		Sentence: sentence, Rule: ruleJSON, Reading: readingJSON, Note: note,
	})
}

// coversNote says which saved rules the new one replaces, as the Rules page
// does when a rule is added there.
func (s *Service) coversNote(ctx context.Context, orgID, mode string, covers []string) (string, error) {
	if len(covers) > 1 {
		return fmt.Sprintf("This covers %d rules you have, so adding it removes them.", len(covers)), nil
	}
	covered, err := s.rules.Get(ctx, orgID, mode, covers[0])
	if err != nil {
		return "", err
	}
	return "This covers “" + trimStop(covered.Sentence) + ",” so adding it removes that one.", nil
}

func trimStop(s string) string {
	if n := len(s); n > 0 && s[n-1] == '.' {
		return s[:n-1]
	}
	return s
}

// Add saves a proposal's rule for the whole workspace. Admin only. The rule's
// id derives from the proposal, and it is checked against the workspace as it
// is now (people and teams it names may have changed since it was written);
// the saved rules it covers now are removed in the same transaction.
func (s *Service) Add(ctx context.Context, p reqctx.Principal, id string) (storage.RuleProposal, error) {
	if !admin(p) {
		return storage.RuleProposal{}, ErrAdminOnly
	}
	proposal, err := s.store.GetRuleProposal(ctx, p.OrgID, p.Mode, id)
	if err != nil {
		return storage.RuleProposal{}, err
	}
	if proposal.Status == storage.RuleAdded {
		return proposal, nil
	}
	var rule rules.Rule
	if err := json.Unmarshal(proposal.Rule, &rule); err != nil {
		return storage.RuleProposal{}, fmt.Errorf("ruleproposals: decode rule %s: %w", id, err)
	}
	preview, err := s.rules.Preview(ctx, p.OrgID, p.Mode, rule)
	if err != nil {
		return storage.RuleProposal{}, err
	}
	rule.ID = ruleID(id)
	return s.store.AdoptRuleProposal(ctx, p.OrgID, p.Mode, p.ActorID, id, rule, preview.Covers, rules.Starter(p.OrgID, p.Mode), s.now().UTC())
}

// ruleID is the id a proposal's rule is saved under. It is known before the
// rule exists, so the proposal reads with a real id and a retried add finds
// the rule the first one saved.
func ruleID(proposalID string) string { return ids.Derived("rul", proposalID, 0) }

// Dismiss closes a proposal without adding it: the person it was proposed to
// while it is theirs, or an admin turning down a request.
func (s *Service) Dismiss(ctx context.Context, p reqctx.Principal, id string) (storage.RuleProposal, error) {
	from := []string{storage.RuleProposed}
	if admin(p) {
		from = append(from, storage.RuleRequested)
	} else if err := s.mine(ctx, p, id); err != nil {
		return storage.RuleProposal{}, err
	}
	return s.store.SettleRuleProposal(ctx, p.OrgID, p.Mode, id, storage.RuleDismissed, "", p.ActorID, s.now().UTC(), from...)
}

// Request asks the workspace's admins to add a proposal someone who can't add
// rules was offered. It waits for them on the Rules page.
func (s *Service) Request(ctx context.Context, p reqctx.Principal, id string) (storage.RuleProposal, error) {
	if err := s.mine(ctx, p, id); err != nil {
		return storage.RuleProposal{}, err
	}
	return s.store.SettleRuleProposal(ctx, p.OrgID, p.Mode, id, storage.RuleRequested, "", p.ActorID, s.now().UTC(), storage.RuleProposed)
}

// Requested lists the proposals waiting on an admin. Admin only, since only
// an admin can act on them.
func (s *Service) Requested(ctx context.Context, p reqctx.Principal, limit int32) ([]storage.RuleProposal, error) {
	if !admin(p) {
		return nil, ErrAdminOnly
	}
	return s.store.RequestedRuleProposals(ctx, p.OrgID, p.Mode, limit)
}

// admin is someone who may change the workspace's rules: a workspace admin,
// or an API key, which acts for the whole workspace, as on the Rules
// endpoints.
func admin(p reqctx.Principal) bool { return p.HumanUserID == "" || p.OrgAdmin }

func (s *Service) mine(ctx context.Context, p reqctx.Principal, id string) error {
	proposal, err := s.store.GetRuleProposal(ctx, p.OrgID, p.Mode, id)
	if err != nil {
		return err
	}
	if proposal.ProposedBy != p.ActorID {
		return ErrNotYours
	}
	return nil
}

// View is a proposal as the API returns it.
func View(r storage.RuleProposal) (gen.RuleProposal, error) {
	var reading gen.Rule
	if err := json.Unmarshal(r.Reading, &reading); err != nil {
		return gen.RuleProposal{}, fmt.Errorf("ruleproposals: decode reading %s: %w", r.ID, err)
	}
	return gen.RuleProposal{
		Object: gen.RuleProposalObjectRuleProposal, Id: r.ID, Status: gen.RuleProposalStatus(r.Status),
		Sentence: r.Sentence, Rule: reading, Note: nilEmpty(r.Note), RuleId: nilEmpty(r.RuleID),
		Thread: r.ThreadID, ProposedBy: r.ProposedBy, CreatedAt: r.CreatedAt, DecidedAt: r.DecidedAt,
	}, nil
}

func nilEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
