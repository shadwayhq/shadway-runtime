package storage

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

var (
	ErrRecipientLimit = errors.New("storage: recipient verification limit reached")
	ErrRecipientProof = errors.New("storage: invalid or expired recipient verification")
)

type RecipientChallengeRequest struct {
	OrgID       string
	Kind        string
	Destination string
	ChallengeID string
	ProofHash   []byte
}

type RecipientChallenge struct {
	ChallengeID string
	ExpiresAt   time.Time
	Fresh       bool
}

// ClaimRecipientChallenge durably budgets a verification delivery before sending.
// The human-authorized service must canonicalize the destination, validate US
// telephone ownership scope, and derive a keyed proof hash. A replay never grants
// permission to redeliver, including after revocation or replacement challenges.
func (s *Store) ClaimRecipientChallenge(ctx context.Context, request RecipientChallengeRequest) (RecipientChallenge, error) {
	if request.OrgID == "" || request.Destination == "" || request.ChallengeID == "" || len(request.ProofHash) != 32 || (request.Kind != "email" && request.Kind != "phone") {
		return RecipientChallenge{}, ErrRecipientProof
	}
	payload, err := json.Marshal(struct {
		Kind        string `json:"kind"`
		Destination string `json:"destination"`
	}{Kind: request.Kind, Destination: request.Destination})
	if err != nil {
		return RecipientChallenge{}, err
	}
	var result RecipientChallenge
	err = s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.LockRecipientOrganization(ctx, request.OrgID); err != nil {
			return err
		}
		command, fresh, err := claimBillingCommand(ctx, q, request.OrgID, "recipient_verification", request.ChallengeID, payload)
		if err != nil {
			return err
		}
		result = RecipientChallenge{ChallengeID: request.ChallengeID, ExpiresAt: command.CreatedAt.Add(10 * time.Minute), Fresh: fresh}
		if !fresh {
			return nil
		}
		now, err := q.AdmissionDatabaseTime(ctx)
		if err != nil {
			return err
		}
		day := billingplan.DayStart(now)
		existing, err := q.GetRecipientDestination(ctx, sqlcgen.GetRecipientDestinationParams{OrgID: request.OrgID, Kind: request.Kind, Destination: request.Destination})
		found := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		counts, err := q.GetRecipientLimits(ctx, sqlcgen.GetRecipientLimitsParams{OrgID: request.OrgID, Kind: request.Kind, DeliveryDay: day})
		if err != nil {
			return err
		}
		if ((!found || existing.Status == "revoked") && counts.Active >= recipientCap(request.Kind)) || counts.Deliveries >= 10 || (found && existing.DeliveryDay.Equal(day) && existing.Deliveries >= 3) {
			return ErrRecipientLimit
		}
		return q.CreateRecipientChallenge(ctx, sqlcgen.CreateRecipientChallengeParams{ID: ids.New("vrc"), OrgID: request.OrgID, Kind: request.Kind, Destination: request.Destination, ChallengeID: request.ChallengeID, ProofHash: request.ProofHash, ChallengeExpiresAt: result.ExpiresAt, DeliveryDay: day})
	})
	if err != nil {
		return RecipientChallenge{}, err
	}
	return result, nil
}

// VerifyRecipient commits failed attempts and their command result together.
// Replaying a rejected proof must not consume another attempt.
func (s *Store) VerifyRecipient(ctx context.Context, orgID, challengeID string, proofHash []byte, key string) error {
	payload, err := json.Marshal(struct {
		ChallengeID string `json:"challenge_id"`
		ProofHash   []byte `json:"proof_hash"`
	}{ChallengeID: challengeID, ProofHash: proofHash})
	if err != nil {
		return err
	}
	valid := false
	err = s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.LockRecipientOrganization(ctx, orgID); err != nil {
			return err
		}
		command, fresh, err := claimBillingCommand(ctx, q, orgID, "recipient_verify", key, payload)
		if err != nil {
			return err
		}
		if !fresh {
			return json.Unmarshal(command.Result, &valid)
		}
		valid, err = verifyRecipientProof(ctx, q, orgID, challengeID, proofHash)
		if err != nil {
			return err
		}
		result, err := json.Marshal(valid)
		if err != nil {
			return err
		}
		return q.CompleteRecipientCommand(ctx, sqlcgen.CompleteRecipientCommandParams{ID: command.ID, Result: result})
	})
	if err != nil {
		return err
	}
	if !valid {
		return ErrRecipientProof
	}
	return nil
}

