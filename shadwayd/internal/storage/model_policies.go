package storage

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage/sqlcgen"
)

// ModelPolicy is a workspace's stored model policy. A nil AllowedModels means
// every catalog model; a nil DefaultModel means the deployment default.
type ModelPolicy struct {
	DefaultModel     *string
	AllowedModels    []string
	CustomerKeysOnly bool
	UpdatedAt        time.Time
}

// ModelPolicy returns the organization's stored policy, or ErrNotFound when
// it never set one.
func (s *Store) ModelPolicy(ctx context.Context, orgID string) (ModelPolicy, error) {
	row, err := s.q.GetModelPolicy(ctx, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ModelPolicy{}, ErrNotFound
	}
	if err != nil {
		return ModelPolicy{}, err
	}
	return ModelPolicy{DefaultModel: row.DefaultModel, AllowedModels: row.AllowedModels, CustomerKeysOnly: row.CustomerKeysOnly, UpdatedAt: row.UpdatedAt}, nil
}

// PutModelPolicy replaces the organization's policy. The caller validates it;
// the table only enforces the allowlist's size.
func (s *Store) PutModelPolicy(ctx context.Context, orgID, updatedBy string, p ModelPolicy) (ModelPolicy, error) {
	row, err := s.q.PutModelPolicy(ctx, sqlcgen.PutModelPolicyParams{
		OrgID: orgID, DefaultModel: p.DefaultModel, AllowedModels: p.AllowedModels,
		CustomerKeysOnly: p.CustomerKeysOnly, UpdatedBy: updatedBy,
	})
	if err != nil {
		return ModelPolicy{}, err
	}
	return ModelPolicy{DefaultModel: row.DefaultModel, AllowedModels: row.AllowedModels, CustomerKeysOnly: row.CustomerKeysOnly, UpdatedAt: row.UpdatedAt}, nil
}
