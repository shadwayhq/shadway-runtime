package comingsoon

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"

func linear() connectors.Manifest {
	return listing("linear", "Linear", "linear.app",
		"Create and update Linear issues and react to issue changes.",
		connectors.AuthOAuth2,
		[]connectors.ScopeLevel{{Key: "team", Label: "Team"}},
		[]connectors.Object{
			object("issue", "Issue", "Look up, create, update."),
			object("comment", "Comment", "Create, look up."),
		},
		"Design: OAuth2 against the GraphQL API; metadata from the team's workflow states, labels and custom fields. "+
			"Webhooks signed with HMAC-SHA256 (Linear-Signature) and an updatedAt poll backstop. Idempotency: Linear accepts a "+
			"client-supplied issue id (UUID derived from the key), so external_id. Verify: re-read the issue.")
}
