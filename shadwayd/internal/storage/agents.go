package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// Agent is the current definition of a reusable reasoning configuration — the
// head that new mandates read. The fields a mandate pins (name, model,
// instructions, capabilities) are mirrored here from the agent's current
// revision; status and metadata are head-only and never pinned.
type Agent struct {
	ID               string
	OrgID            string
	Mode             string
	Name             string
	Model            string
	Instructions     string
	Capabilities     []string
	CapabilityConfig []byte
	Status           string
	Kind             string
	Visibility       string
	ManagedBy        string
	ActorID          *string
	CurrentRevision  int32
	Metadata         []byte
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// NewAgent holds the fields to create an agent. The first revision is written
// from these same values, so the head and revision 1 always agree.
type NewAgent struct {
	// ID is the agent's id when the caller reserved one, so a retried create
	// converges on one agent; empty mints a fresh id.
	ID               string
	Kind             string
	Visibility       string
	ManagedBy        string
	OrgID            string
	Mode             string
	Name             string
	Model            string
	Instructions     string
	Capabilities     []string
	CapabilityConfig []byte
	Metadata         []byte
}

// CreateAgent inserts the head and its first revision in one transaction, so an
// agent never exists without the revision a mandate could pin.
func (s *Store) CreateAgent(ctx context.Context, n NewAgent) (Agent, error) {
	if n.Kind == "" {
		n.Kind = "reusable"
	}
	if n.Visibility == "" {
		n.Visibility = "directory"
	}
	if n.ManagedBy == "" {
		n.ManagedBy = "user"
	}
	id := n.ID
	if id == "" {
		id = ids.New("agt")
	}
	// capabilities is a non-null column; a nil slice means "none", so store it as
	// the empty array rather than letting it reach the driver as SQL NULL.
	capabilities := n.Capabilities
	if capabilities == nil {
		capabilities = []string{}
	}
	capabilityConfig := n.CapabilityConfig
	if len(capabilityConfig) == 0 {
		capabilityConfig = []byte(`{}`)
	}
	var head sqlcgen.Agent
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		var err error
		head, err = q.InsertAgent(ctx, sqlcgen.InsertAgentParams{
			ID: id, OrgID: n.OrgID, Mode: n.Mode, Name: n.Name, Model: n.Model,
			Instructions: n.Instructions, Capabilities: capabilities,
			CapabilityConfig: capabilityConfig, Metadata: n.Metadata,
			Kind: n.Kind, Visibility: n.Visibility, ManagedBy: n.ManagedBy,
		})
		if isUniqueViolation(err, "agents_pkey") {
			return ErrAlreadyExists
		}
		if err != nil {
			return fmt.Errorf("storage: insert agent %s: %w", id, err)
		}
		if _, err = q.InsertAgentRevision(ctx, sqlcgen.InsertAgentRevisionParams{
			ID: ids.New("agr"), AgentID: id, Revision: 1, Name: n.Name, Model: n.Model,
			Instructions: n.Instructions, Capabilities: capabilities, CapabilityConfig: capabilityConfig,
		}); err != nil {
			return fmt.Errorf("storage: insert agent revision 1 for %s: %w", id, err)
		}
		return nil
	})
	if err != nil {
		return Agent{}, err
	}
	return agentFromRow(head), nil
}

// GetAgent reads one agent's head within an organization and mode.
func (s *Store) GetAgent(ctx context.Context, id, orgID, mode string) (Agent, error) {
	row, err := s.q.GetAgent(ctx, sqlcgen.GetAgentParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return Agent{}, ErrNotFound
	}
	if err != nil {
		return Agent{}, fmt.Errorf("storage: get agent %s: %w", id, err)
	}
	return agentFromRow(row), nil
}

// GetAgentRevisionID resolves the immutable revision row a mandate pins from an
// agent id and revision number. The mandate-create service pins this agr_ id so a
// running mandate references the exact revision it was created against, even after
// the head advances.
func (s *Store) GetAgentRevisionID(ctx context.Context, agentID string, revision int32) (string, error) {
	id, err := s.q.GetAgentRevisionID(ctx, sqlcgen.GetAgentRevisionIDParams{AgentID: agentID, Revision: revision})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("storage: get agent revision %s r%d: %w", agentID, revision, err)
	}
	return id, nil
}

// AgentPatch is the set of agent fields a caller may change. A nil field is left
// untouched. A change to any pinned field (name, model, instructions,
// capabilities) cuts a new immutable revision; a status- or metadata-only change
// does not.
type AgentPatch struct {
	Name             *string
	Model            *string
	Instructions     *string
	Capabilities     *[]string
	CapabilityConfig []byte
	Status           *string
	Metadata         []byte
}

