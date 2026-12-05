package comingsoon

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"

func quickbooks() connectors.Manifest {
	return listing("quickbooks_online", "QuickBooks Online", "quickbooks.intuit.com",
		"Look up and create bills, invoices, vendors and customers in QuickBooks Online.",
		connectors.AuthOAuth2,
		[]connectors.ScopeLevel{{Key: "company", Label: "Company"}},
		[]connectors.Object{
			object("bill", "Bill", "Look up, create."),
			object("invoice", "Invoice", "Look up, create, send."),
			object("vendor", "Vendor", "Look up, create."),
			object("customer", "Customer", "Look up, create."),
			object("payment", "Payment", "Look up."),
		},
		"Design: Intuit OAuth2 (com.intuit.quickbooks.accounting) with the realm id as the company scope. Amount and "+
			"currency fields carry those roles so the gateway judges money. Webhooks (intuit-signature HMAC) with Change Data "+
			"Capture as the backstop. Idempotency: QBO honors a requestid query parameter per request (external_id). "+
			"Verify: re-read the entity and compare totals.")
}
