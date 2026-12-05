package storage

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Capability is a head joined to the revision it currently points at — the full
// public shape. The head owns status, execution_mode, and built_in (things that
// change without a new contract); the revision owns the typed contract and its
// safety semantics, which a mandate pins.
type Capability struct {
	ID              string
	OrgID           string
	Mode            string
	Name            string
	Status          string
	ExecutionMode   string
	BuiltIn         bool
	CurrentRevision int32
	Metadata        []byte
	CreatedAt       time.Time
	UpdatedAt       time.Time

	// The pinned revision snapshot.
	RevisionID   string
	Description  string
	Risk         string
	Effect       string
	InputSchema  []byte
	OutputSchema []byte
	Authorize    []byte
	Verify       string
	Idempotency  string
	SchemaHash   string

	// The action's consequence floor, pinned in the revision alongside the
	// safety semantics. Consequence is the ConsequenceLevel string (empty when
	// the effect alone decides); Impacts name what the action touches when it
	// goes wrong; MaterialAmountMinor is the spend at or above which its money
	// movement is material. The ActionResolver reads them to assess consequence.
	Consequence         string
	Impacts             []string
	MaterialAmountMinor int64

	// Kind is what the current revision publishes (action or automation), and
	// GraphHash fingerprints its recipe graph; empty when the revision has no
	// graph. ArchivedAt is set once the capability is archived.
	Kind       string
	GraphHash  string
	ArchivedAt *time.Time
}

// NewCapability holds the fields to register a capability. The service supplies
// SchemaHash (derived from the schemas) and the safety defaults, so storage only
// persists. execution_mode is not here: it is server-derived (unavailable until
// something can run the capability), never client-set.
type NewCapability struct {
	OrgID        string
	Mode         string
	Name         string
	Description  string
	Risk         string
	Effect       string
	InputSchema  []byte
	OutputSchema []byte
	Authorize    []byte
	Verify       string
	Idempotency  string
	SchemaHash   string
	Metadata     []byte

	// Consequence floor pinned in the revision (see Capability's fields).
	Consequence         string
	Impacts             []string
	MaterialAmountMinor int64
}

// CreateCapability inserts the head and its first revision in one transaction,
// so a capability never exists without the revision a mandate could pin.
func (s *Store) CreateCapability(ctx context.Context, n NewCapability) (Capability, error) {
	id := ids.New("cap")
	revID := ids.New("cpr")
	var head sqlcgen.Capability
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		var err error
		head, err = q.InsertCapability(ctx, sqlcgen.InsertCapabilityParams{
			ID: id, OrgID: n.OrgID, Mode: n.Mode, Name: n.Name, Metadata: n.Metadata,
		})
		if err != nil {
			return fmt.Errorf("storage: insert capability %s: %w", id, err)
		}
		if _, err = q.InsertCapabilityRevision(ctx, sqlcgen.InsertCapabilityRevisionParams{
			ID: revID, CapabilityID: id, Revision: 1, Description: n.Description, Risk: n.Risk,
			Effect: n.Effect, InputSchema: n.InputSchema, OutputSchema: n.OutputSchema,
			Authorize: n.Authorize, Verify: n.Verify, Idempotency: n.Idempotency, SchemaHash: n.SchemaHash,
			Consequence: n.Consequence, Impacts: nonNil(n.Impacts), MaterialAmountMinor: n.MaterialAmountMinor,
		}); err != nil {
			return fmt.Errorf("storage: insert capability revision 1 for %s: %w", id, err)
		}
		return nil
	})
	if err != nil {
		return Capability{}, err
	}
	return Capability{
		ID: head.ID, OrgID: head.OrgID, Mode: head.Mode, Name: head.Name, Status: head.Status,
		ExecutionMode: head.ExecutionMode, BuiltIn: head.BuiltIn, CurrentRevision: head.CurrentRevision,
		Metadata: head.Metadata, CreatedAt: head.CreatedAt, UpdatedAt: head.UpdatedAt,
		RevisionID: revID, Description: n.Description, Risk: n.Risk, Effect: n.Effect,
		InputSchema: n.InputSchema, OutputSchema: n.OutputSchema, Authorize: n.Authorize,
		Verify: n.Verify, Idempotency: n.Idempotency, SchemaHash: n.SchemaHash,
		Consequence: n.Consequence, Impacts: n.Impacts, MaterialAmountMinor: n.MaterialAmountMinor,
	}, nil
}

