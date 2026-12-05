package comingsoon

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"

func jira() connectors.Manifest {
	return listing("jira", "Jira", "atlassian.com",
		"Create and update Jira issues and react to issue changes.",
		connectors.AuthOAuth2,
		[]connectors.ScopeLevel{{Key: "site", Label: "Site"}, {Key: "project", Label: "Project", Parent: "site"}},
		[]connectors.Object{
			object("issue", "Issue", "Look up (JQL), create, update, transition."),
			object("comment", "Comment", "Create, look up."),
		},
		"Design: Atlassian OAuth 2.0 (3LO) with the accessible-resources site picker; metadata from createmeta and field "+
			"configuration (custom fields). Webhooks registered per app with a JQL filter; an updated >= poll is the backstop. "+
			"Idempotency: look up before create on an entity property holding our marker. Verify: re-read the issue.")
}
