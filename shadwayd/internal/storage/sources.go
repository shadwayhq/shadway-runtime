package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// SourceInstance is a source instance row with its mode, which the core
// source.Instance does not carry.
type SourceInstance struct {
	Instance  source.Instance
	Mode      string
	UpdatedAt time.Time
}

// InsertSourceInstance creates an instance. Inserting an id that exists is a
// no-op; read the row back to see which one holds.
func (s *Store) InsertSourceInstance(ctx context.Context, si SourceInstance) error {
	inst := si.Instance
	scope, descriptor, err := marshalInstance(inst)
	if err != nil {
		return err
	}
	err = s.q.InsertSourceInstance(ctx, sqlcgen.InsertSourceInstanceParams{
		ID: inst.ID, OrgID: inst.OrgID, Mode: si.Mode, Kind: string(inst.Kind), ConnectionID: inst.ConnectionID,
		Status: string(inst.Status), Scope: scope, Descriptor: descriptor, DisplayName: inst.DisplayName,
		CreatedAt: inst.CreatedAt, LastVerifiedAt: optionalTime(inst.LastVerifiedAt),
	})
	if err != nil {
		return fmt.Errorf("storage: insert source instance %s: %w", inst.ID, err)
	}
	return nil
}

// GetSourceInstance reads one instance within an organization and mode.
func (s *Store) GetSourceInstance(ctx context.Context, id, orgID, mode string) (SourceInstance, error) {
	row, err := s.q.GetSourceInstance(ctx, sqlcgen.GetSourceInstanceParams{ID: id, OrgID: orgID, Mode: mode})
	if errors.Is(err, pgx.ErrNoRows) {
		return SourceInstance{}, ErrNotFound
	}
	if err != nil {
		return SourceInstance{}, fmt.Errorf("storage: get source instance %s: %w", id, err)
	}
	return instanceFromRow(row)
}

// ListSourceInstances returns every instance of an organization in one mode,
// oldest first.
func (s *Store) ListSourceInstances(ctx context.Context, orgID, mode string) ([]SourceInstance, error) {
	rows, err := s.q.ListSourceInstances(ctx, sqlcgen.ListSourceInstancesParams{OrgID: orgID, Mode: mode})
	if err != nil {
		return nil, fmt.Errorf("storage: list source instances for %s: %w", orgID, err)
	}
	out := make([]SourceInstance, 0, len(rows))
	for _, row := range rows {
		si, err := instanceFromRow(row)
		if err != nil {
			return nil, err
		}
		out = append(out, si)
	}
	return out, nil
}

