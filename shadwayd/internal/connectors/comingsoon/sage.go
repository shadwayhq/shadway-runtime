package comingsoon

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"

func sage300CRE() connectors.Manifest {
	return listing("sage_300_cre", "Sage 300 CRE", "sage.com",
		"Work with jobs, AP invoices and commitments in Sage 300 Construction and Real Estate.",
		connectors.AuthAPIToken,
		[]connectors.ScopeLevel{{Key: "company", Label: "Company"}},
		[]connectors.Object{
			object("job", "Job", "Look up."),
			object("ap_invoice", "AP invoice", "Look up, create."),
			object("commitment", "Commitment", "Look up."),
			object("vendor", "Vendor", "Look up."),
		},
		"Design (plan §5.3): usually installed on-premises or hosted, with no public cloud REST API. Wire it through a "+
			"unified construction-accounting API provider or a Shadway Relay agent (out of scope for now); decide when the "+
			"first customer needs it. Until then a \"Use a website\" node or a CSV/file hand-off covers it.")
}
