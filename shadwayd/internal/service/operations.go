package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/secrets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

const maxNeedInputRunes = 10_000

// NeedAnswerer folds a decision on an operation need into its operation, resuming
// or denying any live action parked on it. The service seals the caller's input
// before it crosses this port, so only the ciphertext travels. A deployment with
// no operation runtime leaves it nil, and the answer path then reports the
// capability is unavailable rather than dropping the answer.
type NeedAnswerer interface {
	AnswerNeed(ctx context.Context, needID string, approve bool, actionDigest string, decision, inputCiphertext []byte) error
}

// Operations reads a tenant's durable operations, the actions they invoked, and
// the needs they wait on, and answers those needs. An input value the caller
// supplies is sealed under a need-bound purpose before it reaches storage and is
// read exactly once by the resuming action; only opaque ciphertext is persisted,
// and it never enters a response, the model, the event stream, or the logs.
type Operations struct {
	store    *storage.Store
	cipher   *secrets.Cipher
	answerer NeedAnswerer
}

// NewOperations builds the operation read and answer use-cases. answerer is nil
// in a deployment without an operation runtime; the answer path then fails closed.
func NewOperations(store *storage.Store, cipher *secrets.Cipher, answerer NeedAnswerer) *Operations {
	return &Operations{store: store, cipher: cipher, answerer: answerer}
}

// Operation reads one operation within the authenticated tenant and mode. An
// operation belonging to another tenant reads as absent, so its existence never
// leaks across the boundary.
func (s *Operations) Operation(ctx context.Context, orgID, mode, id string) (storage.Operation, error) {
	op, err := s.store.GetOperation(ctx, id)
	if err != nil {
		return storage.Operation{}, err
	}
	if op.OrgID != orgID || op.Mode != mode {
		return storage.Operation{}, storage.ErrNotFound
	}
	return op, nil
}

// OperationQuery narrows a workspace operation listing.
type OperationQuery struct {
	Statuses []string
	Mandate  string
}

// OperationPage is one cursor page of operations.
type OperationPage struct {
	Operations []storage.Operation
	HasMore    bool
	NextCursor string
}

// ListOperations returns operations newest first within the tenant and mode.
func (s *Operations) ListOperations(ctx context.Context, orgID, mode string, query OperationQuery, limit int, after string) (OperationPage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return OperationPage{}, err
	}
	rows, err := s.store.ListOperations(
		ctx, orgID, mode,
		storage.OperationFilter{Statuses: query.Statuses, Mandate: query.Mandate},
		int32(limit+1), afterCreated, afterID,
	)
	if err != nil {
		return OperationPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(op storage.Operation) (time.Time, string) {
		return op.CreatedAt, op.ID
	})
	return OperationPage{Operations: page, HasMore: hasMore, NextCursor: next}, nil
}

// InvocationPage is one cursor page of an operation's invocations.
type InvocationPage struct {
	Invocations []storage.OperationInvocation
	HasMore     bool
	NextCursor  string
}

// Invocations returns one operation's invocations newest first. The parent
// operation is scoped to the tenant first, so a caller cannot read another
// tenant's invocations by guessing the operation id.
func (s *Operations) Invocations(ctx context.Context, orgID, mode, operationID string, limit int, after string) (InvocationPage, error) {
	if _, err := s.Operation(ctx, orgID, mode, operationID); err != nil {
		return InvocationPage{}, err
	}
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return InvocationPage{}, err
	}
	rows, err := s.store.ListOperationInvocations(ctx, operationID, int32(limit+1), afterCreated, afterID)
	if err != nil {
		return InvocationPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(inv storage.OperationInvocation) (time.Time, string) {
		return inv.CreatedAt, inv.ID
	})
	return InvocationPage{Invocations: page, HasMore: hasMore, NextCursor: next}, nil
}

// OperationNeedPage is one cursor page of an operation's needs.
type OperationNeedPage struct {
	Needs      []storage.OperationNeed
	HasMore    bool
	NextCursor string
}

// Needs returns one operation's needs newest first, after scoping the parent
// operation to the tenant.
func (s *Operations) Needs(ctx context.Context, orgID, mode, operationID string, limit int, after string) (OperationNeedPage, error) {
	if _, err := s.Operation(ctx, orgID, mode, operationID); err != nil {
		return OperationNeedPage{}, err
	}
	afterRequested, afterID, err := decodeAfter(after)
	if err != nil {
		return OperationNeedPage{}, err
	}
	rows, err := s.store.ListOperationNeeds(ctx, operationID, int32(limit+1), afterRequested, afterID)
	if err != nil {
		return OperationNeedPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(need storage.OperationNeed) (time.Time, string) {
		return need.RequestedAt, need.ID
	})
	return OperationNeedPage{Needs: page, HasMore: hasMore, NextCursor: next}, nil
}

