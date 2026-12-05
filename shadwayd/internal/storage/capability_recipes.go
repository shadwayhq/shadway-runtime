package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Recipe publishing errors callers match.
var (
	// ErrRevisionConflict is returned when a publish names an expected revision
	// that is no longer the capability's current one: someone else published
	// in between, and the caller must look at their change first.
	ErrRevisionConflict = errors.New("storage: capability revision moved")
	// ErrCapabilityNameTaken is returned when a first publish names a
	// capability that already exists in the workspace and mode.
	ErrCapabilityNameTaken = errors.New("storage: capability name taken")
	// ErrKindMismatch is returned when a publish would change a capability's
	// kind: an action stays an action and an automation stays an automation.
	ErrKindMismatch = errors.New("storage: capability kind cannot change")
	// ErrCapabilityArchived is returned when a publish targets an archived
	// capability.
	ErrCapabilityArchived = errors.New("storage: capability archived")
	// ErrArchiveByCommand is returned when an update tries to set the
	// archived status directly: archiving is its own command, so it records
	// when and emits its event.
	ErrArchiveByCommand = errors.New("storage: archive with the archive command")
)

// CapabilityRevision is one immutable revision, with its recipe graph when it
// has one.
type CapabilityRevision struct {
	ID                  string
	CapabilityID        string
	Revision            int32
	Description         string
	Risk                string
	Effect              string
	InputSchema         []byte
	OutputSchema        []byte
	Authorize           []byte
	Verify              string
	Idempotency         string
	SchemaHash          string
	Consequence         string
	Impacts             []string
	MaterialAmountMinor int64
	Kind                string
	Graph               []byte
	GraphHash           string
	CreatedBy           string
	CreatedAt           time.Time
	// ContractVersion and ImplementationVersion are the action's two
	// versions; both are zero for a revision with no contract (a built-in,
	// or one published before contracts).
	ContractVersion       int32
	ImplementationVersion int32
	ContractHash          string
	Contract              []byte
	// Apps are the connectors the revision's steps use.
	Apps []string
	// Where the revision came from. Title is what a person calls the action;
	// Summary says what this revision does or changed; Request is what was
	// asked for (a job's task or a person's change); a revision a job made
	// names its MandateID and the job's Reason.
	Title     string
	Summary   string
	Request   string
	Reason    string
	MandateID string
}

// NewGraphRevision is a recipe revision to publish. The service derives every
// field from the validated graph; storage only persists and fences.
type NewGraphRevision struct {
	OrgID string
	Mode  string
	// CapabilityID names the capability to append to. Empty creates the
	// capability (a first publish) under Name.
	CapabilityID string
	Name         string
	// ExpectedRevision fences an append: the head must still be at it.
	ExpectedRevision int32
	// ExecutionMode is the head's execution mode after the publish:
	// available when a recipe runtime is wired, unavailable otherwise.
	ExecutionMode string
	Metadata      []byte

	Description  string
	Risk         string
	Effect       string
	InputSchema  []byte
	OutputSchema []byte
	Authorize    []byte
	Verify       string
	Idempotency  string
	SchemaHash   string
	Consequence  string
	Kind         string
	Graph        []byte
	GraphHash    string
	CreatedBy    string
	// ContractHash and Contract are the action's contract; empty publishes
	// a revision without one. Storage numbers the versions: a contract an
	// earlier revision of the capability published is a new implementation
	// of that contract version, anything else a new contract version.
	ContractHash string
	Contract     []byte
	Apps         []string

	// Title, Summary, Request, Reason and MandateID record where the
	// revision came from; see CapabilityRevision.
	Title     string
	Summary   string
	Request   string
	Reason    string
	MandateID string

	// Events, when set, builds the workspace events that record a revision
	// this call cut; they commit in the same transaction. It is not called
	// for an unchanged graph.
	Events func(PublishedRevision) []WorkspaceEventInput
}

// PublishedRevision is the outcome of a publish: the capability as it now
// stands, the revision it points at, and whether this call cut a new one (a
// publish of an unchanged graph returns the current revision instead).
type PublishedRevision struct {
	Capability Capability
	Revision   CapabilityRevision
	Created    bool
}

