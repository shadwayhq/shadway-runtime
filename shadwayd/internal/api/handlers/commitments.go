package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// GetCommitment reads one commitment within the caller's organization and mode.
func (s *Server) GetCommitment(ctx context.Context, req gen.GetCommitmentRequestObject) (gen.GetCommitmentResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	commitment, err := s.commitments.Commitment(ctx, p.OrgID, p.Mode, req.CommitmentId)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			return nil, apierror.New(apierror.CodeResourceMissing, "No such commitment.")
		}
		return nil, apierror.Internal(err)
	}
	return gen.GetCommitment200JSONResponse{CommitmentResponseJSONResponse: gen.CommitmentResponseJSONResponse{
		Body: commitmentView(commitment, p.Mode),
	}}, nil
}

// ListMandateCommitments returns a page of one mandate's commitments, newest
// first, optionally narrowed by status.
func (s *Server) ListMandateCommitments(ctx context.Context, req gen.ListMandateCommitmentsRequestObject) (gen.ListMandateCommitmentsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	var statuses []string
	if req.Params.Status != nil {
		statuses = make([]string, len(*req.Params.Status))
		for i, st := range *req.Params.Status {
			statuses[i] = string(st)
		}
	}
	page, err := s.commitments.ListMandateCommitments(ctx, p.OrgID, p.Mode, req.MandateId,
		statuses, resolveLimit(req.Params.Limit), derefStr(req.Params.After))
	if err != nil {
		if errors.Is(err, service.ErrInvalidCursor) {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		return nil, apierror.Internal(err)
	}
	data := make([]gen.Commitment, len(page.Commitments))
	for i, c := range page.Commitments {
		data[i] = commitmentView(c, p.Mode)
	}
	return gen.ListMandateCommitments200JSONResponse{CommitmentListResponseJSONResponse: gen.CommitmentListResponseJSONResponse{
		Body: gen.CommitmentList{Object: gen.CommitmentListObjectList, Data: data, HasMore: page.HasMore, NextCursor: nextCursor(page.NextCursor)},
	}}, nil
}

// commitmentView projects a stored commitment into its public shape. The store
// already mapped the runtime lifecycle onto the contract's status enum; the
// internal counterparty link never enters the row this reads from.
func commitmentView(c storage.Commitment, mode string) gen.Commitment {
	evidence := c.EvidenceIDs
	if evidence == nil {
		evidence = []string{}
	}
	var dueAt *gen.NullableTimestamp
	if c.DueAt != nil {
		t := gen.NullableTimestamp(c.DueAt.UTC())
		dueAt = &t
	}
	return gen.Commitment{
		Id:          c.ID,
		Object:      gen.CommitmentObjectCommitment,
		Mandate:     c.MandateID,
		Description: c.Description,
		Direction:   gen.CommitmentDirection(c.Direction),
		Status:      gen.CommitmentStatus(c.Status),
		Party:       c.PartyID,
		DueAt:       dueAt,
		Evidence:    evidence,
		CreatedBy:   c.CreatedBy,
		CreatedAt:   c.CreatedAt.UTC(),
		UpdatedAt:   c.UpdatedAt.UTC(),
		Livemode:    mode == "live",
		Metadata:    gen.Metadata{},
	}
}
