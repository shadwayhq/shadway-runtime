package comingsoon

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"

func trimble() connectors.Manifest {
	return listing("trimble_viewpoint", "Trimble Viewpoint", "viewpoint.com",
		"Work with jobs, AP invoices and subcontracts in Viewpoint Vista and Spectrum.",
		connectors.AuthOAuth2,
		[]connectors.ScopeLevel{{Key: "edition", Label: "Edition", Description: "Vista or Spectrum"}, {Key: "company", Label: "Company", Parent: "edition"}},
		[]connectors.Object{
			object("job", "Job", "Look up."),
			object("ap_invoice", "AP invoice", "Look up, create."),
			object("subcontract", "Subcontract", "Look up."),
			object("vendor", "Vendor", "Look up."),
		},
		"Design (plan §5.3): reached through Trimble's integration platform (App Xchange) or the product APIs, depending on "+
			"the customer's edition. The manifest's auth and metadata differ per edition; the objects stay the same, so one "+
			"connector declares per-edition auth and a metadata adapter. Idempotency: look up before create on the invoice "+
			"number and vendor. Verify: re-read by key.")
}