// PublishGraphRevision publishes a recipe revision. A first publish creates the
// head and revision 1 together; an append locks the head, checks the expected
// revision and the kind, and moves the head in the same transaction as the
// insert. A graph identical to the current revision's (same hash and
// description) cuts nothing and returns the current revision.
func (s *Store) PublishGraphRevision(ctx context.Context, n NewGraphRevision) (PublishedRevision, error) {
	var out PublishedRevision
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		capID := n.CapabilityID
		revision := int32(1)
		if capID == "" {
			if _, err := q.GetCapabilityByName(ctx, sqlcgen.GetCapabilityByNameParams{OrgID: n.OrgID, Mode: n.Mode, Name: n.Name}); err == nil {
				return ErrCapabilityNameTaken
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("storage: check capability name %q: %w", n.Name, err)
			}
			capID = ids.New("cap")
			metadata := n.Metadata
			if len(metadata) == 0 {
				metadata = []byte("{}")
			}
			if _, err := q.InsertRecipeCapabilityHead(ctx, sqlcgen.InsertRecipeCapabilityHeadParams{
				ID: capID, OrgID: n.OrgID, Mode: n.Mode, Name: n.Name, ExecutionMode: n.ExecutionMode, Metadata: metadata,
			}); err != nil {
				if isUniqueViolation(err, "capabilities_org_id_mode_name_key") {
					return ErrCapabilityNameTaken
				}
				return fmt.Errorf("storage: insert capability %q: %w", n.Name, err)
			}
		} else {
			locked, err := q.GetCapabilityForUpdate(ctx, sqlcgen.GetCapabilityForUpdateParams{ID: capID, OrgID: n.OrgID, Mode: n.Mode})
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return fmt.Errorf("storage: lock capability %s: %w", capID, err)
			}
			cur := capabilityFromRow(sqlcgen.GetCapabilityRow(locked))
			switch {
			case cur.Status == "archived":
				return ErrCapabilityArchived
			case cur.BuiltIn:
				return ErrKindMismatch
			case cur.CurrentRevision != n.ExpectedRevision:
				return ErrRevisionConflict
			case cur.GraphHash != "" && cur.Kind != n.Kind:
				return ErrKindMismatch
			}
			if cur.GraphHash == n.GraphHash && cur.Description == n.Description {
				rev, err := q.GetCapabilityRevisionByNumber(ctx, sqlcgen.GetCapabilityRevisionByNumberParams{
					CapabilityID: capID, OrgID: n.OrgID, Mode: n.Mode, Revision: cur.CurrentRevision,
				})
				if err != nil {
					return fmt.Errorf("storage: read current revision of %s: %w", capID, err)
				}
				// A new name alone is a change a person can ask for, so it
				// still cuts a revision.
				if n.Title == "" || n.Title == rev.Title {
					out = PublishedRevision{Capability: cur, Revision: revisionFromRow(rev)}
					return nil
				}
			}
			revision = cur.CurrentRevision + 1
		}
		cv, iv, err := nextVersions(ctx, q, capID, n.ContractHash)
		if err != nil {
			return err
		}
		apps := n.Apps
		if apps == nil {
			apps = []string{}
		}
		row, err := q.InsertCapabilityGraphRevision(ctx, sqlcgen.InsertCapabilityGraphRevisionParams{
			ID: ids.New("cpr"), CapabilityID: capID, Revision: revision, Description: n.Description,
			Risk: n.Risk, Effect: n.Effect, InputSchema: n.InputSchema, OutputSchema: n.OutputSchema,
			Authorize: jsonOrEmptyObject(n.Authorize), Verify: n.Verify, Idempotency: n.Idempotency,
			SchemaHash: n.SchemaHash, Consequence: n.Consequence, Impacts: []string{},
			Kind: n.Kind, Graph: n.Graph, GraphHash: &n.GraphHash, CreatedBy: strPtrOrNil(n.CreatedBy),
			ContractVersion: cv, ImplementationVersion: iv, ContractHash: strPtrOrNil(n.ContractHash),
			Contract: n.Contract, Apps: apps,
			Title: n.Title, Summary: n.Summary, Request: n.Request, Reason: n.Reason, MandateID: strPtrOrNil(n.MandateID),
		})
		if err != nil {
			return fmt.Errorf("storage: insert revision %d of %s: %w", revision, capID, err)
		}
		if _, err := q.SetCapabilityHeadRevision(ctx, sqlcgen.SetCapabilityHeadRevisionParams{
			ID: capID, OrgID: n.OrgID, Mode: n.Mode, CurrentRevision: revision, ExecutionMode: n.ExecutionMode,
		}); err != nil {
			return fmt.Errorf("storage: move head of %s: %w", capID, err)
		}
		head, err := q.GetCapability(ctx, sqlcgen.GetCapabilityParams{ID: capID, OrgID: n.OrgID, Mode: n.Mode})
		if err != nil {
			return fmt.Errorf("storage: read published capability %s: %w", capID, err)
		}
		out = PublishedRevision{Capability: capabilityFromRow(head), Revision: revisionFromRow(row), Created: true}
		if n.Events != nil {
			return appendWorkspaceEvents(ctx, q, n.OrgID, n.Mode, n.Events(out))
		}
		return nil
	})
	if err != nil {
		return PublishedRevision{}, err
	}
	return out, nil
}

