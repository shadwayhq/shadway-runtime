package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// MandateAgentRevision is the immutable agent definition a mandate pinned at
// creation. Authority replacements are constrained by this capability grant,
// even when the mutable agent head changes later.
type MandateAgentRevision struct {
	Name         string
	Capabilities []string
}

// Amendment is one immutable authority replacement and the authority it
// superseded. Keeping both views together makes API projection and audit reads
// independent of mutable mandate state.
type Amendment struct {
	ID                string
	MandateID         string
	Version           int32
	OrgID             string
	Mode              string
	PreviousAuthority []byte
	Authority         []byte
	Reason            string
	AuthorizedBy      string
	EffectiveAt       time.Time
}

// NewAmendment contains a fully compiled and signed authority replacement. The
// store still verifies ExpectedVersion and lifecycle state while holding the
// mandate row lock, so validation performed by the service cannot race a writer.
type NewAmendment struct {
	ID                    string
	MandateID             string
	OrgID                 string
	Mode                  string
	ExpectedVersion       int32
	ExpectedConfigVersion int32
	PreviousAuthority     []byte
	Authority             []byte
	SignedDocument        []byte
	CapabilityRevisionIDs []string
	Reason                string
	AuthorizedBy          string
	EffectiveAt           time.Time
	Event                 outbox.Event
}

// AmendmentWrite reports whether an amendment committed and, on a rejected
// compare-and-set, the version and status observed under the row lock.
type AmendmentWrite struct {
	Amendment      Amendment
	CurrentVersion int32
	CurrentStatus  string
	Applied        bool
}

// GetMandateAgentRevision returns the agent snapshot pinned by one scoped
// mandate. A mutable agent update can therefore never widen running authority.
func (s *Store) GetMandateAgentRevision(
	ctx context.Context,
	mandateID string,
	orgID string,
	mode string,
) (MandateAgentRevision, error) {
	row, err := s.q.GetMandateAgentRevision(ctx, sqlcgen.GetMandateAgentRevisionParams{
		ID:    mandateID,
		OrgID: orgID,
		Mode:  mode,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return MandateAgentRevision{}, ErrNotFound
	}
	if err != nil {
		return MandateAgentRevision{}, fmt.Errorf("storage: get pinned agent for %s: %w", mandateID, err)
	}
	return MandateAgentRevision{Name: row.Name, Capabilities: row.Capabilities}, nil
}

// CreateMandateAmendment atomically appends the amendment and signed authority,
// publishes the new mandate head, and appends its public event. It returns a
// non-applied result when the expected version is stale or the mandate became
// terminal before the lock was acquired.
func (s *Store) CreateMandateAmendment(ctx context.Context, amendment NewAmendment) (AmendmentWrite, error) {
	result := AmendmentWrite{}
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		locked, err := q.LockMandateForAmendment(ctx, sqlcgen.LockMandateForAmendmentParams{
			ID:    amendment.MandateID,
			OrgID: amendment.OrgID,
			Mode:  amendment.Mode,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock mandate %s for amendment: %w", amendment.MandateID, err)
		}
		result.CurrentVersion = locked.AuthorityVersion
		result.CurrentStatus = locked.Status
		// Authority first: a racing amendment bumps both versions, and its loser
		// should learn the authority version it missed. A configuration-only
		// change since the caller's read is the remaining conflict.
		if locked.AuthorityVersion != amendment.ExpectedVersion || isTerminalMandateStatus(locked.Status) {
			return nil
		}
		if locked.ConfigVersion != amendment.ExpectedConfigVersion {
			return ErrConfigurationConflict
		}

		version := locked.AuthorityVersion + 1
		if err := q.InsertAmendment(ctx, sqlcgen.InsertAmendmentParams{
			ID:           amendment.ID,
			MandateID:    amendment.MandateID,
			Version:      version,
			OrgID:        amendment.OrgID,
			Mode:         amendment.Mode,
			Authority:    amendment.Authority,
			Reason:       amendment.Reason,
			AuthorizedBy: amendment.AuthorizedBy,
			EffectiveAt:  amendment.EffectiveAt,
		}); err != nil {
			return fmt.Errorf("storage: insert amendment %s: %w", amendment.ID, err)
		}
		if err := q.InsertAuthorityVersion(ctx, sqlcgen.InsertAuthorityVersionParams{
			MandateID:      amendment.MandateID,
			Version:        version,
			OrgID:          amendment.OrgID,
			Mode:           amendment.Mode,
			Authority:      amendment.Authority,
			SignedDocument: amendment.SignedDocument,
			AmendmentID:    &amendment.ID,
			CreatedBy:      amendment.AuthorizedBy,
		}); err != nil {
			return fmt.Errorf("storage: insert authority version %d for %s: %w", version, amendment.MandateID, err)
		}
		if err := q.UpdateMandateAuthorityHead(ctx, sqlcgen.UpdateMandateAuthorityHeadParams{
			ID:                    amendment.MandateID,
			AuthorityVersion:      version,
			CapabilityRevisionIds: amendment.CapabilityRevisionIDs,
			UpdatedAt:             amendment.EffectiveAt,
		}); err != nil {
			return fmt.Errorf("storage: publish authority version %d for %s: %w", version, amendment.MandateID, err)
		}

		amendment.Event.DedupeKey = "mandate.amended:" + amendment.ID
		if _, err := appendEvent(ctx, q, amendment.Event); err != nil {
			return fmt.Errorf("storage: append amendment event for %s: %w", amendment.MandateID, err)
		}
		result = AmendmentWrite{
			Amendment: Amendment{
				ID:                amendment.ID,
				MandateID:         amendment.MandateID,
				Version:           version,
				OrgID:             amendment.OrgID,
				Mode:              amendment.Mode,
				PreviousAuthority: amendment.PreviousAuthority,
				Authority:         amendment.Authority,
				Reason:            amendment.Reason,
				AuthorizedBy:      amendment.AuthorizedBy,
				EffectiveAt:       amendment.EffectiveAt,
			},
			CurrentVersion: version,
			CurrentStatus:  locked.Status,
			Applied:        true,
		}
		return nil
	})
	return result, err
}

// ListMandateAmendments returns immutable amendments newest first.
func (s *Store) ListMandateAmendments(
	ctx context.Context,
	mandateID string,
	orgID string,
	mode string,
	limit int32,
	afterEffective *time.Time,
	afterID *string,
) ([]Amendment, error) {
	rows, err := s.q.ListMandateAmendments(ctx, sqlcgen.ListMandateAmendmentsParams{
		MandateID:      mandateID,
		OrgID:          orgID,
		Mode:           mode,
		Limit:          limit,
		AfterEffective: afterEffective,
		AfterID:        afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list amendments for %s: %w", mandateID, err)
	}
	amendments := make([]Amendment, len(rows))
	for i, row := range rows {
		amendments[i] = Amendment{
			ID:                row.ID,
			MandateID:         row.MandateID,
			Version:           row.Version,
			OrgID:             row.OrgID,
			Mode:              row.Mode,
			PreviousAuthority: row.PreviousAuthority,
			Authority:         row.Authority,
			Reason:            row.Reason,
			AuthorizedBy:      row.AuthorizedBy,
			EffectiveAt:       row.EffectiveAt,
		}
	}
	return amendments, nil
}

func isTerminalMandateStatus(status string) bool {
	switch status {
	case "completed", "failed", "expired", "canceled":
		return true
	default:
		return false
	}
}
