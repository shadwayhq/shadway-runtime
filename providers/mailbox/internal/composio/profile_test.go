package composio

import "testing"

func TestProfileAddress(t *testing.T) {
	cases := []struct {
		name string
		data map[string]any
		want string
	}{
		{name: "gmail", data: map[string]any{"emailAddress": "owner@gmail.com"}, want: "owner@gmail.com"},
		{name: "wrapped", data: map[string]any{"response_data": map[string]any{"emailAddress": "owner@gmail.com"}}, want: "owner@gmail.com"},
		{name: "outlook mail", data: map[string]any{"mail": "owner@contoso.com", "userPrincipalName": "upn@contoso.com"}, want: "owner@contoso.com"},
		{name: "outlook upn", data: map[string]any{"userPrincipalName": "upn@contoso.com"}, want: "upn@contoso.com"},
		{name: "not an address", data: map[string]any{"emailAddress": "someone"}},
		{name: "empty", data: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := profileAddress(tc.data); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