func verifyRecipientProof(ctx context.Context, q *sqlcgen.Queries, orgID, challengeID string, proofHash []byte) (bool, error) {
	row, err := q.GetRecipientChallenge(ctx, sqlcgen.GetRecipientChallengeParams{OrgID: orgID, ChallengeID: challengeID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	now, err := q.AdmissionDatabaseTime(ctx)
	if err != nil {
		return false, err
	}
	matches := subtle.ConstantTimeCompare(row.ProofHash, proofHash) == 1
	if row.Status == "verified" {
		return matches, nil
	}
	if row.Status != "pending" || !now.Before(row.ChallengeExpiresAt) || row.Attempts >= 5 {
		return false, nil
	}
	if err := q.IncrementRecipientAttempt(ctx, sqlcgen.IncrementRecipientAttemptParams{OrgID: orgID, ChallengeID: challengeID}); err != nil {
		return false, err
	}
	if !matches {
		return false, nil
	}
	if err := q.VerifyRecipientChallenge(ctx, sqlcgen.VerifyRecipientChallengeParams{OrgID: orgID, ChallengeID: challengeID}); err != nil {
		return false, err
	}
	return true, nil
}

// Recipient verification sources. VerificationSourceIdentityProvider marks a
// destination whose ownership an identity provider proved, such as a Clerk
// user's verified primary email, so no Shadway challenge was delivered.
const (
	VerificationSourceChallenge        = "challenge"
	VerificationSourceIdentityProvider = "identity_provider"
)

// TrustedRecipient is a destination whose ownership was proven outside the
// challenge flow. Destination must already be canonical; VerifiedBy is the
// human actor the proof belongs to.
type TrustedRecipient struct {
	OrgID       string
	Kind        string
	Destination string
	VerifiedBy  string
	Source      string
}

// TrustVerifiedRecipient records an already-verified destination. It is
// idempotent: a destination that is already verified keeps its original
// provenance. It honors the same per-kind active cap as a challenge, so trust
// cannot be used to exceed the Sandbox recipient allowance.
func (s *Store) TrustVerifiedRecipient(ctx context.Context, recipient TrustedRecipient) error {
	return s.withTx(ctx, func(q *sqlcgen.Queries) error {
		return trustRecipientInTx(ctx, q, recipient)
	})
}

func trustRecipientInTx(ctx context.Context, q *sqlcgen.Queries, r TrustedRecipient) error {
	if r.OrgID == "" || r.Destination == "" || r.VerifiedBy == "" || (r.Kind != "email" && r.Kind != "phone") {
		return errors.New("storage: incomplete trusted recipient")
	}
	if r.Source != VerificationSourceIdentityProvider {
		return fmt.Errorf("storage: unsupported recipient verification source %q", r.Source)
	}
	if err := q.LockRecipientOrganization(ctx, r.OrgID); err != nil {
		return err
	}
	existing, err := q.GetRecipientDestination(ctx, sqlcgen.GetRecipientDestinationParams{OrgID: r.OrgID, Kind: r.Kind, Destination: r.Destination})
	found := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if found && existing.Status == "verified" {
		return nil
	}
	now, err := q.AdmissionDatabaseTime(ctx)
	if err != nil {
		return err
	}
	day := billingplan.DayStart(now)
	// A pending row already counts as active, so only a new or revoked
	// destination can push the organization past its cap.
	if !found || existing.Status == "revoked" {
		counts, err := q.GetRecipientLimits(ctx, sqlcgen.GetRecipientLimitsParams{OrgID: r.OrgID, Kind: r.Kind, DeliveryDay: day})
		if err != nil {
			return err
		}
		if counts.Active >= recipientCap(r.Kind) {
			return ErrRecipientLimit
		}
	}
	// A random proof means nothing can ever redeem the sentinel challenge.
	proof := make([]byte, 32)
	if _, err := rand.Read(proof); err != nil {
		return err
	}
	id := ids.New("vrc")
	_, err = q.TrustRecipient(ctx, sqlcgen.TrustRecipientParams{
		ID: id, OrgID: r.OrgID, Kind: r.Kind, Destination: r.Destination,
		ChallengeID: "trusted_" + id, ProofHash: proof, DeliveryDay: day,
		VerificationSource: r.Source, VerifiedBy: &r.VerifiedBy,
	})
	return err
}

// recipientCap is the most non-revoked destinations of one kind an
// organization may hold.
func recipientCap(kind string) int64 {
	if kind == "phone" {
		return 2
	}
	return 5
}

func (s *Store) RevokeVerifiedRecipient(ctx context.Context, orgID, id, key string) error {
	payload, err := json.Marshal(struct {
		ID string `json:"recipient_id"`
	}{ID: id})
	if err != nil {
		return err
	}
	found := false
	err = s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if err := q.LockRecipientOrganization(ctx, orgID); err != nil {
			return err
		}
		command, fresh, err := claimBillingCommand(ctx, q, orgID, "recipient_revoke", key, payload)
		if err != nil {
			return err
		}
		if !fresh {
			return json.Unmarshal(command.Result, &found)
		}
		affected, err := q.RevokeRecipient(ctx, sqlcgen.RevokeRecipientParams{OrgID: orgID, ID: id})
		if err != nil {
			return err
		}
		found = affected != 0
		result, err := json.Marshal(found)
		if err != nil {
			return err
		}
		return q.CompleteRecipientCommand(ctx, sqlcgen.CompleteRecipientCommandParams{ID: command.ID, Result: result})
	})
	if err != nil {
		return err
	}
	if !found {
		return ErrNotFound
	}
	return nil
}

