package service

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ResolveCapabilityGrant resolves an exact action or a built-in family. Family
// grants snapshot only active, executable actions; custom actions never become
// authorized merely by sharing a built-in namespace.
func ResolveCapabilityGrant(ctx context.Context, store *storage.Store, orgID, mode, name string) ([]storage.Capability, error) {
	c, err := store.GetCapabilityByName(ctx, name, orgID, mode)
	if err == nil {
		return []storage.Capability{c}, nil
	}
	if !errors.Is(err, storage.ErrNotFound) {
		return nil, err
	}
	if strings.Contains(name, ".") {
		return nil, &CapabilityUnknownError{Name: name}
	}
	var result []storage.Capability
	var afterCreated *time.Time
	var afterID *string
	for {
		page, err := store.ListCapabilities(ctx, orgID, mode, 100, afterCreated, afterID)
		if err != nil {
			return nil, err
		}
		for _, c := range page {
			if c.BuiltIn && c.Status == "active" && c.ExecutionMode == "available" && strings.HasPrefix(c.Name, name+".") {
				result = append(result, c)
			}
		}
		if len(page) < 100 {
			break
		}
		last := page[len(page)-1]
		afterCreated, afterID = &last.CreatedAt, &last.ID
	}
	if len(result) == 0 {
		return nil, &CapabilityUnknownError{Name: name}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}
