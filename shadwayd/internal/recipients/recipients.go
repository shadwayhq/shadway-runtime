// Package recipients verifies Sandbox destination ownership. Challenge delivery
// is an internal acquisition action, never a customer-billable capability send.
package recipients

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"strings"

	"github.com/nyaruka/phonenumbers/v2"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

var (
	ErrPermission          = errors.New("recipients: verified human administrator required")
	ErrDestination         = errors.New("recipients: unsupported destination")
	ErrDeliveryUnavailable = errors.New("recipients: verification delivery is not configured")
	ErrDeliveryUncertain   = errors.New("recipients: verification delivery could not be confirmed")
)

type Actor struct {
	OrgID     string
	UserID    string
	CanManage bool
}

type Delivery struct {
	OrgID       string
	Kind        string
	Destination string
	ChallengeID string
	Secret      string
}

type Sender interface {
	Ready(string) bool
	SendVerification(context.Context, Delivery) error
}
type Store interface {
	ClaimRecipientChallenge(context.Context, storage.RecipientChallengeRequest) (storage.RecipientChallenge, error)
	VerifyRecipient(context.Context, string, string, []byte, string) error
	RevokeVerifiedRecipient(context.Context, string, string, string) error
	ListVerifiedRecipients(context.Context, string) ([]storage.VerifiedRecipient, error)
}

type Service struct {
	store  Store
	sender Sender
	key    []byte
}

func New(store Store, sender Sender, key []byte) (*Service, error) {
	if store == nil || sender == nil || len(key) != 32 {
		return nil, errors.New("recipients: store, sender and 32-byte verification key required")
	}
	return &Service{store: store, sender: sender, key: append([]byte(nil), key...)}, nil
}

func (s *Service) Challenge(ctx context.Context, actor Actor, idempotencyKey, kind, destination string) (storage.RecipientChallenge, error) {
	if !authorized(actor) {
		return storage.RecipientChallenge{}, ErrPermission
	}
	if idempotencyKey == "" || len(idempotencyKey) > 256 {
		return storage.RecipientChallenge{}, errors.New("recipients: idempotency key required")
	}
	if !s.sender.Ready(kind) {
		return storage.RecipientChallenge{}, ErrDeliveryUnavailable
	}
	canonical, err := CanonicalDestination(kind, destination)
	if err != nil {
		return storage.RecipientChallenge{}, err
	}
	identity, _ := json.Marshal([]string{actor.OrgID, idempotencyKey})
	identityHash := sha256.Sum256(identity)
	challengeID := "vch_" + hex.EncodeToString(identityHash[:])
	secret := hex.EncodeToString(s.digest("email-link", challengeID))
	if kind == "phone" {
		secret = fmt.Sprintf("%06d", binary.BigEndian.Uint64(s.digest("phone-otp", challengeID)[:8])%1000000)
	}
	proof := s.digest("proof", actor.OrgID+":"+challengeID+":"+secret)
	challenge, err := s.store.ClaimRecipientChallenge(ctx, storage.RecipientChallengeRequest{OrgID: actor.OrgID, Kind: kind, Destination: canonical, ChallengeID: challengeID, ProofHash: proof})
	if err != nil {
		return storage.RecipientChallenge{}, err
	}
	if !challenge.Fresh {
		return challenge, nil
	}
	if err := s.sender.SendVerification(ctx, Delivery{OrgID: actor.OrgID, Kind: kind, Destination: canonical, ChallengeID: challengeID, Secret: secret}); err != nil {
		return challenge, ErrDeliveryUncertain
	}
	return challenge, nil
}

func (s *Service) Verify(ctx context.Context, actor Actor, challengeID, secret, key string) error {
	if !authorized(actor) {
		return ErrPermission
	}
	if challengeID == "" || len(challengeID) > 128 || len(secret) > 128 {
		return storage.ErrRecipientProof
	}
	proof := s.digest("proof", actor.OrgID+":"+challengeID+":"+secret)
	return s.store.VerifyRecipient(ctx, actor.OrgID, challengeID, proof, key)
}

func (s *Service) Revoke(ctx context.Context, actor Actor, id, key string) error {
	if !authorized(actor) {
		return ErrPermission
	}
	return s.store.RevokeVerifiedRecipient(ctx, actor.OrgID, id, key)
}

func (s *Service) List(ctx context.Context, actor Actor) ([]storage.VerifiedRecipient, error) {
	if !authorized(actor) {
		return nil, ErrPermission
	}
	return s.store.ListVerifiedRecipients(ctx, actor.OrgID)
}

func (s *Service) digest(purpose, value string) []byte {
	mac := hmac.New(sha256.New, s.key)
	_, _ = mac.Write([]byte("shadway:recipient:" + purpose + ":" + value))
	return mac.Sum(nil)
}

func authorized(actor Actor) bool { return actor.OrgID != "" && actor.UserID != "" && actor.CanManage }

// CanonicalDestination never expands aliases or collapses email local parts.
// Telephone validation distinguishes US numbers from other NANP destinations.
func CanonicalDestination(kind, value string) (string, error) {
	value = strings.TrimSpace(value)
	switch kind {
	case "email":
		if len(value) > 254 || strings.ContainsAny(value, "\r\n") {
			return "", ErrDestination
		}
		address, err := mail.ParseAddress(value)
		if err != nil || address.Name != "" || address.Address != value {
			return "", ErrDestination
		}
		at := strings.LastIndexByte(value, '@')
		if at < 1 || !strings.Contains(value[at+1:], ".") {
			return "", ErrDestination
		}
		return value[:at+1] + strings.ToLower(value[at+1:]), nil
	case "phone":
		if len(value) > 64 {
			return "", ErrDestination
		}
		number, err := phonenumbers.Parse(value, "US")
		if err != nil || number.GetExtension() != "" || !phonenumbers.IsValidNumberForRegion(number, "US") || phonenumbers.GetNumberType(number) == phonenumbers.PREMIUM_RATE {
			return "", ErrDestination
		}
		return phonenumbers.Format(number, phonenumbers.E164), nil
	default:
		return "", ErrDestination
	}
}
