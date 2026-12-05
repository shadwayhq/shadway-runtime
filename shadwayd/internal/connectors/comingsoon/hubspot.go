package comingsoon

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"

func hubspot() connectors.Manifest {
	return listing("hubspot", "HubSpot", "hubspot.com",
		"Look up, create and update HubSpot CRM records.",
		connectors.AuthOAuth2,
		nil,
		[]connectors.Object{
			object("contact", "Contact", "Look up, create, update."),
			object("company", "Company", "Look up, create, update."),
			object("deal", "Deal", "Look up, create, update."),
			object("ticket", "Ticket", "Look up, create, update."),
		},
		"Design: public app OAuth with granular CRM scopes; metadata from the properties API (custom properties and "+
			"enumerations). Webhooks (v3 signature, HMAC-SHA256 over method, URI, body and timestamp) with a lastmodifieddate "+
			"search as the backstop. Idempotency: look up before create on a unique property (email for contacts, a custom "+
			"shadway_key property otherwise). Verify: re-read by id.")
}