// UpsertBuiltInCapability idempotently ensures a platform-owned capability
// exists with the given contract. A fresh capability gets its head (built_in) and
// first revision; an existing one whose contract changed appends a new revision
// carrying it, and an unchanged one is left as is. It never flips execution_mode —
// activation does that separately, action by action.
func (s *Store) UpsertBuiltInCapability(ctx context.Context, n NewCapability) (Capability, error) {
	var result Capability
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		head, err := q.UpsertBuiltInCapabilityHead(ctx, sqlcgen.UpsertBuiltInCapabilityHeadParams{
			ID: ids.New("cap"), OrgID: n.OrgID, Mode: n.Mode, Name: n.Name,
		})
		if err != nil {
			return fmt.Errorf("storage: upsert built-in capability head %s: %w", n.Name, err)
		}

		// A fresh head has no revision yet; insert revision 1 to hold the contract.
		if head.Inserted {
			revID := ids.New("cpr")
			if _, err := q.InsertCapabilityRevision(ctx, sqlcgen.InsertCapabilityRevisionParams{
				ID: revID, CapabilityID: head.ID, Revision: 1, Description: n.Description, Risk: n.Risk,
				Effect: n.Effect, InputSchema: n.InputSchema, OutputSchema: n.OutputSchema,
				Authorize: n.Authorize, Verify: n.Verify, Idempotency: n.Idempotency, SchemaHash: n.SchemaHash,
				Consequence: n.Consequence, Impacts: nonNil(n.Impacts), MaterialAmountMinor: n.MaterialAmountMinor,
			}); err != nil {
				return fmt.Errorf("storage: insert built-in capability revision 1 for %s: %w", head.ID, err)
			}
			result = Capability{
				ID: head.ID, OrgID: head.OrgID, Mode: head.Mode, Name: head.Name, Status: head.Status,
				ExecutionMode: head.ExecutionMode, BuiltIn: head.BuiltIn, CurrentRevision: head.CurrentRevision,
				Metadata: head.Metadata, CreatedAt: head.CreatedAt, UpdatedAt: head.UpdatedAt,
				RevisionID: revID, Description: n.Description, Risk: n.Risk, Effect: n.Effect,
				InputSchema: n.InputSchema, OutputSchema: n.OutputSchema, Authorize: n.Authorize,
				Verify: n.Verify, Idempotency: n.Idempotency, SchemaHash: n.SchemaHash,
				Consequence: n.Consequence, Impacts: n.Impacts, MaterialAmountMinor: n.MaterialAmountMinor,
			}
			return nil
		}

		// An existing capability: append a revision only when the contract drifted.
		locked, err := q.GetCapabilityForUpdate(ctx, sqlcgen.GetCapabilityForUpdateParams{ID: head.ID, OrgID: n.OrgID, Mode: n.Mode})
		if err != nil {
			return fmt.Errorf("storage: lock built-in capability %s: %w", head.ID, err)
		}
		cur := capabilityFromRow(sqlcgen.GetCapabilityRow(locked))
		if !builtInContractChanged(cur, n) {
			result = cur
			return nil
		}
		revision := cur.CurrentRevision + 1
		revID := ids.New("cpr")
		if _, err := q.InsertCapabilityRevision(ctx, sqlcgen.InsertCapabilityRevisionParams{
			ID: revID, CapabilityID: head.ID, Revision: revision, Description: n.Description, Risk: n.Risk,
			Effect: n.Effect, InputSchema: n.InputSchema, OutputSchema: n.OutputSchema,
			Authorize: n.Authorize, Verify: n.Verify, Idempotency: n.Idempotency, SchemaHash: n.SchemaHash,
			Consequence: n.Consequence, Impacts: nonNil(n.Impacts), MaterialAmountMinor: n.MaterialAmountMinor,
		}); err != nil {
			return fmt.Errorf("storage: append built-in capability revision %d for %s: %w", revision, head.ID, err)
		}
		updated, err := q.UpdateCapabilityHead(ctx, sqlcgen.UpdateCapabilityHeadParams{
			ID: head.ID, OrgID: n.OrgID, Mode: n.Mode, Status: cur.Status, Metadata: cur.Metadata, CurrentRevision: revision,
		})
		if err != nil {
			return fmt.Errorf("storage: update built-in capability head %s: %w", head.ID, err)
		}
		result = Capability{
			ID: updated.ID, OrgID: updated.OrgID, Mode: updated.Mode, Name: updated.Name, Status: updated.Status,
			ExecutionMode: updated.ExecutionMode, BuiltIn: updated.BuiltIn, CurrentRevision: updated.CurrentRevision,
			Metadata: updated.Metadata, CreatedAt: updated.CreatedAt, UpdatedAt: updated.UpdatedAt,
			RevisionID: revID, Description: n.Description, Risk: n.Risk, Effect: n.Effect,
			InputSchema: n.InputSchema, OutputSchema: n.OutputSchema, Authorize: n.Authorize,
			Verify: n.Verify, Idempotency: n.Idempotency, SchemaHash: n.SchemaHash,
			Consequence: n.Consequence, Impacts: n.Impacts, MaterialAmountMinor: n.MaterialAmountMinor,
		}
		return nil
	})
	if err != nil {
		return Capability{}, err
	}
	return result, nil
}