// GetCapabilityRevision reads one revision of a capability by number.
func (s *Store) GetCapabilityRevision(ctx context.Context, capabilityID, orgID, mode string, revision int32) (CapabilityRevision, error) {
	row, err := s.q.GetCapabilityRevisionByNumber(ctx, sqlcgen.GetCapabilityRevisionByNumberParams{
		CapabilityID: capabilityID, OrgID: orgID, Mode: mode, Revision: revision,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return CapabilityRevision{}, ErrNotFound
	}
	if err != nil {
		return CapabilityRevision{}, fmt.Errorf("storage: get revision %d of %s: %w", revision, capabilityID, err)
	}
	return revisionFromRow(row), nil
}

// GetCapabilityRevisionByID reads one revision by id in the caller's scope.
func (s *Store) GetCapabilityRevisionByID(ctx context.Context, id, orgID, mode string) (CapabilityRevision, error) {
	row, err := s.q.GetCapabilityRevisionByID(ctx, sqlcgen.GetCapabilityRevisionByIDParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return CapabilityRevision{}, ErrNotFound
	}
	if err != nil {
		return CapabilityRevision{}, fmt.Errorf("storage: get revision %s: %w", id, err)
	}
	return revisionFromRow(row), nil
}

// ListCapabilityRevisions pages a capability's revisions newest first.
func (s *Store) ListCapabilityRevisions(ctx context.Context, capabilityID, orgID, mode string, limit int32, afterRevision *int32) ([]CapabilityRevision, error) {
	rows, err := s.q.ListCapabilityRevisions(ctx, sqlcgen.ListCapabilityRevisionsParams{
		CapabilityID: capabilityID, OrgID: orgID, Mode: mode, Limit: limit, AfterRevision: afterRevision,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list revisions of %s: %w", capabilityID, err)
	}
	out := make([]CapabilityRevision, len(rows))
	for i, r := range rows {
		out[i] = revisionFromRow(r)
	}
	return out, nil
}

// ArchiveCapability takes a capability out of new use. It is idempotent: an
// archived capability keeps its first archive time. events, when set, builds
// the workspace events recording the archive, committed with it.
func (s *Store) ArchiveCapability(ctx context.Context, id, orgID, mode string, events func(Capability) []WorkspaceEventInput) (Capability, error) {
	var out Capability
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		if _, err := q.ArchiveCapability(ctx, sqlcgen.ArchiveCapabilityParams{ID: id, OrgID: orgID, Mode: mode}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("storage: archive capability %s: %w", id, err)
		}
		row, err := q.GetCapability(ctx, sqlcgen.GetCapabilityParams{ID: id, OrgID: orgID, Mode: mode})
		if err != nil {
			return fmt.Errorf("storage: read archived capability %s: %w", id, err)
		}
		out = capabilityFromRow(row)
		if events != nil {
			return appendWorkspaceEvents(ctx, q, orgID, mode, events(out))
		}
		return nil
	})
	return out, err
}