// NeedFilter narrows a workspace needs listing.
type NeedFilter struct {
	Statuses  []string
	MandateID string
}

// WorkspaceNeeds returns what a tenant's operations are waiting on, newest
// first: the list a person works through to unblock their jobs.
func (s *Operations) WorkspaceNeeds(ctx context.Context, orgID, mode string, f NeedFilter, limit int, after string) (OperationNeedPage, error) {
	afterRequested, afterID, err := decodeAfter(after)
	if err != nil {
		return OperationNeedPage{}, err
	}
	rows, err := s.store.ListOrgOperationNeeds(ctx, orgID, mode, f.Statuses, f.MandateID, int32(limit+1), afterRequested, afterID)
	if err != nil {
		return OperationNeedPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(need storage.OperationNeed) (time.Time, string) {
		return need.RequestedAt, need.ID
	})
	return OperationNeedPage{Needs: page, HasMore: hasMore, NextCursor: next}, nil
}

// NeedDecision is a person's answer to one operation need. InputValue, when set,
// is the plaintext the operation asked for; the service seals it and never keeps
// or returns it.
type NeedDecision struct {
	Approve      bool
	ActionDigest string
	Decision     map[string]any
	InputValue   string
	// Decider is who is answering. A routed approval need accepts an answer
	// only from the people its route names; the zero value acts for the
	// workspace, like an API key.
	Decider Decider
}

// AnswerNeed resolves a pending need and returns it as it then stands. The need
// is scoped through its parent operation, so a caller can only answer a need in
// its own tenant. A supplied input value is sealed under the need's purpose so
// only the resuming action, holding the same key, can open it once.
func (s *Operations) AnswerNeed(ctx context.Context, orgID, mode, needID string, in NeedDecision) (storage.OperationNeed, error) {
	if s.answerer == nil {
		return storage.OperationNeed{}, &ontology.Error{
			Code: ontology.CodeInvalidState, Msg: "this deployment cannot answer operation needs",
		}
	}
	if utf8.RuneCountInString(in.InputValue) > maxNeedInputRunes {
		return storage.OperationNeed{}, &ontology.Error{
			Code: ontology.CodeInvalidParameter, Param: "input_value",
			Msg: "input must contain at most 10000 characters",
		}
	}
	need, err := s.store.GetOperationNeed(ctx, needID)
	if err != nil {
		return storage.OperationNeed{}, err
	}
	if _, err := s.Operation(ctx, orgID, mode, need.OperationID); err != nil {
		return storage.OperationNeed{}, err
	}
	if need.Kind == storage.NeedApproval {
		route, err := s.store.NeedRoute(ctx, needID)
		switch {
		case err == nil:
			if err := mayDecide(ctx, s.store, orgID, mode, in.Decider, &route); err != nil {
				return storage.OperationNeed{}, err
			}
		case !errors.Is(err, storage.ErrNotFound):
			return storage.OperationNeed{}, err
		}
	}

	// The decision records whether the person approved and who they are,
	// set here from the request, never from the client's decision fields: a
	// driver that acts on an answer (an authority request signs an amendment
	// in the decider's name) reads them from the stored decision.
	fields := make(map[string]any, len(in.Decision)+2)
	for k, v := range in.Decision {
		fields[k] = v
	}
	fields["approved"] = in.Approve
	if in.Decider.ActorID != "" {
		fields["decided_by"] = in.Decider.ActorID
	} else {
		delete(fields, "decided_by")
	}
	decision, err := json.Marshal(fields)
	if err != nil {
		return storage.OperationNeed{}, fmt.Errorf("service: marshal need decision %s: %w", needID, err)
	}

	var ciphertext []byte
	if in.InputValue != "" {
		plaintext := []byte(in.InputValue)
		defer clear(plaintext)
		ciphertext, err = s.cipher.SealFor(secrets.NeedInputPurpose(orgID, mode, needID), plaintext)
		if err != nil {
			return storage.OperationNeed{}, fmt.Errorf("service: encrypt need input %s: %w", needID, err)
		}
	}

	if err := s.answerer.AnswerNeed(ctx, needID, in.Approve, in.ActionDigest, decision, ciphertext); err != nil {
		return storage.OperationNeed{}, err
	}
	// Read the need back so the caller sees the recorded outcome. Answering is
	// idempotent, so a redelivered answer returns the same resolved need.
	answered, err := s.store.GetOperationNeed(ctx, needID)
	if err != nil {
		return storage.OperationNeed{}, err
	}
	return answered, nil
}