// builtInContractChanged reports whether a new contract differs from the current
// revision in any field a revision pins.
func builtInContractChanged(cur Capability, n NewCapability) bool {
	return cur.SchemaHash != n.SchemaHash ||
		cur.Description != n.Description ||
		cur.Risk != n.Risk ||
		cur.Effect != n.Effect ||
		cur.Verify != n.Verify ||
		cur.Idempotency != n.Idempotency ||
		cur.Consequence != n.Consequence ||
		cur.MaterialAmountMinor != n.MaterialAmountMinor ||
		!slices.Equal(cur.Impacts, n.Impacts)
}

// GetCapability reads one capability within an organization and mode.
func (s *Store) GetCapability(ctx context.Context, id, orgID, mode string) (Capability, error) {
	row, err := s.q.GetCapability(ctx, sqlcgen.GetCapabilityParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return Capability{}, ErrNotFound
	}
	if err != nil {
		return Capability{}, fmt.Errorf("storage: get capability %s: %w", id, err)
	}
	return capabilityFromRow(row), nil
}

// SetCapabilityExecutionMode flips a capability head's execution mode by name —
// the single explicit write that makes a bound action runnable ('available') or
// takes it out of service ('unavailable'). Catalog activation is action-selective,
// so binding a provider is deliberately not enough. ErrNotFound when no
// capability by that name exists in the scope.
func (s *Store) SetCapabilityExecutionMode(ctx context.Context, orgID, mode, name, executionMode string) error {
	_, err := s.q.SetCapabilityExecutionMode(ctx, sqlcgen.SetCapabilityExecutionModeParams{
		OrgID: orgID, Mode: mode, Name: name, ExecutionMode: executionMode,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("storage: set capability %s execution mode: %w", name, err)
	}
	return nil
}

// GetCapabilityByName resolves a capability by the name a mandate grant uses,
// within an organization and mode. The mandate-create service calls it to turn an
// agent's granted capability names into the pinned revisions the ontology compiler
// consumes.
func (s *Store) GetCapabilityByName(ctx context.Context, name, orgID, mode string) (Capability, error) {
	row, err := s.q.GetCapabilityByName(ctx, sqlcgen.GetCapabilityByNameParams{OrgID: orgID, Mode: mode, Name: name})
	if errors.Is(err, pgx.ErrNoRows) {
		return Capability{}, ErrNotFound
	}
	if err != nil {
		return Capability{}, fmt.Errorf("storage: get capability %q: %w", name, err)
	}
	return Capability{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, Name: row.Name, Status: row.Status,
		ExecutionMode: row.ExecutionMode, BuiltIn: row.BuiltIn, CurrentRevision: row.CurrentRevision,
		Metadata: row.Metadata, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		RevisionID: row.RevisionID, Description: row.Description, Risk: row.Risk, Effect: row.Effect,
		InputSchema: row.InputSchema, OutputSchema: row.OutputSchema, Authorize: row.Authorize,
		Verify: row.Verify, Idempotency: row.Idempotency, SchemaHash: row.SchemaHash,
		Consequence: row.Consequence, Impacts: row.Impacts, MaterialAmountMinor: row.MaterialAmountMinor,
		Kind: row.Kind, GraphHash: derefStr(row.GraphHash), ArchivedAt: row.ArchivedAt,
	}, nil
}

// CapabilityPatch is the set of capability fields a caller may change. A nil
// field is left untouched. A schema-breaking change is not expressible here by
// design — it is a new capability. Only the description is documentation-level
// and cuts a new revision; status and metadata are head-only.
type CapabilityPatch struct {
	Description *string
	Status      *string
	Metadata    []byte
}

// UpdateCapability applies a patch and returns the updated capability. It runs
// in one transaction that locks the head: a changed description appends the next
// revision (carrying every immutable field forward unchanged), while a status-
// or metadata-only edit touches the head alone.
func (s *Store) UpdateCapability(ctx context.Context, id, orgID, mode string, patch CapabilityPatch) (Capability, error) {
	var result Capability
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		locked, err := q.GetCapabilityForUpdate(ctx, sqlcgen.GetCapabilityForUpdateParams{ID: id, OrgID: orgID, Mode: mode})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock capability %s: %w", id, err)
		}
		cur := capabilityFromRow(sqlcgen.GetCapabilityRow(locked))
		switch {
		case cur.Status == "archived":
			return ErrCapabilityArchived
		case patch.Status != nil && *patch.Status == "archived":
			return ErrArchiveByCommand
		}

		description := coalesce(patch.Description, cur.Description)
		status := coalesce(patch.Status, cur.Status)
		metadata := cur.Metadata
		if patch.Metadata != nil {
			metadata = patch.Metadata
		}

		revision := cur.CurrentRevision
		revisionID := cur.RevisionID
		if description != cur.Description {
			revision = cur.CurrentRevision + 1
			revisionID = ids.New("cpr")
			if _, err := q.InsertCapabilityRevision(ctx, sqlcgen.InsertCapabilityRevisionParams{
				ID: revisionID, CapabilityID: id, Revision: revision, Description: description,
				Risk: cur.Risk, Effect: cur.Effect, InputSchema: cur.InputSchema, OutputSchema: cur.OutputSchema,
				Authorize: cur.Authorize, Verify: cur.Verify, Idempotency: cur.Idempotency, SchemaHash: cur.SchemaHash,
				// A description edit is documentation only; carry the pinned consequence
				// floor forward unchanged so it is never silently cleared by an edit.
				Consequence: cur.Consequence, Impacts: nonNil(cur.Impacts), MaterialAmountMinor: cur.MaterialAmountMinor,
			}); err != nil {
				return fmt.Errorf("storage: append capability revision %d for %s: %w", revision, id, err)
			}
		}

		head, err := q.UpdateCapabilityHead(ctx, sqlcgen.UpdateCapabilityHeadParams{
			ID: id, OrgID: orgID, Mode: mode, Status: status, Metadata: metadata, CurrentRevision: revision,
		})
		if err != nil {
			return fmt.Errorf("storage: update capability head %s: %w", id, err)
		}
		result = Capability{
			ID: head.ID, OrgID: head.OrgID, Mode: head.Mode, Name: head.Name, Status: head.Status,
			ExecutionMode: head.ExecutionMode, BuiltIn: head.BuiltIn, CurrentRevision: head.CurrentRevision,
			Metadata: head.Metadata, CreatedAt: head.CreatedAt, UpdatedAt: head.UpdatedAt,
			RevisionID: revisionID, Description: description, Risk: cur.Risk, Effect: cur.Effect,
			InputSchema: cur.InputSchema, OutputSchema: cur.OutputSchema, Authorize: cur.Authorize,
			Verify: cur.Verify, Idempotency: cur.Idempotency, SchemaHash: cur.SchemaHash,
		}
		return nil
	})
	if err != nil {
		return Capability{}, err
	}
	return result, nil
}

