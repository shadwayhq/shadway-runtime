package comingsoon

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"

func autodeskConstructionCloud() connectors.Manifest {
	return listing("autodesk_construction_cloud", "Autodesk Construction Cloud", "construction.autodesk.com",
		"Work with issues, RFIs, submittals and documents in Autodesk Construction Cloud.",
		connectors.AuthOAuth2,
		[]connectors.ScopeLevel{{Key: "hub", Label: "Hub"}, {Key: "project", Label: "Project", Parent: "hub"}},
		[]connectors.Object{
			object("issue", "Issue", "Look up, create, update."),
			object("rfi", "RFI", "Look up, create, update."),
			object("submittal", "Submittal", "Look up, update."),
			object("document", "Document", "Look up, upload to a folder."),
		},
		"Design: Autodesk Platform Services three-legged OAuth, scoped hub → project (the ACC account must add the APS app "+
			"as a custom integration). Metadata from issue types, custom attributes and RFI workflows. Triggers: APS webhooks "+
			"(callback with a secret-keyed signature) with an updatedAt poll backstop. Idempotency: look up before create on a "+
			"reference field. Verify: re-read the record.")
}
