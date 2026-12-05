package service

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
)

// Malformed roles are refused before anything is stored, naming the field.
func TestWorkspaceRoleInputIsValidatedFirst(t *testing.T) {
	roles := NewWorkspaceRoles(nil)
	ctx := context.Background()
	cases := []struct {
		name      string
		role      NewRole
		wantParam string
	}{
		{name: "blank name", role: NewRole{Name: "   "}, wantParam: "name"},
		{name: "long name", role: NewRole{Name: strings.Repeat("x", 101)}, wantParam: "name"},
		{name: "long description", role: NewRole{Name: "Ops", Description: strings.Repeat("x", 501)}, wantParam: "description"},
		{name: "blank member", role: NewRole{Name: "Ops", Members: []string{" "}}, wantParam: "members"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := roles.CreateRole(ctx, "org_1", "live", "act_1", tc.role)
			var domainErr *ontology.Error
			if !errors.As(err, &domainErr) || domainErr.Param != tc.wantParam {
				t.Fatalf("err = %v, want invalid %s", err, tc.wantParam)
			}
		})
	}
}

func TestRoleUsersTrimsAndDeduplicatesInOrder(t *testing.T) {
	got, err := roleUsers("users", []string{" b ", "a", "b"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{"b", "a"}) {
		t.Fatalf("users = %v", got)
	}
	if _, err := roleUsers("users", make([]string, 11), 10); err == nil {
		t.Fatal("an oversized list was accepted")
	}
}
