package mailboxbind_test

import (
	"slices"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/mailboxbind"
)

// TestManagedActionsAreActivatedAndDeclared locks the catalog contract: every
// action the binding activates is one the provider's vocabulary actually
// declares, and all three mailbox actions — read, send, and reply — now ship.
// A drift here would either activate a capability the channel cannot run or
// silently drop send/reply back to unavailable.
func TestManagedActionsAreActivatedAndDeclared(t *testing.T) {
	declared := map[string]bool{}
	for _, spec := range mailboxbind.Vocabulary().Specs() {
		declared[spec.Name] = true
	}

	got := mailboxbind.ManagedActions()
	want := []string{"mailbox.read_thread", "mailbox.send", "mailbox.reply"}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("ManagedActions = %v, want %v", got, want)
	}

	for _, name := range got {
		if !declared[name] {
			t.Fatalf("activated action %q is not declared in the provider vocabulary", name)
		}
	}
}