// FindSourceInstanceByConnection reads the instance of one kind that runs
// under a connection.
func (s *Store) FindSourceInstanceByConnection(ctx context.Context, orgID, mode string, kind source.Kind, connectionID string) (SourceInstance, error) {
	row, err := s.q.FindSourceInstanceByConnection(ctx, sqlcgen.FindSourceInstanceByConnectionParams{
		OrgID: orgID, Mode: mode, Kind: string(kind), ConnectionID: connectionID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return SourceInstance{}, ErrNotFound
	}
	if err != nil {
		return SourceInstance{}, fmt.Errorf("storage: find source instance for connection %s: %w", connectionID, err)
	}
	return instanceFromRow(row)
}

// UpdateSourceInstance writes the mutable fields: status, ceiling scope,
// descriptor, display name, and verification time (kept when zero).
func (s *Store) UpdateSourceInstance(ctx context.Context, si SourceInstance) (SourceInstance, error) {
	inst := si.Instance
	scope, descriptor, err := marshalInstance(inst)
	if err != nil {
		return SourceInstance{}, err
	}
	row, err := s.q.UpdateSourceInstance(ctx, sqlcgen.UpdateSourceInstanceParams{
		ID: inst.ID, OrgID: inst.OrgID, Mode: si.Mode, Status: string(inst.Status), Scope: scope,
		Descriptor: descriptor, DisplayName: inst.DisplayName, UpdatedAt: si.UpdatedAt,
		LastVerifiedAt: optionalTime(inst.LastVerifiedAt),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return SourceInstance{}, ErrNotFound
	}
	if err != nil {
		return SourceInstance{}, fmt.Errorf("storage: update source instance %s: %w", inst.ID, err)
	}
	return instanceFromRow(row)
}

// RetrievalRequest is the operator-facing account of one search or fetch.
type RetrievalRequest struct {
	ID               string
	OrgID            string
	Mode             string
	TaskID           string
	OperationID      string
	SourceInstanceID string
	Kind             string
	Allowed          bool
	Reason           string
	RequestDigest    string
	CandidateCount   int
	ArtifactID       string
	CostNanoUSD      int64
	Error            string
	CreatedAt        time.Time
}

// InsertRetrievalRequest records one request. A replay of the same
// operation is a no-op.
func (s *Store) InsertRetrievalRequest(ctx context.Context, r RetrievalRequest) error {
	err := s.q.InsertRetrievalRequest(ctx, sqlcgen.InsertRetrievalRequestParams{
		ID: r.ID, OrgID: r.OrgID, Mode: r.Mode, TaskID: r.TaskID, OperationID: r.OperationID,
		SourceInstanceID: r.SourceInstanceID, Kind: r.Kind, Allowed: r.Allowed, Reason: r.Reason,
		RequestDigest: r.RequestDigest, CandidateCount: int32(r.CandidateCount), ArtifactID: optional(r.ArtifactID),
		CostNanoUsd: r.CostNanoUSD, Error: r.Error, CreatedAt: r.CreatedAt,
	})
	if err != nil {
		return fmt.Errorf("storage: insert retrieval request %s: %w", r.ID, err)
	}
	return nil
}

// ListRetrievalRequests returns one task's requests, oldest first.
func (s *Store) ListRetrievalRequests(ctx context.Context, taskID, orgID, mode string) ([]RetrievalRequest, error) {
	rows, err := s.q.ListRetrievalRequests(ctx, sqlcgen.ListRetrievalRequestsParams{TaskID: taskID, OrgID: orgID, Mode: mode})
	if err != nil {
		return nil, fmt.Errorf("storage: list retrieval requests for %s: %w", taskID, err)
	}
	out := make([]RetrievalRequest, 0, len(rows))
	for _, row := range rows {
		out = append(out, RetrievalRequest{
			ID: row.ID, OrgID: row.OrgID, Mode: row.Mode, TaskID: row.TaskID, OperationID: row.OperationID,
			SourceInstanceID: row.SourceInstanceID, Kind: row.Kind, Allowed: row.Allowed, Reason: row.Reason,
			RequestDigest: row.RequestDigest, CandidateCount: int(row.CandidateCount), ArtifactID: deref(row.ArtifactID),
			CostNanoUSD: row.CostNanoUsd, Error: row.Error, CreatedAt: row.CreatedAt,
		})
	}
	return out, nil
}

func marshalInstance(inst source.Instance) (scope, descriptor []byte, err error) {
	scope, err = json.Marshal(inst.Scope)
	if err != nil {
		return nil, nil, fmt.Errorf("storage: marshal source scope: %w", err)
	}
	descriptor, err = json.Marshal(inst.Descriptor)
	if err != nil {
		return nil, nil, fmt.Errorf("storage: marshal source descriptor: %w", err)
	}
	return scope, descriptor, nil
}

func instanceFromRow(row sqlcgen.SourceInstance) (SourceInstance, error) {
	si := SourceInstance{
		Instance: source.Instance{
			ID: row.ID, OrgID: row.OrgID, Kind: source.Kind(row.Kind), ConnectionID: row.ConnectionID,
			Status: source.Status(row.Status), DisplayName: row.DisplayName, CreatedAt: row.CreatedAt,
		},
		Mode: row.Mode, UpdatedAt: row.UpdatedAt,
	}
	if row.LastVerifiedAt != nil {
		si.Instance.LastVerifiedAt = *row.LastVerifiedAt
	}
	if err := json.Unmarshal(row.Scope, &si.Instance.Scope); err != nil {
		return SourceInstance{}, fmt.Errorf("storage: decode source scope for %s: %w", row.ID, err)
	}
	if err := json.Unmarshal(row.Descriptor, &si.Instance.Descriptor); err != nil {
		return SourceInstance{}, fmt.Errorf("storage: decode source descriptor for %s: %w", row.ID, err)
	}
	return si, nil
}

func optionalTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
