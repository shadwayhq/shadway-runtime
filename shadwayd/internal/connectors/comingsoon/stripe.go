package comingsoon

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"

func stripe() connectors.Manifest {
	return listing("stripe", "Stripe", "stripe.com",
		"Look up customers, invoices and payments and create invoices in Stripe.",
		connectors.AuthOAuth2,
		nil,
		[]connectors.Object{
			object("customer", "Customer", "Look up, create, update."),
			object("invoice", "Invoice", "Look up, create, finalize, send."),
			object("payment_intent", "Payment", "Look up."),
			object("refund", "Refund", "Create, look up."),
		},
		"Design: Stripe Apps / Connect OAuth, or a restricted API key through the guided form. Webhooks verified with "+
			"Stripe-Signature (timestamped HMAC-SHA256, 5-minute tolerance) and events list as the backstop. Idempotency: "+
			"Stripe's Idempotency-Key header (external_id). Money moves carry amount and currency roles. Verify: re-read the object.")
}
