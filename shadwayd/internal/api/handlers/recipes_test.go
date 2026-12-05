package handlers

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
)

func TestRecipePermissions(t *testing.T) {
	cases := []struct {
		name        string
		principal   reqctx.Principal
		wantPublish bool
	}{
		{"api key", reqctx.Principal{APIKeyID: "ak_1"}, true},
		{"member", reqctx.Principal{HumanUserID: "user"}, false},
		{"builder", reqctx.Principal{HumanUserID: "user", Builder: true}, false},
		{"publisher", reqctx.Principal{HumanUserID: "user", Publisher: true}, true},
		{"admin", reqctx.Principal{HumanUserID: "user", OrgAdmin: true}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := requirePublisher(tc.principal) == nil; got != tc.wantPublish {
				t.Errorf("publish allowed = %v, want %v", got, tc.wantPublish)
			}
		})
	}
}
