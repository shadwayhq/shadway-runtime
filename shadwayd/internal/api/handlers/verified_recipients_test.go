package handlers

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipients"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestRecipientHandlersRejectMachineAndUnprivilegedSessions(t *testing.T) {
	server := NewServer(Deps{})
	for _, p := range []reqctx.Principal{{OrgID: "org", APIKeyID: "key", RecipientAdmin: true}, {OrgID: "org", HumanUserID: "user"}} {
		ctx := reqctx.WithPrincipal(context.Background(), p)
		_, listErr := server.ListVerifiedRecipients(ctx, gen.ListVerifiedRecipientsRequestObject{})
		_, challengeErr := server.ChallengeVerifiedRecipient(ctx, gen.ChallengeVerifiedRecipientRequestObject{})
		_, verifyErr := server.VerifyRecipient(ctx, gen.VerifyRecipientRequestObject{})
		_, revokeErr := server.RevokeVerifiedRecipient(ctx, gen.RevokeVerifiedRecipientRequestObject{})
		for _, err := range []error{listErr, challengeErr, verifyErr, revokeErr} {
			var apiErr *apierror.Error
			if !errors.As(err, &apiErr) || apiErr.Code() != apierror.CodeAuthorityLimitExceeded {
				t.Fatalf("permission error=%v", err)
			}
		}
	}
}

type listRecipientsStore struct{ rows []storage.VerifiedRecipient }

func (listRecipientsStore) ClaimRecipientChallenge(context.Context, storage.RecipientChallengeRequest) (storage.RecipientChallenge, error) {
	return storage.RecipientChallenge{}, nil
}
func (listRecipientsStore) VerifyRecipient(context.Context, string, string, []byte, string) error {
	return nil
}
func (listRecipientsStore) RevokeVerifiedRecipient(context.Context, string, string, string) error {
	return nil
}
func (s listRecipientsStore) ListVerifiedRecipients(context.Context, string) ([]storage.VerifiedRecipient, error) {
	return s.rows, nil
}

type nopRecipientSender struct{}

func (nopRecipientSender) Ready(string) bool { return true }
func (nopRecipientSender) SendVerification(context.Context, recipients.Delivery) error {
	return nil
}

func TestListVerifiedRecipientsExposesPendingChallengeID(t *testing.T) {
	now := time.Date(2026, time.September, 22, 12, 0, 0, 0, time.UTC)
	challenge := "challenge_1"
	svc, err := recipients.New(listRecipientsStore{rows: []storage.VerifiedRecipient{
		{CreatedAt: now, ID: "rcp_pending", Kind: "phone", Destination: "+14155552671", Status: "pending", ChallengeID: &challenge, ChallengeExpiresAt: now.Add(10 * time.Minute), AttemptsRemaining: 5},
		{CreatedAt: now.Add(time.Second), ID: "rcp_verified", Kind: "email", Destination: "owner@example.com", Status: "verified", VerifiedAt: &now, ChallengeExpiresAt: now, AttemptsRemaining: 5},
	}}, nopRecipientSender{}, bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	server := NewServer(Deps{Recipients: svc})
	ctx := reqctx.WithPrincipal(context.Background(), reqctx.Principal{OrgID: "org", HumanUserID: "human", RecipientAdmin: true})
	response, err := server.ListVerifiedRecipients(ctx, gen.ListVerifiedRecipientsRequestObject{})
	if err != nil {
		t.Fatal(err)
	}
	list, ok := response.(gen.ListVerifiedRecipients200JSONResponse)
	if !ok || len(list.Data) != 2 {
		t.Fatalf("list=%+v", response)
	}
	if got := list.Data[0].ChallengeId; got == nil || *got != challenge {
		t.Fatalf("pending challenge_id=%v, want %q", got, challenge)
	}
	if got := list.Data[1].ChallengeId; got != nil {
		t.Fatalf("verified challenge_id=%q, want absent", *got)
	}
}
