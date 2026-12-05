package service

import (
	"context"
	"time"

	"github.com/shadwayhq/shadway-runtime/source"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcecatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Sources is the use-cases behind the source endpoints. Every read ensures
// the organization's built-in sources exist first, so a fresh organization
// sees its public web and upload sources without any setup call.
type Sources struct {
	catalog *sourcecatalog.Catalog
}

// NewSources builds the source use-cases.
func NewSources(catalog *sourcecatalog.Catalog) *Sources {
	return &Sources{catalog: catalog}
}

// SourcePage is one page of instances plus whether more follow and the
// resume cursor.
type SourcePage struct {
	Sources    []storage.SourceInstance
	HasMore    bool
	NextCursor string
}

// List returns the caller's sources oldest first. The whole catalog is a
// few rows per organization, so the page is cut in memory.
func (s *Sources) List(ctx context.Context, orgID, mode string, limit int, after string) (SourcePage, error) {
	afterCreated, afterID, err := decodeAfter(after)
	if err != nil {
		return SourcePage{}, err
	}
	all, err := s.catalog.List(ctx, orgID, mode)
	if err != nil {
		return SourcePage{}, err
	}
	rows := all
	if afterCreated != nil {
		rows = rows[:0:0]
		for _, si := range all {
			created, id := si.Instance.CreatedAt, si.Instance.ID
			if created.After(*afterCreated) || (created.Equal(*afterCreated) && id > *afterID) {
				rows = append(rows, si)
			}
		}
	}
	page, hasMore, next := paginate(rows, limit, func(si storage.SourceInstance) (time.Time, string) {
		return si.Instance.CreatedAt, si.Instance.ID
	})
	return SourcePage{Sources: page, HasMore: hasMore, NextCursor: next}, nil
}

// Get reads one source within the caller's organization and mode.
func (s *Sources) Get(ctx context.Context, orgID, mode, id string) (storage.SourceInstance, error) {
	return s.catalog.Get(ctx, orgID, mode, id)
}

// Update applies an operator change.
func (s *Sources) Update(ctx context.Context, orgID, mode, id string, status source.Status, scope *source.Scope) (storage.SourceInstance, error) {
	return s.catalog.Update(ctx, orgID, mode, id, sourcecatalog.Update{Status: status, Scope: scope})
}