func (s *Store) RecipientPermitted(ctx context.Context, orgID, kind, destination string) (bool, error) {
	return s.q.RecipientPermitted(ctx, sqlcgen.RecipientPermittedParams{OrgID: orgID, Kind: kind, Destination: destination})
}

type VerifiedRecipient struct {
	CreatedAt          time.Time
	ID                 string
	Kind               string
	Destination        string
	Status             string
	VerifiedAt         *time.Time
	ChallengeExpiresAt time.Time
	AttemptsRemaining  int
	// ChallengeID is set only while the recipient is pending. Clients need it
	// to submit an OTP after a reload; it is not a secret, the proof is.
	ChallengeID *string
}

func (s *Store) ListVerifiedRecipients(ctx context.Context, orgID string) ([]VerifiedRecipient, error) {
	rows, err := s.q.ListVerifiedRecipients(ctx, orgID)
	if err != nil {
		return nil, err
	}
	result := make([]VerifiedRecipient, 0, len(rows))
	for _, row := range rows {
		recipient := VerifiedRecipient{CreatedAt: row.CreatedAt, ID: row.ID, Kind: row.Kind, Destination: row.Destination, Status: row.Status, VerifiedAt: row.VerifiedAt, ChallengeExpiresAt: row.ChallengeExpiresAt, AttemptsRemaining: 5 - int(row.Attempts)}
		if row.Status == "pending" && row.ChallengeID != "" {
			recipient.ChallengeID = &row.ChallengeID
		}
		result = append(result, recipient)
	}
	return result, nil
}
