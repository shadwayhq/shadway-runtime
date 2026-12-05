package service

import (
	"context"
	"time"

	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Epistemics is the use-cases behind the read-only epistemic endpoints — a
// case's issues, assertions, and information needs. These records are written
// by the runtime as it works, never through the public API, so this service
// only reads.
type Epistemics struct {
	store *storage.Store
}

// NewEpistemics builds the epistemic read use-cases over a store.
func NewEpistemics(store *storage.Store) *Epistemics { return &Epistemics{store: store} }

// Issue reads one issue within the caller's organization and mode.
func (s *Epistemics) Issue(ctx context.Context, orgID, mode, id string) (agent.Issue, error) {
	return s.store.GetIssue(ctx, id, orgID, mode)
}

// Assertion reads one assertion within the caller's organization and mode.
func (s *Epistemics) Assertion(ctx context.Context, orgID, mode, id string) (agent.Assertion, error) {
	return s.store.GetAssertion(ctx, id, orgID, mode)
}

// InformationNeed reads one need within the caller's organization and mode.
func (s *Epistemics) InformationNeed(ctx context.Context, orgID, mode, id string) (agent.InformationNeed, error) {
	return s.store.GetInformationNeed(ctx, id, orgID, mode)
}

// IssuePage is one page of issues plus whether more follow and the resume cursor.
type IssuePage struct {
	Issues     []agent.Issue
	HasMore    bool
	NextCursor string
}

// ListMandateIssues returns a page of one mandate's issues newest first. An
// unknown mandate id yields an empty page, not an error — the listing is scoped
// to the caller's tenant, so absence and non-existence are indistinguishable.
func (s *Epistemics) ListMandateIssues(ctx context.Context, orgID, mode, mandateID string, limit int, after string) (IssuePage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return IssuePage{}, err
	}
	rows, err := s.store.ListMandateIssues(ctx, orgID, mode, mandateID, int32(limit+1), afterCreated, afterID)
	if err != nil {
		return IssuePage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(i agent.Issue) (time.Time, string) {
		return i.CreatedAt, i.ID
	})
	return IssuePage{Issues: page, HasMore: hasMore, NextCursor: next}, nil
}

// NeedPage is one page of information needs plus pagination.
type NeedPage struct {
	Needs      []agent.InformationNeed
	HasMore    bool
	NextCursor string
}

// ListMandateInformationNeeds returns a page of one mandate's information needs
// newest first. An empty issueID lists them all; a set one narrows to the needs
// that advance that issue. An unknown mandate yields an empty page, not an error.
func (s *Epistemics) ListMandateInformationNeeds(ctx context.Context, orgID, mode, mandateID, issueID string, limit int, after string) (NeedPage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return NeedPage{}, err
	}
	rows, err := s.store.ListMandateInformationNeeds(ctx, orgID, mode, mandateID, issueID, int32(limit+1), afterCreated, afterID)
	if err != nil {
		return NeedPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(n agent.InformationNeed) (time.Time, string) {
		return n.CreatedAt, n.ID
	})
	return NeedPage{Needs: page, HasMore: hasMore, NextCursor: next}, nil
}

// AssertionPage is one page of assertions plus pagination.
type AssertionPage struct {
	Assertions []agent.Assertion
	HasMore    bool
	NextCursor string
}

// ListMandateAssertions returns a page of one mandate's assertions newest first.
func (s *Epistemics) ListMandateAssertions(ctx context.Context, orgID, mode, mandateID string, limit int, after string) (AssertionPage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return AssertionPage{}, err
	}
	rows, err := s.store.ListMandateAssertions(ctx, orgID, mode, mandateID, int32(limit+1), afterCreated, afterID)
	if err != nil {
		return AssertionPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(a agent.Assertion) (time.Time, string) {
		return a.CreatedAt, a.ID
	})
	return AssertionPage{Assertions: page, HasMore: hasMore, NextCursor: next}, nil
}