// UpdateAgent applies a patch and returns the updated head. It runs in one
// transaction that locks the head first: it reads the current values, coalesces
// the patch over them, and — only if a pinned field actually changed — appends
// the next revision and bumps current_revision. This is the invariant a mandate
// depends on: editing an agent's instructions today must not silently alter the
// agent a running mandate pinned yesterday.
func (s *Store) UpdateAgent(ctx context.Context, id, orgID, mode string, patch AgentPatch) (Agent, error) {
	var out sqlcgen.Agent
	err := s.withTx(ctx, func(q *sqlcgen.Queries) error {
		cur, err := q.GetAgentForUpdate(ctx, sqlcgen.GetAgentForUpdateParams{ID: id, OrgID: orgID, Mode: mode})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: lock agent %s: %w", id, err)
		}

		name := coalesce(patch.Name, cur.Name)
		model := coalesce(patch.Model, cur.Model)
		instructions := coalesce(patch.Instructions, cur.Instructions)
		capabilities := cur.Capabilities
		if patch.Capabilities != nil {
			capabilities = *patch.Capabilities
		}
		capabilityConfig := cur.CapabilityConfig
		if patch.CapabilityConfig != nil {
			capabilityConfig = patch.CapabilityConfig
		}
		status := coalesce(patch.Status, cur.Status)
		metadata := cur.Metadata
		if patch.Metadata != nil {
			metadata = patch.Metadata
		}

		revision := cur.CurrentRevision
		// capability_config is a pinned field: a mandate must reproduce the exact
		// configuration in force when it started, so a change to it cuts a revision.
		// The comparison is JSON-semantic — the stored jsonb is re-normalized with
		// whitespace the caller's compact bytes lack, so a byte compare would cut a
		// spurious revision on an unchanged config.
		pinnedChanged := name != cur.Name || model != cur.Model ||
			instructions != cur.Instructions || !slices.Equal(capabilities, cur.Capabilities) ||
			!jsonEqual(capabilityConfig, cur.CapabilityConfig)
		if pinnedChanged {
			revision = cur.CurrentRevision + 1
			if _, err := q.InsertAgentRevision(ctx, sqlcgen.InsertAgentRevisionParams{
				ID: ids.New("agr"), AgentID: id, Revision: revision, Name: name, Model: model,
				Instructions: instructions, Capabilities: capabilities, CapabilityConfig: capabilityConfig,
			}); err != nil {
				return fmt.Errorf("storage: append agent revision %d for %s: %w", revision, id, err)
			}
		}

		out, err = q.UpdateAgentHead(ctx, sqlcgen.UpdateAgentHeadParams{
			ID: id, OrgID: orgID, Mode: mode, Name: name, Model: model, Instructions: instructions,
			Capabilities: capabilities, Status: status, Metadata: metadata, CurrentRevision: revision,
			CapabilityConfig: capabilityConfig,
		})
		if err != nil {
			return fmt.Errorf("storage: update agent head %s: %w", id, err)
		}
		return nil
	})
	if err != nil {
		return Agent{}, err
	}
	return agentFromRow(out), nil
}

// ListAgents returns up to limit agents for an org and mode, newest first,
// resuming strictly after the (afterCreated, afterID) cursor when set.
func (s *Store) ListAgents(ctx context.Context, orgID, mode string, limit int32, afterCreated *time.Time, afterID *string) ([]Agent, error) {
	rows, err := s.q.ListAgents(ctx, sqlcgen.ListAgentsParams{
		OrgID: orgID, Mode: mode, Limit: limit, AfterCreated: afterCreated, AfterID: afterID,
	})
	if err != nil {
		return nil, fmt.Errorf("storage: list agents for %s/%s: %w", orgID, mode, err)
	}
	agents := make([]Agent, len(rows))
	for i, row := range rows {
		agents[i] = agentFromRow(row)
	}
	return agents, nil
}

func agentFromRow(row sqlcgen.Agent) Agent {
	return Agent{
		ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, Name: row.Name, Model: row.Model,
		Instructions: row.Instructions, Capabilities: row.Capabilities,
		CapabilityConfig: row.CapabilityConfig, Status: row.Status,
		Kind: row.Kind, Visibility: row.Visibility, ManagedBy: row.ManagedBy,
		ActorID: row.ActorID, CurrentRevision: row.CurrentRevision, Metadata: row.Metadata,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
	}
}

// jsonEqual reports whether two JSON documents are semantically equal, ignoring
// whitespace and key order — the comparison the pinned-config revision check
// needs, since jsonb round-trips reformat the stored bytes. Unparseable input on
// either side falls back to a byte compare.
func jsonEqual(a, b []byte) bool {
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		return string(a) == string(b)
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		return string(a) == string(b)
	}
	return reflect.DeepEqual(av, bv)
}

// coalesce returns *p when the patch supplies it, else the stored fallback.
func coalesce(p *string, fallback string) string {
	if p != nil {
		return *p
	}
	return fallback
}
