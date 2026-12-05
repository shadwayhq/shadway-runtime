package comingsoon

import (
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
)

func TestListingsValidate(t *testing.T) {
	seen := map[string]bool{}
	for _, m := range All() {
		if err := m.Validate(); err != nil {
			t.Errorf("%s: %v", m.ID, err)
		}
		if m.Status != connectors.StatusComingSoon {
			t.Errorf("%s is not coming_soon", m.ID)
		}
		if m.Notes == "" {
			t.Errorf("%s has no design notes", m.ID)
		}
		if strings.Contains(strings.ToLower(m.Name), "teams") {
			t.Errorf("Microsoft Teams is out of scope")
		}
		if seen[m.ID] {
			t.Errorf("%s listed twice", m.ID)
		}
		seen[m.ID] = true
	}
	if len(seen) != 13 {
		t.Errorf("listings = %d, want the 13 confirmed coming-soon apps", len(seen))
	}
}
