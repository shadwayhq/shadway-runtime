package config

import (
	"os"
	"strings"
)

// ConnectorsConfig configures connections to business apps. Every value is
// optional: a vendor without an OAuth client falls back to the auth broker
// (the Composio settings) when that has an auth config for the app, and is
// otherwise listed as not_configured with the reason. The process always
// starts. docs/config/connectors.md documents each variable.
type ConnectorsConfig struct {
	GoogleClientID     string
	GoogleClientSecret string

	MicrosoftClientID     string
	MicrosoftClientSecret string
	// MicrosoftTenant is "common" (any work or personal account),
	// "organizations", or one tenant id or domain.
	MicrosoftTenant string

	// OAuthRedirectURL is the registered callback. Empty derives
	// <PublicBaseURL>/v1/connections/oauth/callback.
	OAuthRedirectURL string

	// BrokerBaseURL overrides the auth broker's API address.
	BrokerBaseURL string

	// Vendor API addresses, overridable for a proxy or a test double.
	MicrosoftGraphBaseURL string
	MicrosoftLoginBaseURL string
	GoogleAPIBaseURL      string
}

const connectorCallbackPath = "/v1/connections/oauth/callback"

func loadConnectors() ConnectorsConfig {
	return ConnectorsConfig{
		GoogleClientID:        strings.TrimSpace(os.Getenv("SHADWAYD_GOOGLE_OAUTH_CLIENT_ID")),
		GoogleClientSecret:    os.Getenv("SHADWAYD_GOOGLE_OAUTH_CLIENT_SECRET"),
		MicrosoftClientID:     strings.TrimSpace(os.Getenv("SHADWAYD_MICROSOFT_OAUTH_CLIENT_ID")),
		MicrosoftClientSecret: os.Getenv("SHADWAYD_MICROSOFT_OAUTH_CLIENT_SECRET"),
		MicrosoftTenant:       envOr("SHADWAYD_MICROSOFT_OAUTH_TENANT", "common"),
		OAuthRedirectURL:      strings.TrimSpace(os.Getenv("SHADWAYD_CONNECTOR_OAUTH_REDIRECT_URL")),
		BrokerBaseURL:         strings.TrimRight(strings.TrimSpace(os.Getenv("SHADWAYD_CONNECTOR_BROKER_BASE_URL")), "/"),
		MicrosoftGraphBaseURL: strings.TrimRight(envOr("SHADWAYD_MICROSOFT_GRAPH_BASE_URL", "https://graph.microsoft.com/v1.0"), "/"),
		MicrosoftLoginBaseURL: strings.TrimRight(envOr("SHADWAYD_MICROSOFT_LOGIN_BASE_URL", "https://login.microsoftonline.com"), "/"),
		GoogleAPIBaseURL:      strings.TrimRight(strings.TrimSpace(os.Getenv("SHADWAYD_GOOGLE_API_BASE_URL")), "/"),
	}
}

// ConnectorRedirectURL is the OAuth callback URL: the configured one, or the
// callback path on the public base URL. Empty means neither is set, and our
// own OAuth clients cannot be used.
func (c Config) ConnectorRedirectURL() string {
	if c.Connectors.OAuthRedirectURL != "" {
		return c.Connectors.OAuthRedirectURL
	}
	if c.PublicBaseURL == "" {
		return ""
	}
	return c.PublicBaseURL + connectorCallbackPath
}