// CapabilityUsage is one thing that still depends on a capability.
type CapabilityUsage struct {
	Kind   string
	ID     string
	Label  string
	Status string
}

// ListCapabilityUsages pages what depends on a capability, ordered by (kind,
// id) and resuming strictly after the cursor when set.
func (s *Store) ListCapabilityUsages(ctx context.Context, capabilityID, name, orgID, mode string, limit int32, afterKind, afterID *string) ([]CapabilityUsage, error) {
	rows, err := s.q.ListCapabilityUsages(ctx, sqlcgen.ListCapabilityUsagesParams{
		OrgID: orgID, Mode: mode, CapabilityID: capabilityID, Name: name,
		AfterKind: afterKind, AfterID: afterID, RowLimit: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list usages of %s: %w", capabilityID, err)
	}
	out := make([]CapabilityUsage, len(rows))
	for i, r := range rows {
		out[i] = CapabilityUsage{Kind: r.Kind, ID: r.ID, Label: r.Label, Status: r.Status}
	}
	return out, nil
}

// nextVersions numbers a revision's contract and implementation versions
// within its capability. A contract already published keeps its version and
// takes the next implementation of it, so restoring an earlier graph returns
// to the contract it had; a new contract takes the next contract version at
// implementation 1. A revision with no contract has no versions.
func nextVersions(ctx context.Context, q *sqlcgen.Queries, capID, contractHash string) (cv, iv *int32, err error) {
	if contractHash == "" {
		return nil, nil, nil
	}
	prev, err := q.ContractVersionByHash(ctx, sqlcgen.ContractVersionByHashParams{CapabilityID: capID, ContractHash: &contractHash})
	switch {
	case err == nil:
		c, i := prev.ContractVersion, prev.ImplementationVersion+1
		return &c, &i, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return nil, nil, fmt.Errorf("storage: find contract of %s: %w", capID, err)
	}
	top, err := q.MaxContractVersion(ctx, capID)
	if err != nil {
		return nil, nil, fmt.Errorf("storage: read contract versions of %s: %w", capID, err)
	}
	c, i := top+1, int32(1)
	return &c, &i, nil
}

// LatestImplementation reads the newest implementation of one contract
// version of a capability: what a job pinned to that contract runs.
func (s *Store) LatestImplementation(ctx context.Context, capabilityID, orgID, mode string, contractVersion int32) (CapabilityRevision, error) {
	r, err := s.q.LatestImplementation(ctx, sqlcgen.LatestImplementationParams{
		CapabilityID: capabilityID, OrgID: orgID, Mode: mode, ContractVersion: &contractVersion,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return CapabilityRevision{}, ErrNotFound
	}
	if err != nil {
		return CapabilityRevision{}, fmt.Errorf("storage: latest implementation of %s contract %d: %w", capabilityID, contractVersion, err)
	}
	return revisionFromRow(r), nil
}

func revisionFromRow(r sqlcgen.CapabilityRevision) CapabilityRevision {
	return CapabilityRevision{
		ContractVersion: derefInt32(r.ContractVersion), ImplementationVersion: derefInt32(r.ImplementationVersion),
		ContractHash: derefStr(r.ContractHash), Contract: r.Contract, Apps: r.Apps,
		ID: r.ID, CapabilityID: r.CapabilityID, Revision: r.Revision, Description: r.Description,
		Risk: r.Risk, Effect: r.Effect, InputSchema: r.InputSchema, OutputSchema: r.OutputSchema,
		Authorize: r.Authorize, Verify: r.Verify, Idempotency: r.Idempotency, SchemaHash: r.SchemaHash,
		Consequence: r.Consequence, Impacts: r.Impacts, MaterialAmountMinor: r.MaterialAmountMinor,
		Kind: r.Kind, Graph: r.Graph, GraphHash: derefStr(r.GraphHash), CreatedBy: derefStr(r.CreatedBy),
		CreatedAt: r.CreatedAt,
		Title:     r.Title, Summary: r.Summary, Request: r.Request, Reason: r.Reason, MandateID: derefStr(r.MandateID),
	}
}
