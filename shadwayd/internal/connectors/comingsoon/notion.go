package comingsoon

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"

func notion() connectors.Manifest {
	return listing("notion", "Notion", "notion.so",
		"Look up, create and update pages and database rows in Notion.",
		connectors.AuthOAuth2,
		[]connectors.ScopeLevel{{Key: "database", Label: "Database"}},
		[]connectors.Object{
			object("page", "Page", "A page or database row: look up, create, update."),
			object("database", "Database", "A database whose properties become fields."),
		},
		"Design: public integration OAuth (the person picks which pages to share); metadata from the database's properties "+
			"(select options become picklists). Webhooks (page and database events) with a last_edited_time poll backstop. "+
			"Idempotency: look up before create on a marker property. Verify: re-read the page's properties.")
}
