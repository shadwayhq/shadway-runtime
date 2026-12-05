package comingsoon

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"

func docusign() connectors.Manifest {
	return listing("docusign", "DocuSign", "docusign.com",
		"Send envelopes for signature and react when they are signed.",
		connectors.AuthOAuth2,
		[]connectors.ScopeLevel{{Key: "account", Label: "Account"}},
		[]connectors.Object{
			object("envelope", "Envelope", "Create from a template or document, look up status, void."),
			object("template", "Template", "Look up templates and their roles."),
		},
		"Design: authorization-code grant (scope signature), account picked from userinfo. Connect webhooks with HMAC "+
			"(X-DocuSign-Signature-1) and envelope status polling as the backstop. Recipients carry the recipient role, so the "+
			"gateway judges who is asked to sign. Idempotency: store-claimed with a probe by a custom envelope field holding our marker. "+
			"Verify: read the envelope's status and recipients.")
}
