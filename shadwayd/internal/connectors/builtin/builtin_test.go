package builtin

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
)

func TestRegistryBuilds(t *testing.T) {
	r, err := New(Options{})
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	for _, m := range r.List() {
		if m.Status == connectors.StatusComingSoon {
			if _, ok := r.Get(m.ID); ok {
				t.Errorf("%s is coming soon but has an adapter", m.ID)
			}
			continue
		}
		if _, ok := r.Get(m.ID); !ok {
			t.Errorf("%s is available without an adapter", m.ID)
		}
	}
}

func TestCatalogCounts(t *testing.T) {
	r, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	available, soon := 0, 0
	for _, m := range r.List() {
		if m.Status == connectors.StatusComingSoon {
			soon++
		} else {
			available++
		}
	}
	if available != 7 || soon != 13 {
		t.Fatalf("available=%d coming_soon=%d, want 7 and 13", available, soon)
	}
}
