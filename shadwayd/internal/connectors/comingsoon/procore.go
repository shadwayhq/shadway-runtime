package comingsoon

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"

func procore() connectors.Manifest {
	return listing("procore", "Procore", "procore.com",
		"Work with RFIs, submittals, change orders, commitments, daily logs and the directory in Procore.",
		connectors.AuthOAuth2,
		[]connectors.ScopeLevel{{Key: "company", Label: "Company"}, {Key: "project", Label: "Project", Parent: "company"}},
		[]connectors.Object{
			object("rfi", "RFI", "Look up, create, update."),
			object("submittal", "Submittal", "Look up, create, update."),
			object("change_order", "Change order", "Look up, create."),
			object("commitment", "Commitment", "Look up (subcontracts and purchase orders)."),
			object("daily_log", "Daily log", "Look up, create."),
			object("directory_entry", "Directory entry", "Look up people and companies."),
		},
		"Design (plan §5.3): OAuth2 authorization code, scoped company → project; every request carries Procore-Company-Id. "+
			"Triggers: Procore webhooks (hooks per project with resource/event filters) with an updated_at poll backstop. "+
			"Idempotency: look up before create on a reference field (an RFI's subject plus our marker in a custom field). "+
			"Verify: re-read the record. Amount fields on change orders and commitments carry the amount role.")
}
