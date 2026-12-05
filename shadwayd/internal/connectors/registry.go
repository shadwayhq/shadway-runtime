package connectors

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// StaticRegistry is a fixed set of connectors plus coming-soon catalog
// entries. It is built once at startup and is safe for concurrent reads.
type StaticRegistry struct {
	connectors map[string]Connector
	manifests  []Manifest
}

var _ Registry = (*StaticRegistry)(nil)

// NewRegistry validates every manifest and returns a registry over them.
// Adapters must declare available or beta; listings must declare coming_soon.
// Ids are unique across both.
func NewRegistry(adapters []Connector, listings []Manifest) (*StaticRegistry, error) {
	r := &StaticRegistry{connectors: make(map[string]Connector, len(adapters))}
	seen := make(map[string]bool, len(adapters)+len(listings))
	var errs []error
	for _, c := range adapters {
		m := c.Manifest()
		if err := m.Validate(); err != nil {
			errs = append(errs, err)
			continue
		}
		if m.Status == StatusComingSoon {
			errs = append(errs, fmt.Errorf("connector %s: an adapter cannot be coming_soon", m.ID))
			continue
		}
		if seen[m.ID] {
			errs = append(errs, fmt.Errorf("connector %s: declared twice", m.ID))
			continue
		}
		seen[m.ID] = true
		r.connectors[m.ID] = c
		r.manifests = append(r.manifests, m)
	}
	for _, m := range listings {
		if err := m.Validate(); err != nil {
			errs = append(errs, err)
			continue
		}
		if m.Status != StatusComingSoon {
			errs = append(errs, fmt.Errorf("connector %s: a listing without an adapter must be coming_soon", m.ID))
			continue
		}
		if seen[m.ID] {
			errs = append(errs, fmt.Errorf("connector %s: declared twice", m.ID))
			continue
		}
		seen[m.ID] = true
		r.manifests = append(r.manifests, m)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	slices.SortFunc(r.manifests, func(a, b Manifest) int {
		if a.Status == StatusComingSoon && b.Status != StatusComingSoon {
			return 1
		}
		if b.Status == StatusComingSoon && a.Status != StatusComingSoon {
			return -1
		}
		return strings.Compare(a.Name, b.Name)
	})
	return r, nil
}

// Get returns the adapter for id. Coming-soon entries have none.
func (r *StaticRegistry) Get(id string) (Connector, bool) {
	c, ok := r.connectors[id]
	return c, ok
}

// List returns every manifest, buildable ones first, each group by name.
func (r *StaticRegistry) List() []Manifest {
	return slices.Clone(r.manifests)
}

// Manifest returns the manifest for id, including coming-soon entries.
func (r *StaticRegistry) Manifest(id string) (Manifest, bool) {
	for _, m := range r.manifests {
		if m.ID == id {
			return m, true
		}
	}
	return Manifest{}, false
}