// ListCapabilities returns up to limit capabilities for an org and mode, newest
// first, resuming strictly after the (afterCreated, afterID) cursor when set.
func (s *Store) ListCapabilities(ctx context.Context, orgID, mode string, limit int32, afterCreated *time.Time, afterID *string) ([]Capability, error) {
	rows, err := s.q.ListCapabilities(ctx, sqlcgen.ListCapabilitiesParams{
		OrgID: orgID, Mode: mode, Limit: limit, AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list capabilities for %s/%s: %w", orgID, mode, err)
	}
	caps := make([]Capability, len(rows))
	for i, row := range rows {
		caps[i] = capabilityFromRow(sqlcgen.GetCapabilityRow(row))
	}
	return caps, nil
}

func capabilityFromRow(r sqlcgen.GetCapabilityRow) Capability {
	return Capability{
		ID: r.ID, OrgID: r.OrgID, Mode: r.Mode, Name: r.Name, Status: r.Status,
		ExecutionMode: r.ExecutionMode, BuiltIn: r.BuiltIn, CurrentRevision: r.CurrentRevision,
		Metadata: r.Metadata, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		RevisionID: r.RevisionID, Description: r.Description, Risk: r.Risk, Effect: r.Effect,
		InputSchema: r.InputSchema, OutputSchema: r.OutputSchema, Authorize: r.Authorize,
		Verify: r.Verify, Idempotency: r.Idempotency, SchemaHash: r.SchemaHash,
		Consequence: r.Consequence, Impacts: r.Impacts, MaterialAmountMinor: r.MaterialAmountMinor,
		Kind: r.Kind, GraphHash: derefStr(r.GraphHash), ArchivedAt: r.ArchivedAt,
	}
}
