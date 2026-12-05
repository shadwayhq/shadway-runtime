package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/epistemic"
	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// The epistemic read model: issues, information needs, and the epistemic view
// of assertions. These methods are the durable backing behind the runtime's
// EpistemicReader/Writer ports. Writes are idempotent upserts keyed by the
// row's derived id; reads are scoped to (org, mode) and ordered oldest-first so
// a working set loads deterministically.

// UpsertIssue writes one issue for a task. A repeat advances only the mutable
// fields (state and the asked/answered links); created_at is kept.
func (s *Store) UpsertIssue(ctx context.Context, orgID, mode, mandateID, taskID string, iss agent.Issue, at time.Time) error {
	err := s.q.UpsertIssue(ctx, sqlcgen.UpsertIssueParams{
		ID: iss.ID, OrgID: orgID, Mode: mode, MandateID: mandateID, TaskID: optional(taskID),
		Question: iss.Question, Class: string(iss.Class), State: string(iss.State),
		AskedOf: optional(iss.AskedOf), AskedEvidenceID: optional(iss.AskedEvidenceID),
		AnsweredEvidenceID: optional(iss.AnsweredEvidenceID), CreatedAt: at,
	})
	if err != nil {
		return fmt.Errorf("storage: upsert issue %s: %w", iss.ID, err)
	}
	return nil
}

// GetIssue reads one issue within an organization and mode.
func (s *Store) GetIssue(ctx context.Context, id, orgID, mode string) (agent.Issue, error) {
	row, err := s.q.GetIssue(ctx, sqlcgen.GetIssueParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return agent.Issue{}, ErrNotFound
	}
	if err != nil {
		return agent.Issue{}, fmt.Errorf("storage: get issue %s: %w", id, err)
	}
	return issueFromRow(row), nil
}

// ListTaskIssues returns a task's issues oldest first.
func (s *Store) ListTaskIssues(ctx context.Context, taskID, orgID, mode string, limit int32) ([]agent.Issue, error) {
	rows, err := s.q.ListTaskIssues(ctx, sqlcgen.ListTaskIssuesParams{TaskID: optional(taskID), OrgID: orgID, Mode: mode, Limit: limit})
	if err != nil {
		return nil, fmt.Errorf("storage: list issues for task %s: %w", taskID, err)
	}
	out := make([]agent.Issue, len(rows))
	for i, row := range rows {
		out[i] = issueFromRow(row)
	}
	return out, nil
}

