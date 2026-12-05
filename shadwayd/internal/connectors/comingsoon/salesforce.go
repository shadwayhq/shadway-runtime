package comingsoon

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"

func salesforce() connectors.Manifest {
	return listing("salesforce", "Salesforce", "salesforce.com",
		"Look up, create and update Salesforce records, including custom objects and fields.",
		connectors.AuthOAuth2,
		nil,
		[]connectors.Object{
			object("account", "Account", "Look up, create, update."),
			object("contact", "Contact", "Look up, create, update."),
			object("opportunity", "Opportunity", "Look up, create, update."),
			object("case", "Case", "Look up, create, update."),
			object("custom_object", "Custom object", "Any sObject from describe."),
		},
		"Design: OAuth web server flow with PKCE against the org's My Domain; metadata from describeGlobal and sObject describe "+
			"(custom fields and picklists included). Triggers: Change Data Capture or Platform Events where licensed, else a "+
			"SystemModstamp poll. Idempotency: upsert on an external ID field (Shadway_Key__c) — the cleanest external_id strategy "+
			"in the catalog. Verify: re-read the record by id.")
}
