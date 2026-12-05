package shadway

import "testing"

// TestActionCapability pins the namespace convention every layer relies on: the
// gateway's capability scoping and the agent loop's grant routing must read the
// same namespace off the same name, so its edge cases are contract, not trivia.
func TestActionCapability(t *testing.T) {
	cases := []struct {
		name string
		want string
	}{
		{"email.send", "email"},
		{"browser.start_run", "browser"},
		// Nested segments belong to the first namespace; capabilities are one level.
		{"email.send.now", "email"},
		// No namespace, no capability — such an action cannot pass a scoped mandate
		// and cannot be routed by grant.
		{"send", ""},
		// A leading dot is a malformed name, not an empty-string capability.
		{".send", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := (Action{Name: tc.name}).Capability(); got != tc.want {
			t.Errorf("Action{Name: %q}.Capability() = %q, want %q", tc.name, got, tc.want)
		}
	}
}
