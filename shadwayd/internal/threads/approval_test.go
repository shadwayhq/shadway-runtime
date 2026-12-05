package threads

import (
	"slices"
	"testing"
)

// The card says what Start grants and that the workspace's rules decide what
// asks first; it never lists actions that ask, since the rules are read live.
func TestDescribeAuthorityDefersToTheRules(t *testing.T) {
	card := Summary{Capabilities: []string{"email.send", "browser.run"}}
	describeAuthority(&card)
	if !slices.Equal(card.AsksBefore, []string{asksBeforeRules}) || len(card.CanDo) != 3 {
		t.Fatalf("card = %+v", card)
	}
}
