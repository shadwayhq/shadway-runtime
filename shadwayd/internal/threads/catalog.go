package threads

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
)

// catalogTTL bounds how stale a proposal's capability list may be. A
// capability turned on or off shows up in proposals within this window;
// Start reads the catalog fresh, so the cache never authorizes anything.
const catalogTTL = time.Minute

// catalogPages bounds one catalog read. A workspace with more capabilities
// than this has outgrown what fits in a prompt anyway.
const catalogPages = 10

type catalogKey struct {
	orgID string
	mode  string
}

type catalogEntry struct {
	capabilities []Capability
	expires      time.Time
}

// capabilities returns the workspace's catalog for a proposal. Concurrent
// replies in one workspace share one read, and a failed read is never cached.
// The cache is keyed by org and mode only: the catalog is a workspace fact, so
// people in one workspace share an entry, and no entry crosses workspaces.
func (s *Service) capabilities(ctx context.Context, orgID, mode string) ([]Capability, error) {
	key := catalogKey{orgID: orgID, mode: mode}
	for {
		s.catalogMu.Lock()
		if entry, ok := s.catalog[key]; ok && s.now().Before(entry.expires) {
			result := slices.Clone(entry.capabilities)
			s.catalogMu.Unlock()
			return result, nil
		}
		if done, ok := s.catalogPending[key]; ok {
			s.catalogMu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-done:
				continue
			}
		}
		done := make(chan struct{})
		s.catalogPending[key] = done
		s.catalogMu.Unlock()

		capabilities, err := s.fetchCapabilities(ctx, orgID, mode)

		s.catalogMu.Lock()
		delete(s.catalogPending, key)
		if err == nil {
			now := s.now()
			for k, entry := range s.catalog {
				if !now.Before(entry.expires) {
					delete(s.catalog, k)
				}
			}
			// Bounded per process; losing an entry only costs a fresh read.
			if len(s.catalog) >= 1024 {
				for k := range s.catalog {
					delete(s.catalog, k)
					break
				}
			}
			s.catalog[key] = catalogEntry{capabilities: slices.Clone(capabilities), expires: now.Add(catalogTTL)}
		}
		close(done)
		s.catalogMu.Unlock()
		return capabilities, err
	}
}

// fetchCapabilities reads the whole catalog through the same service the
// capabilities endpoint uses.
func (s *Service) fetchCapabilities(ctx context.Context, orgID, mode string) ([]Capability, error) {
	var out []Capability
	after := ""
	for range catalogPages {
		page, err := s.deps.Capabilities.ListCapabilities(ctx, orgID, mode, 100, after)
		if err != nil {
			return nil, err
		}
		for _, c := range page.Capabilities {
			out = append(out, Capability{Name: c.Name, Description: c.Description, Status: c.Status, ExecutionMode: c.ExecutionMode, Recipe: c.GraphHash != ""})
		}
		if !page.HasMore {
			s.markUngranted(ctx, orgID, mode, out)
			return out, nil
		}
		after = page.NextCursor
	}
	return nil, errors.New("threads: capability catalog exceeds context limit")
}

// markUngranted marks a cataloged service the workspace can't use (its add-on
// is off, or this deployment has no provider for it) as unavailable. The
// catalog lists a service whether or not the workspace has it, and a turn
// that plans with one gets refused at start with nothing done.
func (s *Service) markUngranted(ctx context.Context, orgID, mode string, catalog []Capability) {
	if s.deps.Grants == nil {
		return
	}
	for i, c := range catalog {
		if c.Recipe || c.Status != "active" || c.ExecutionMode == "unavailable" {
			continue
		}
		err := s.deps.Grants.CheckCapabilityGrant(ctx, orgID, mode, c.Name)
		var avail *service.CapabilityAvailabilityError
		switch {
		case errors.As(err, &avail):
			catalog[i].ExecutionMode = "unavailable"
		case err != nil:
			// A failed check leaves the service offered; the start checks
			// again and refuses with a clear reason if it must.
			s.log.Warn("threads: capability grant check failed", "capability", c.Name, "error", err)
		}
	}
}
