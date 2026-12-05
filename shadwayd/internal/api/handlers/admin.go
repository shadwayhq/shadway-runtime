package handlers

import (
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
)

// requireWorkspaceAdmin guards changes that reach everyone in a workspace: its
// name, where its webhooks deliver, and what the vault may release. The
// dashboard now calls the API from the browser with each person's own session,
// so the rule Clerk shows (only admins change these) is enforced here rather
// than in a server the browser no longer goes through. API keys act for the
// workspace and are not gated.
func requireWorkspaceAdmin(p reqctx.Principal, action string) error {
	if p.HumanUserID == "" || p.OrgAdmin {
		return nil
	}
	return apierror.New(apierror.CodeAuthorityLimitExceeded, "Only workspace admins can "+action+".")
}