// ListMandateIssues returns a page of one mandate's issues newest first, for
// the public read API. The cursor is the previous page's last (created_at, id).
func (s *Store) ListMandateIssues(ctx context.Context, orgID, mode, mandateID string, limit int32, afterCreated *time.Time, afterID *string) ([]agent.Issue, error) {
	rows, err := s.q.ListMandateIssues(ctx, sqlcgen.ListMandateIssuesParams{
		OrgID: orgID, Mode: mode, MandateID: mandateID, Limit: limit, AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list issues for mandate %s: %w", mandateID, err)
	}
	out := make([]agent.Issue, len(rows))
	for i, row := range rows {
		out[i] = issueFromRow(row)
	}
	return out, nil
}

// ListMandateAssertions returns a page of one mandate's assertions newest first,
// for the public read API.
func (s *Store) ListMandateAssertions(ctx context.Context, orgID, mode, mandateID string, limit int32, afterCreated *time.Time, afterID *string) ([]agent.Assertion, error) {
	rows, err := s.q.ListMandateAssertions(ctx, sqlcgen.ListMandateAssertionsParams{
		OrgID: orgID, Mode: mode, MandateID: mandateID, Limit: limit, AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list assertions for mandate %s: %w", mandateID, err)
	}
	out := make([]agent.Assertion, len(rows))
	for i, row := range rows {
		out[i] = assertionFromRow(row)
	}
	return out, nil
}

// UpsertInformationNeed writes one need for a task. A repeat advances its
// status, rounds, and constraints.
func (s *Store) UpsertInformationNeed(ctx context.Context, orgID, mode, mandateID, taskID string, need agent.InformationNeed, at time.Time) error {
	err := s.q.UpsertInformationNeed(ctx, sqlcgen.UpsertInformationNeedParams{
		ID: need.ID, OrgID: orgID, Mode: mode, MandateID: mandateID, TaskID: optional(taskID),
		IssueID: optional(need.IssueID), Question: need.Question,
		RequiredClasses: sourceClassStrings(need.RequiredClasses), Domains: domainStrings(need.Domains),
		Disconfirming: need.Disconfirming, Status: string(need.Status), Rounds: int32(need.Rounds), CreatedAt: at,
	})
	if err != nil {
		return fmt.Errorf("storage: upsert information need %s: %w", need.ID, err)
	}
	return nil
}

// GetInformationNeed reads one need within an organization and mode.
func (s *Store) GetInformationNeed(ctx context.Context, id, orgID, mode string) (agent.InformationNeed, error) {
	row, err := s.q.GetInformationNeed(ctx, sqlcgen.GetInformationNeedParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return agent.InformationNeed{}, ErrNotFound
	}
	if err != nil {
		return agent.InformationNeed{}, fmt.Errorf("storage: get information need %s: %w", id, err)
	}
	return needFromRow(row), nil
}

// ListMandateInformationNeeds returns a page of one mandate's needs newest first,
// for the public read API. An empty issueID lists every need; a set one narrows
// to the needs advancing that issue.
func (s *Store) ListMandateInformationNeeds(ctx context.Context, orgID, mode, mandateID, issueID string, limit int32, afterCreated *time.Time, afterID *string) ([]agent.InformationNeed, error) {
	rows, err := s.q.ListMandateInformationNeeds(ctx, sqlcgen.ListMandateInformationNeedsParams{
		OrgID: orgID, Mode: mode, MandateID: mandateID, IssueID: optional(issueID),
		Limit: limit, AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list information needs for mandate %s: %w", mandateID, err)
	}
	out := make([]agent.InformationNeed, len(rows))
	for i, row := range rows {
		out[i] = needFromRow(row)
	}
	return out, nil
}

// ListTaskInformationNeeds returns a task's needs oldest first.
func (s *Store) ListTaskInformationNeeds(ctx context.Context, taskID, orgID, mode string, limit int32) ([]agent.InformationNeed, error) {
	rows, err := s.q.ListTaskInformationNeeds(ctx, sqlcgen.ListTaskInformationNeedsParams{TaskID: optional(taskID), OrgID: orgID, Mode: mode, Limit: limit})
	if err != nil {
		return nil, fmt.Errorf("storage: list information needs for task %s: %w", taskID, err)
	}
	out := make([]agent.InformationNeed, len(rows))
	for i, row := range rows {
		out[i] = needFromRow(row)
	}
	return out, nil
}

// UpsertAssertion writes one assertion with its epistemic columns. The status
// is the runtime's computed verdict; the caller computes it (never the model)
// before calling this.
func (s *Store) UpsertAssertion(ctx context.Context, orgID, mode, mandateID, taskID string, a agent.Assertion) error {
	label := a.Security.Normalized()
	err := s.q.UpsertAssertion(ctx, sqlcgen.UpsertAssertionParams{
		ID: a.ID, OrgID: orgID, Mode: mode, MandateID: mandateID, Statement: a.Statement,
		AssertedByKind: string(a.Kind), AssertedByRef: a.AssertedByRef,
		EvidenceIds: nonNil(a.Supports), Class: string(a.Class), EpistemicStatus: string(a.Status),
		ContradictsEvidenceIds: nonNil(a.Contradicts), IssueID: optional(a.IssueID), TaskID: optional(taskID),
		Confidentiality: string(label.Confidentiality), Readers: nonNil(label.Readers), CreatedAt: a.CreatedAt,
	})
	if err != nil {
		return fmt.Errorf("storage: upsert assertion %s: %w", a.ID, err)
	}
	return nil
}

// GetAssertion reads one assertion within an organization and mode.
func (s *Store) GetAssertion(ctx context.Context, id, orgID, mode string) (agent.Assertion, error) {
	row, err := s.q.GetAssertion(ctx, sqlcgen.GetAssertionParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return agent.Assertion{}, ErrNotFound
	}
	if err != nil {
		return agent.Assertion{}, fmt.Errorf("storage: get assertion %s: %w", id, err)
	}
	return assertionFromRow(row), nil
}

// ListTaskAssertions returns a task's assertions oldest first.
func (s *Store) ListTaskAssertions(ctx context.Context, taskID, orgID, mode string, limit int32) ([]agent.Assertion, error) {
	rows, err := s.q.ListTaskAssertions(ctx, sqlcgen.ListTaskAssertionsParams{TaskID: optional(taskID), OrgID: orgID, Mode: mode, Limit: limit})
	if err != nil {
		return nil, fmt.Errorf("storage: list assertions for task %s: %w", taskID, err)
	}
	out := make([]agent.Assertion, len(rows))
	for i, row := range rows {
		out[i] = assertionFromRow(row)
	}
	return out, nil
}

func issueFromRow(row sqlcgen.Issue) agent.Issue {
	return agent.Issue{
		ID: row.ID, MandateID: row.MandateID, Question: row.Question, Class: agent.ClaimClass(row.Class),
		State: agent.IssueState(row.State), AskedOf: deref(row.AskedOf),
		AskedEvidenceID: deref(row.AskedEvidenceID), AnsweredEvidenceID: deref(row.AnsweredEvidenceID),
		CreatedAt: row.CreatedAt,
	}
}

func needFromRow(row sqlcgen.InformationNeed) agent.InformationNeed {
	return agent.InformationNeed{
		ID: row.ID, MandateID: row.MandateID, Question: row.Question, IssueID: deref(row.IssueID),
		RequiredClasses: sourceClasses(row.RequiredClasses), Domains: domains(row.Domains),
		Disconfirming: row.Disconfirming, Status: agent.NeedStatus(row.Status), Rounds: int(row.Rounds),
		CreatedAt: row.CreatedAt,
	}
}

func assertionFromRow(row sqlcgen.Assertion) agent.Assertion {
	return agent.Assertion{
		ID: row.ID, MandateID: row.MandateID, Statement: row.Statement, Class: agent.ClaimClass(row.Class),
		Kind: agent.AssertionKind(row.AssertedByKind), AssertedByRef: row.AssertedByRef,
		Status: agent.EpistemicStatus(row.EpistemicStatus), Supports: row.EvidenceIds,
		Contradicts: row.ContradictsEvidenceIds, IssueID: deref(row.IssueID),
		Security: shadway.SecurityLabel{
			Confidentiality: shadway.Confidentiality(row.Confidentiality),
			Readers:         row.Readers,
		}.Normalized(),
		CreatedAt: row.CreatedAt,
	}
}

func sourceClassStrings(cs []epistemic.SourceClass) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = string(c)
	}
	return out
}

func sourceClasses(ss []string) []epistemic.SourceClass {
	if len(ss) == 0 {
		return nil
	}
	out := make([]epistemic.SourceClass, len(ss))
	for i, s := range ss {
		out[i] = epistemic.SourceClass(s)
	}
	return out
}

func domainStrings(ds []source.InformationDomain) []string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = string(d)
	}
	return out
}

func domains(ss []string) []source.InformationDomain {
	if len(ss) == 0 {
		return nil
	}
	out := make([]source.InformationDomain, len(ss))
	for i, s := range ss {
		out[i] = source.InformationDomain(s)
	}
	return out
}
