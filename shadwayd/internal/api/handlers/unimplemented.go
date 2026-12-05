package handlers

// This file is the fallback: a stub for every operation in the contract, each
// returning a not-implemented error. The real Server embeds it, so an operation
// that has not been built yet returns a clean 500 instead of failing to compile
// the interface. As each handler is written, it overrides the stub of the same
// name; when the service is complete, nothing here is reachable. Regenerate the
// list with the awk command in the git history if the contract adds operations.

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
)

// errUnimplemented marks an operation defined in the contract but not yet built.
var errUnimplemented = errors.New("handlers: operation not implemented")

// unimplemented provides a not-implemented stub for every contract operation.
type unimplemented struct{}

func (unimplemented) ListApprovals(_ context.Context, _ gen.ListApprovalsRequestObject) (gen.ListApprovalsResponseObject, error) {
	return nil, errUnimplemented
}

func (unimplemented) GetApproval(_ context.Context, _ gen.GetApprovalRequestObject) (gen.GetApprovalResponseObject, error) {
	return nil, errUnimplemented
}

func (unimplemented) Approve(_ context.Context, _ gen.ApproveRequestObject) (gen.ApproveResponseObject, error) {
	return nil, errUnimplemented
}

func (unimplemented) Reject(_ context.Context, _ gen.RejectRequestObject) (gen.RejectResponseObject, error) {
	return nil, errUnimplemented
}

func (unimplemented) GetCommitment(_ context.Context, _ gen.GetCommitmentRequestObject) (gen.GetCommitmentResponseObject, error) {
	return nil, errUnimplemented
}

func (unimplemented) GetEvidence(_ context.Context, _ gen.GetEvidenceRequestObject) (gen.GetEvidenceResponseObject, error) {
	return nil, errUnimplemented
}

func (unimplemented) ListMandates(_ context.Context, _ gen.ListMandatesRequestObject) (gen.ListMandatesResponseObject, error) {
	return nil, errUnimplemented
}

func (unimplemented) CreateMandate(_ context.Context, _ gen.CreateMandateRequestObject) (gen.CreateMandateResponseObject, error) {
	return nil, errUnimplemented
}

func (unimplemented) GetMandate(_ context.Context, _ gen.GetMandateRequestObject) (gen.GetMandateResponseObject, error) {
	return nil, errUnimplemented
}

func (unimplemented) ListMandateAmendments(_ context.Context, _ gen.ListMandateAmendmentsRequestObject) (gen.ListMandateAmendmentsResponseObject, error) {
	return nil, errUnimplemented
}

func (unimplemented) CreateMandateAmendment(_ context.Context, _ gen.CreateMandateAmendmentRequestObject) (gen.CreateMandateAmendmentResponseObject, error) {
	return nil, errUnimplemented
}

func (unimplemented) CancelMandate(_ context.Context, _ gen.CancelMandateRequestObject) (gen.CancelMandateResponseObject, error) {
	return nil, errUnimplemented
}

func (unimplemented) ListMandateCommitments(_ context.Context, _ gen.ListMandateCommitmentsRequestObject) (gen.ListMandateCommitmentsResponseObject, error) {
	return nil, errUnimplemented
}

func (unimplemented) ListMandateEvents(_ context.Context, _ gen.ListMandateEventsRequestObject) (gen.ListMandateEventsResponseObject, error) {
	return nil, errUnimplemented
}

func (unimplemented) ListMandateEvidence(_ context.Context, _ gen.ListMandateEvidenceRequestObject) (gen.ListMandateEvidenceResponseObject, error) {
	return nil, errUnimplemented
}

func (unimplemented) PauseMandate(_ context.Context, _ gen.PauseMandateRequestObject) (gen.PauseMandateResponseObject, error) {
	return nil, errUnimplemented
}

func (unimplemented) ResumeMandate(_ context.Context, _ gen.ResumeMandateRequestObject) (gen.ResumeMandateResponseObject, error) {
	return nil, errUnimplemented
}
