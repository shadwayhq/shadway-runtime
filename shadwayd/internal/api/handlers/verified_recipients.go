package handlers

import (
	"context"
	"errors"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/cursor"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipients"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func (s *Server) recipientActor(ctx context.Context) (recipients.Actor, error) {
	p, err := principal(ctx)
	if err != nil {
		return recipients.Actor{}, err
	}
	if p.HumanUserID == "" || !p.RecipientAdmin {
		return recipients.Actor{}, recipientError(recipients.ErrPermission)
	}
	if s.recipients == nil {
		return recipients.Actor{}, recipientError(recipients.ErrDeliveryUnavailable)
	}
	return recipients.Actor{OrgID: p.OrgID, UserID: p.HumanUserID, CanManage: p.RecipientAdmin}, nil
}

func (s *Server) ListVerifiedRecipients(ctx context.Context, req gen.ListVerifiedRecipientsRequestObject) (gen.ListVerifiedRecipientsResponseObject, error) {
	actor, err := s.recipientActor(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.recipients.List(ctx, actor)
	if err != nil {
		return nil, recipientError(err)
	}
	// The registry is bounded at seven active entries. Paginate its stable
	// creation order without another query or exposing revoked destinations.
	if after := derefStr(req.Params.After); after != "" {
		createdAt, id, err := cursor.Decode(after)
		if err != nil {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		start := 0
		for start < len(rows) && (rows[start].CreatedAt.Before(createdAt) || (rows[start].CreatedAt.Equal(createdAt) && rows[start].ID <= id)) {
			start++
		}
		rows = rows[start:]
	}
	limit := resolveLimit(req.Params.Limit)
	hasMore := len(rows) > limit
	var next *string
	if hasMore {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		value := cursor.Encode(last.CreatedAt, last.ID)
		next = &value
	}
	data := make([]gen.VerifiedRecipient, 0, len(rows))
	for _, row := range rows {
		data = append(data, gen.VerifiedRecipient{Id: row.ID, Kind: gen.VerifiedRecipientKind(row.Kind), Destination: row.Destination, Status: gen.VerifiedRecipientStatus(row.Status), VerifiedAt: row.VerifiedAt, ChallengeExpiresAt: row.ChallengeExpiresAt, AttemptsRemaining: row.AttemptsRemaining, ChallengeId: row.ChallengeID})
	}
	return gen.ListVerifiedRecipients200JSONResponse{Data: data, HasMore: hasMore, NextCursor: next}, nil
}

func (s *Server) ChallengeVerifiedRecipient(ctx context.Context, req gen.ChallengeVerifiedRecipientRequestObject) (gen.ChallengeVerifiedRecipientResponseObject, error) {
	actor, err := s.recipientActor(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, apierror.New(apierror.CodeMissingParameter, "A destination is required.")
	}
	challenge, err := s.recipients.Challenge(ctx, actor, req.Params.IdempotencyKey, string(req.Body.Kind), req.Body.Destination)
	status := gen.RecipientChallengeStatus("delivery_requested")
	if errors.Is(err, recipients.ErrDeliveryUncertain) {
		status = "delivery_unconfirmed"
	} else if err != nil {
		return nil, recipientError(err)
	} else if !challenge.Fresh {
		status = "previously_requested"
	}
	return gen.ChallengeVerifiedRecipient202JSONResponse{Id: challenge.ChallengeID, ExpiresAt: challenge.ExpiresAt, Status: status}, nil
}

func (s *Server) VerifyRecipient(ctx context.Context, req gen.VerifyRecipientRequestObject) (gen.VerifyRecipientResponseObject, error) {
	actor, err := s.recipientActor(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil || req.Body.Code == nil {
		return nil, apierror.New(apierror.CodeMissingParameter, "A verification code is required.")
	}
	if err := s.recipients.Verify(ctx, actor, req.Id, *req.Body.Code, req.Params.IdempotencyKey); err != nil {
		return nil, recipientError(err)
	}
	return gen.VerifyRecipient204Response{}, nil
}

func (s *Server) RevokeVerifiedRecipient(ctx context.Context, req gen.RevokeVerifiedRecipientRequestObject) (gen.RevokeVerifiedRecipientResponseObject, error) {
	actor, err := s.recipientActor(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.recipients.Revoke(ctx, actor, req.Id, req.Params.IdempotencyKey); err != nil {
		return nil, recipientError(err)
	}
	return gen.RevokeVerifiedRecipient204Response{}, nil
}

func recipientError(err error) error {
	switch {
	case errors.Is(err, recipients.ErrPermission):
		return apierror.New(apierror.CodeAuthorityLimitExceeded, "A verified human session with recipient-management permission is required.")
	case errors.Is(err, recipients.ErrDestination):
		return apierror.New(apierror.CodeInvalidParameter, "Use one email address or a standard US telephone number.").WithParam("destination")
	case errors.Is(err, recipients.ErrDeliveryUnavailable):
		return apierror.New(apierror.CodeCapabilityUnavailable, "Verification delivery is not available for this destination type.")
	case errors.Is(err, storage.ErrRecipientProof):
		return apierror.New(apierror.CodeInvalidParameter, "This verification code is invalid, expired, revoked, or has no attempts remaining.").WithParam("code")
	case errors.Is(err, storage.ErrRecipientLimit):
		return apierror.New(apierror.CodeRateLimited, "The recipient or verification delivery limit has been reached.")
	case errors.Is(err, storage.ErrBillingCommandConflict):
		return apierror.New(apierror.CodeIdempotencyKeyReused, "This idempotency key was already used for a different destination.")
	case errors.Is(err, storage.ErrNotFound):
		return apierror.New(apierror.CodeResourceMissing, "No such verified recipient.")
	default:
		return apierror.Internal(err)
	}
}
