package recipients

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type testStore struct {
	request storage.RecipientChallengeRequest
	claimed bool
	calls   int
}

func (s *testStore) ClaimRecipientChallenge(_ context.Context, request storage.RecipientChallengeRequest) (storage.RecipientChallenge, error) {
	s.calls++
	fresh := !s.claimed
	s.claimed = true
	s.request = request
	return storage.RecipientChallenge{ChallengeID: request.ChallengeID, Fresh: fresh}, nil
}
func (s *testStore) VerifyRecipient(_ context.Context, org, id string, proof []byte, key string) error {
	if org != s.request.OrgID || id != s.request.ChallengeID || !bytes.Equal(proof, s.request.ProofHash) {
		return storage.ErrRecipientProof
	}
	return nil
}
func (*testStore) RevokeVerifiedRecipient(context.Context, string, string, string) error { return nil }
func (*testStore) ListVerifiedRecipients(context.Context, string) ([]storage.VerifiedRecipient, error) {
	return nil, nil
}

type testSender struct {
	deliveries []Delivery
	err        error
}

func (s *testSender) SendVerification(_ context.Context, delivery Delivery) error {
	s.deliveries = append(s.deliveries, delivery)
	return s.err
}

func TestUncertainDeliveryDoesNotRedispatchAndKeyRotationKeepsIdentity(t *testing.T) {
	store := &testStore{}
	sender := &testSender{err: errors.New("timeout")}
	service, err := New(store, sender, bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	actor := Actor{OrgID: "org", UserID: "human", CanManage: true}
	first, err := service.Challenge(context.Background(), actor, "key", "phone", "+14155552671")
	if !errors.Is(err, ErrDeliveryUncertain) || !first.Fresh {
		t.Fatalf("uncertain=%+v %v", first, err)
	}
	if len(sender.deliveries) != 1 || len(sender.deliveries[0].Secret) != 6 {
		t.Fatal("OTP was not sent exactly once")
	}
	if err := service.Verify(context.Background(), actor, first.ChallengeID, sender.deliveries[0].Secret, "verify-key"); err != nil {
		t.Fatal(err)
	}
	rotated, err := New(store, sender, bytes.Repeat([]byte{2}, 32))
	if err != nil {
		t.Fatal(err)
	}
	replay, err := rotated.Challenge(context.Background(), actor, "key", "phone", "+14155552671")
	if err != nil || replay.Fresh || replay.ChallengeID != first.ChallengeID || len(sender.deliveries) != 1 {
		t.Fatalf("replay redispatched: %+v %v", replay, err)
	}
}

func TestRecipientMutationsRequireHumanPermissions(t *testing.T) {
	store := &testStore{}
	sender := &testSender{}
	service, err := New(store, sender, bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	cases := []Actor{{OrgID: "org", CanManage: true}, {OrgID: "org", UserID: "human"}, {UserID: "human", CanManage: true}}
	for _, actor := range cases {
		if _, err := service.Challenge(context.Background(), actor, "key", "email", "owner@example.com"); !errors.Is(err, ErrPermission) {
			t.Fatalf("challenge=%v", err)
		}
		if err := service.Verify(context.Background(), actor, "id", "proof", "verify-key"); !errors.Is(err, ErrPermission) {
			t.Fatalf("verify=%v", err)
		}
		if err := service.Revoke(context.Background(), actor, "id", "revoke-key"); !errors.Is(err, ErrPermission) {
			t.Fatalf("revoke=%v", err)
		}
	}
	if store.calls != 0 || len(sender.deliveries) != 0 {
		t.Fatal("unauthorized request reached persistence or provider")
	}
}

func TestCanonicalDestinations(t *testing.T) {
	cases := []struct{ kind, input, want string }{
		{kind: "email", input: "Owner+alias@EXAMPLE.COM", want: "Owner+alias@example.com"},
		{kind: "email", input: "Owner <owner@example.com>"},
		{kind: "email", input: "a@example.com,b@example.com"},
		{kind: "email", input: "a@example.com\r\nBcc:b@example.com"},
		{kind: "phone", input: "(415) 555-2671", want: "+14155552671"},
		{kind: "phone", input: "+14165552671"},
		{kind: "phone", input: "+442079460123"},
		{kind: "phone", input: "+14155552671 ext 1"},
		{kind: "phone", input: "+19005552671"},
	}
	for _, tc := range cases {
		t.Run(tc.kind+tc.input, func(t *testing.T) {
			got, err := CanonicalDestination(tc.kind, tc.input)
			if tc.want == "" {
				if !errors.Is(err, ErrDestination) {
					t.Fatalf("unsupported accepted: %s %v", got, err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got=%s err=%v want=%s", got, err, tc.want)
			}
		})
	}
}

func (*testSender) Ready(string) bool { return true }
