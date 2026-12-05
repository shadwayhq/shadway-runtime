package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ErrConfigurationConflict means the caller's effective configuration is stale.
var ErrConfigurationConflict = errors.New("storage: mandate configuration conflict")

// MandateConfigurationWrite carries a signed replacement. Authority is nil for
// a guidance/timing-only change, which never advances authority_version.
type MandateConfigurationWrite struct {
	MandateID       string
	OrgID           string
	Mode            string
	ExpectedVersion int32
	Guidance        []string
	Deadline        *time.Time
	ExpiresAt       *time.Time
	SignedDocument  []byte
	ActorID         string
	Reason          string
	Authority       *NewAmendment
}

// ReplaceMandateConfiguration publishes configuration and optional authority in
// one transaction. The same lock serializes existing authority amendments.
func (s *Store) ReplaceMandateConfiguration(ctx context.Context, replacement MandateConfigurationWrite) error {
	return s.withTx(ctx, func(queries *sqlcgen.Queries) error {
		head, err := queries.LockMandateConfiguration(ctx, sqlcgen.LockMandateConfigurationParams{
			ID: replacement.MandateID, OrgID: replacement.OrgID, Mode: replacement.Mode,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock mandate configuration: %w", err)
		}
		if head.ConfigVersion != replacement.ExpectedVersion || isTerminalMandateStatus(head.Status) {
			return ErrConfigurationConflict
		}
		nextVersion := head.ConfigVersion + 1
		// The authority trigger advances config_version itself; publish the new
		// guidance first so that trigger snapshots the same signed configuration.
		headVersion := nextVersion
		if replacement.Authority != nil {
			headVersion = head.ConfigVersion
		}
		err = queries.UpdateMandateConfiguration(ctx, sqlcgen.UpdateMandateConfigurationParams{
			ID: head.ID, OrgID: head.OrgID, Mode: head.Mode, ConfigVersion: headVersion,
			Guidance: replacement.Guidance, Deadline: replacement.Deadline, ExpiresAt: replacement.ExpiresAt,
		})
		if err != nil {
			return fmt.Errorf("storage: publish mandate configuration: %w", err)
		}
		if replacement.Authority == nil {
			return queries.InsertMandateConfiguration(ctx, sqlcgen.InsertMandateConfigurationParams{
				MandateID: head.ID, Version: nextVersion, OrgID: head.OrgID, Mode: head.Mode,
				AuthorityVersion: head.AuthorityVersion, Guidance: replacement.Guidance,
				Deadline: replacement.Deadline, ExpiresAt: replacement.ExpiresAt,
				SignedDocument: replacement.SignedDocument, CreatedBy: replacement.ActorID, Reason: replacement.Reason,
			})
		}
		amendment := replacement.Authority
		version := head.AuthorityVersion + 1
		if err := queries.InsertAmendment(ctx, sqlcgen.InsertAmendmentParams{
			ID: amendment.ID, MandateID: head.ID, Version: version, OrgID: head.OrgID, Mode: head.Mode,
			Authority: amendment.Authority, Reason: amendment.Reason, AuthorizedBy: amendment.AuthorizedBy, EffectiveAt: amendment.EffectiveAt,
		}); err != nil {
			return fmt.Errorf("storage: append configuration authority amendment: %w", err)
		}
		if err := queries.InsertAuthorityVersion(ctx, sqlcgen.InsertAuthorityVersionParams{
			MandateID: head.ID, Version: version, OrgID: head.OrgID, Mode: head.Mode,
			Authority: amendment.Authority, SignedDocument: replacement.SignedDocument,
			AmendmentID: &amendment.ID, CreatedBy: amendment.AuthorizedBy,
		}); err != nil {
			return fmt.Errorf("storage: append configuration authority: %w", err)
		}
		if err := queries.UpdateMandateAuthorityHead(ctx, sqlcgen.UpdateMandateAuthorityHeadParams{
			ID: head.ID, AuthorityVersion: version, CapabilityRevisionIds: amendment.CapabilityRevisionIDs, UpdatedAt: amendment.EffectiveAt,
		}); err != nil {
			return fmt.Errorf("storage: publish configuration authority: %w", err)
		}
		amendment.Event.DedupeKey = "mandate.amended:" + amendment.ID
		if _, err := appendEvent(ctx, queries, amendment.Event); err != nil {
			return fmt.Errorf("storage: append configuration authority event: %w", err)
		}
		return nil
	})
}
