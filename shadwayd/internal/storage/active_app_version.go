package storage

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// GetActiveAppVersion returns the application version the last deploy rolled
// out, or ErrNotFound when no deploy has named one.
func (s *Store) GetActiveAppVersion(ctx context.Context) (string, error) {
	v, err := s.q.GetActiveAppVersion(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("storage: get active app version: %w", err)
	}
	return v, nil
}

// SetActiveAppVersion names the application version that takes new work. The
// deploy writes it once traffic has moved; tests use it to supersede a runtime.
func (s *Store) SetActiveAppVersion(ctx context.Context, version string) error {
	if err := s.q.SetActiveAppVersion(ctx, version); err != nil {
		return fmt.Errorf("storage: set active app version: %w", err)
	}
	return nil
}
