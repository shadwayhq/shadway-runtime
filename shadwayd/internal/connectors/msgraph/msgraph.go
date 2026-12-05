// Package msgraph is the shared Microsoft Graph layer for the Microsoft 365
// connectors (Excel, SharePoint and OneDrive, Outlook): the sign-in
// declaration, the Graph error mapping, change-notification subscriptions
// with the validation handshake and clientState check, and delta-query
// polling for the backstop.
//
// Sign-in. Each connector requests only its own delegated scopes on the
// Microsoft identity platform (v2 endpoints), with offline_access for a
// refresh token. The tenant comes from SHADWAYD_MICROSOFT_OAUTH_TENANT
// ("common" by default). Apps that touch organization-wide files are
// declared AdminConsent: many tenants disable user consent for them, and the
// connect flow can send an administrator to the admin consent endpoint first.
// Until the app registration is publisher-verified, tenants may warn or
// block; the auth broker is the fallback.
package msgraph

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/rest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/webhook"
)

// Defaults for the public cloud.
const (
	DefaultBaseURL  = "https://graph.microsoft.com/v1.0"
	DefaultLoginURL = "https://login.microsoftonline.com"
	// Family groups the Microsoft connectors in the catalog.
	Family = "microsoft"
	// Domain is the logo domain.
	Domain = "microsoft.com"
)

// Options configure a Microsoft connector.
type Options struct {
	BaseURL  string
	LoginURL string
	Effects  connectors.Effects
	Gates    *rest.Gates
	// Sleep replaces retry waits in tests.
	Sleep func(ctx context.Context, d time.Duration) error
	// UploadClient sends attachment and file upload chunks to the signed
	// session URLs Graph hands out, which take no token. Nil uses a plain
	// client.
	UploadClient *http.Client
}

// Base returns the Graph base URL.
func (o Options) Base() string {
	if o.BaseURL == "" {
		return DefaultBaseURL
	}
	return strings.TrimRight(o.BaseURL, "/")
}

func (o Options) login() string {
	if o.LoginURL == "" {
		return DefaultLoginURL
	}
	return strings.TrimRight(o.LoginURL, "/")
}

// identityScopes are requested by every Microsoft connector: a refresh token
// and the signed-in account's name for the connection label.
var identityScopes = []connectors.OAuthScope{
	{Name: "offline_access", Purpose: "Stay connected without signing in again."},
	{Name: "openid", Purpose: "Sign you in."},
	{Name: "email", Purpose: "Show which account is connected."},
	{Name: "User.Read", Purpose: "Read your basic profile to show which account is connected."},
}

// Auth declares the Microsoft sign-in with the connector's own scopes.
func Auth(o Options, scopes []connectors.OAuthScope, adminConsent bool, brokerToolkit string) connectors.Auth {
	all := append(append([]connectors.OAuthScope(nil), identityScopes...), scopes...)
	return connectors.Auth{
		Kind: connectors.AuthOAuth2,
		OAuth2: &connectors.OAuth2{
			Provider:        "microsoft",
			AuthorizeURL:    o.login() + "/{tenant}/oauth2/v2.0/authorize",
			TokenURL:        o.login() + "/{tenant}/oauth2/v2.0/token",
			AdminConsentURL: o.login() + "/{tenant}/v2.0/adminconsent",
			Scopes:          all,
			AdminConsent:    adminConsent,
			PKCE:            true,
			AuthParams:      map[string]string{"response_mode": "query", "prompt": "select_account"},
			Verification: "Register the app in Microsoft Entra ID and complete publisher verification; " +
				"tenants that restrict user consent need an administrator to grant these permissions once.",
		},
		Broker: &connectors.Broker{Toolkit: brokerToolkit},
	}
}

// Limits are Graph's practical pacing for one user: Graph throttles per app
// per tenant and per mailbox; these stay well inside the published limits and
// honor Retry-After when Graph asks for more room.
func Limits() connectors.Limits {
	return connectors.Limits{RequestsPerSecond: 8, Burst: 16, Concurrency: 4, Pagination: "@odata.nextLink", MaxUploadBytes: MaxSimpleUpload}
}

// MaxSimpleUpload is the largest file sent in one request; Graph's simple
// upload accepts up to 4 MB.
const MaxSimpleUpload = 4 << 20

// ErrorRules is the Graph error map every Microsoft manifest declares.
func ErrorRules() []connectors.ErrorRule {
	return []connectors.ErrorRule{
		{Match: "http:400", Code: connectors.CodeBadInput, Notes: "invalidRequest, InvalidArgument"},
		{Match: "vendor:invalidRequest", Code: connectors.CodeBadInput},
		{Match: "http:401", Code: connectors.CodeRejected, Notes: "InvalidAuthenticationToken: the connection is flagged for reconnection"},
		{Match: "http:403", Code: connectors.CodeRejected, Notes: "accessDenied, Authorization_RequestDenied: a missing permission or admin consent"},
		{Match: "http:404", Code: connectors.CodeNotFound, Notes: "itemNotFound, ItemNotFound, ErrorItemNotFound"},
		{Match: "http:409", Code: connectors.CodeRejected, Notes: "nameAlreadyExists and edit conflicts"},
		{Match: "http:412", Code: connectors.CodeRejected, Notes: "the record changed since it was read"},
		{Match: "http:429", Code: connectors.CodeUnavailable, Notes: "throttled; Retry-After is honored"},
		{Match: "http:503", Code: connectors.CodeUnavailable, Notes: "serviceNotAvailable on a read"},
		{Match: "http:5xx", Code: connectors.CodeUnknownOutcome, Notes: "any server error after a write was sent"},
	}
}

// graphError is Graph's error envelope.
type graphError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Inner   struct {
			Code string `json:"code"`
		} `json:"innerError"`
	} `json:"error"`
}

// MapError refines the status mapping with Graph's error codes. The vendor's
// message is kept only as the wrapped cause.
func MapError(status int, _ http.Header, body []byte) *connectors.Error {
	var ge graphError
	if json.Unmarshal(body, &ge) != nil || ge.Error.Code == "" {
		return nil
	}
	cause := fmt.Errorf("graph %d %s", status, ge.Error.Code)
	switch strings.ToLower(ge.Error.Code) {
	case "itemnotfound", "erroritemnotfound", "resourcenotfound", "request_resourcenotfound":
		return connectors.Wrap(connectors.CodeNotFound, cause, "The item was not found in Microsoft 365.")
	case "namealreadyexists":
		return connectors.Wrap(connectors.CodeRejected, cause, "An item with that name already exists.")
	case "accessdenied", "authorization_requestdenied", "erroraccessdenied":
		return connectors.Wrap(connectors.CodeRejected, cause, "The connected Microsoft account is not allowed to do this. An administrator may need to grant access.")
	case "invalidauthenticationtoken":
		return connectors.Wrap(connectors.CodeRejected, cause, "Microsoft no longer accepts this connection's sign-in. Reconnect it.")
	case "invalidrequest", "invalidargument", "badrequest", "errorinvalidrecipients", "errorinvalidproperty":
		return connectors.Wrap(connectors.CodeBadInput, cause, "Microsoft 365 did not accept the request's values.")
	case "activitylimitreached", "throttledrequest", "toomanyrequests":
		return &connectors.Error{Code: connectors.CodeUnavailable, Message: "Microsoft 365 is rate limiting requests. Try again shortly.", Retryable: true, Err: cause}
	case "servicenotavailable", "generalexception", "serviceunavailable":
		return connectors.Wrap(connectors.CodeUnavailable, cause, "Microsoft 365 is unavailable right now.")
	}
	return nil
}

// Client returns the Graph client for a connection.
func Client(o Options, conn connectors.Connection) *rest.Client {
	l := Limits()
	c := &rest.Client{HTTP: conn.HTTP, BaseURL: o.Base(), MapError: MapError, Sleep: o.Sleep}
	if o.Gates != nil {
		c.Gate = o.Gates.For(conn.ID, l.RequestsPerSecond, l.Burst, l.Concurrency)
	}
	return c
}

// Seg escapes one path segment.
func Seg(s string) string { return url.PathEscape(s) }

// Quote escapes a value inside an OData string literal.
func Quote(s string) string { return strings.ReplaceAll(s, "'", "''") }

// --- change notifications -----------------------------------------------------

type subscriptionWire struct {
	ID                 string `json:"id,omitempty"`
	ChangeType         string `json:"changeType,omitempty"`
	NotificationURL    string `json:"notificationUrl,omitempty"`
	LifecycleURL       string `json:"lifecycleNotificationUrl,omitempty"`
	Resource           string `json:"resource,omitempty"`
	ExpirationDateTime string `json:"expirationDateTime"`
	ClientState        string `json:"clientState,omitempty"`
}

// Subscribe creates a change-notification subscription. Graph validates the
// notification URL synchronously by POSTing a validationToken to it, which
// Accept answers.
func Subscribe(ctx context.Context, c *rest.Client, trigger, resource, changeType string, target connectors.WebhookTarget) (connectors.Subscription, error) {
	in := subscriptionWire{
		ChangeType: changeType, NotificationURL: target.URL, LifecycleURL: target.URL, Resource: resource,
		ExpirationDateTime: target.Until.UTC().Format(time.RFC3339), ClientState: target.Secret,
	}
	var out subscriptionWire
	if _, err := c.Do(ctx, rest.Call{Method: http.MethodPost, Path: "/subscriptions", JSON: in}, &out); err != nil {
		return connectors.Subscription{}, err
	}
	return subscriptionFrom(target.ID, trigger, out), nil
}

// Renew extends a subscription. A subscription Graph no longer has maps to
// not_found, and the caller subscribes again.
func Renew(ctx context.Context, c *rest.Client, sub connectors.Subscription, until time.Time) (connectors.Subscription, error) {
	var out subscriptionWire
	in := subscriptionWire{ExpirationDateTime: until.UTC().Format(time.RFC3339)}
	if _, err := c.Do(ctx, rest.Call{Method: http.MethodPatch, Path: "/subscriptions/" + Seg(sub.VendorID), JSON: in, Safe: true}, &out); err != nil {
		return connectors.Subscription{}, err
	}
	if out.Resource == "" {
		out.Resource = sub.Resource
	}
	if out.ID == "" {
		out.ID = sub.VendorID
	}
	return subscriptionFrom(sub.ID, sub.Trigger, out), nil
}

// Unsubscribe deletes a subscription; one already gone is fine.
func Unsubscribe(ctx context.Context, c *rest.Client, sub connectors.Subscription) error {
	_, err := c.Do(ctx, rest.Call{Method: http.MethodDelete, Path: "/subscriptions/" + Seg(sub.VendorID)}, nil)
	if connectors.CodeOf(err) == connectors.CodeNotFound {
		return nil
	}
	return err
}

func subscriptionFrom(id, trigger string, w subscriptionWire) connectors.Subscription {
	exp, _ := time.Parse(time.RFC3339, w.ExpirationDateTime)
	return connectors.Subscription{ID: id, Trigger: trigger, VendorID: w.ID, Resource: w.Resource, ExpiresAt: exp}
}

// maxNotificationBytes bounds a notification body before it is read.
const maxNotificationBytes = 256 << 10

// Accept answers Graph deliveries. A validationToken query is the endpoint
// handshake: Graph expects the token echoed as text/plain within ten seconds.
// A notification batch is accepted only when every item carries this
// subscription's clientState, compared in constant time; the clientState is
// the only authenticator Graph offers, so it is checked before anything else
// in the body is used. Accepted notifications nudge the delta poll, which is
// what produces events.
func Accept(sub connectors.Subscription, secret string, d connectors.Delivery) (connectors.Acceptance, error) {
	if token := d.Query.Get("validationToken"); token != "" {
		if len(token) > 1024 {
			return connectors.Acceptance{}, webhook.ErrUnverified
		}
		return connectors.Acceptance{Status: http.StatusOK, ContentType: "text/plain", Body: []byte(token)}, nil
	}
	if len(d.Body) == 0 || len(d.Body) > maxNotificationBytes {
		return connectors.Acceptance{}, webhook.ErrUnverified
	}
	var batch struct {
		Value []struct {
			ClientState    string `json:"clientState"`
			SubscriptionID string `json:"subscriptionId"`
		} `json:"value"`
	}
	if err := json.Unmarshal(d.Body, &batch); err != nil || len(batch.Value) == 0 {
		return connectors.Acceptance{}, webhook.ErrUnverified
	}
	for _, n := range batch.Value {
		if !webhook.EqualSecret(secret, n.ClientState) || (sub.VendorID != "" && n.SubscriptionID != sub.VendorID) {
			return connectors.Acceptance{}, webhook.ErrUnverified
		}
	}
	return connectors.Acceptance{Status: http.StatusAccepted, Nudge: true}, nil
}

// --- delta polling --------------------------------------------------------------

// DeltaPage is one delta page's raw items and links.
type DeltaPage struct {
	Items     []json.RawMessage `json:"value"`
	NextLink  string            `json:"@odata.nextLink"`
	DeltaLink string            `json:"@odata.deltaLink"`
}

// maxDeltaPages bounds one poll; the rest continues on the next poll.
const maxDeltaPages = 10

// Delta cursors are "b:<link>" while a baseline is being walked (changes are
// not reported) and "d:<link>" afterwards.
const (
	cursorBaseline = "b:"
	cursorDelta    = "d:"
)

// DeltaPoll follows a delta query from cursor. start is the first request for
// a baseline. It returns the items seen (none while baselining), the cursor
// to resume from, and whether more pages remain.
func DeltaPoll(ctx context.Context, c *rest.Client, start, cursor string) ([]json.RawMessage, string, bool, error) {
	link, baseline := start, true
	switch {
	case strings.HasPrefix(cursor, cursorDelta):
		link, baseline = strings.TrimPrefix(cursor, cursorDelta), false
	case strings.HasPrefix(cursor, cursorBaseline):
		link = strings.TrimPrefix(cursor, cursorBaseline)
	}
	var items []json.RawMessage
	for range maxDeltaPages {
		var page DeltaPage
		_, err := c.Do(ctx, rest.Call{Method: http.MethodGet, Path: link, Header: http.Header{"Prefer": {"odata.maxpagesize=100"}}}, &page)
		if err != nil {
			if connectors.CodeOf(err) == connectors.CodeNotFound {
				// An expired delta token (410 Gone): start a new baseline.
				return nil, "", true, nil
			}
			return nil, "", false, err
		}
		if !baseline {
			items = append(items, page.Items...)
		}
		switch {
		case page.DeltaLink != "":
			return items, cursorDelta + page.DeltaLink, false, nil
		case page.NextLink != "":
			link = page.NextLink
		default:
			return nil, "", false, connectors.Errorf(connectors.CodeUnavailable, "Microsoft 365 ended a change listing without a resume point.")
		}
	}
	prefix := cursorDelta
	if baseline {
		prefix = cursorBaseline
	}
	return items, prefix + link, true, nil
}

// --- browsing and testing -------------------------------------------------------

// Test reads the signed-in user and one resource the connector needs, and
// reports a refusal as a missing permission in plain language.
func Test(ctx context.Context, c *rest.Client, probePath, missing string) (connectors.TestResult, error) {
	var me struct {
		Mail string `json:"mail"`
		UPN  string `json:"userPrincipalName"`
	}
	if _, err := c.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/me"}, &me); err != nil {
		return connectors.TestResult{}, err
	}
	account := me.Mail
	if account == "" {
		account = me.UPN
	}
	_, err := c.Do(ctx, rest.Call{Method: http.MethodGet, Path: probePath}, nil)
	switch connectors.CodeOf(err) {
	case "":
		return connectors.TestResult{OK: true, Account: account, Message: "The connection works."}, nil
	case connectors.CodeRejected:
		return connectors.TestResult{Account: account, Message: missing}, nil
	}
	return connectors.TestResult{}, err
}

// maxOptions bounds a picker list.
const maxOptions = 200

// Browse answers the pickers every drive-backed connector shares: "site"
// (SharePoint sites, searched by the query), "drive" (the site's document
// libraries, or your OneDrive when no site is picked), and fileLevel (files
// in the drive whose name ends with suffix). Any other level, and the
// field listing, go to more with the selections so far.
func Browse(ctx context.Context, c *rest.Client, scope connectors.Scope, fileLevel, suffix string,
	more func(ctx context.Context, c *rest.Client, sel map[string]string) (connectors.Catalog, error)) (connectors.Catalog, error) {
	sel := scope.Selected
	if sel == nil {
		sel = map[string]string{}
	}
	type named struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
		WebURL      string `json:"webUrl"`
		DriveType   string `json:"driveType"`
	}
	list := func(path string, q url.Values) ([]named, error) {
		var out struct {
			Value []named `json:"value"`
		}
		_, err := c.Do(ctx, rest.Call{Method: http.MethodGet, Path: path, Query: q}, &out)
		return out.Value, err
	}
	options := func(level string, items []named, label func(named) (string, string)) connectors.Catalog {
		cat := connectors.Catalog{Level: level}
		for _, it := range items {
			if len(cat.Options) == maxOptions {
				cat.Truncated = true
				break
			}
			l, d := label(it)
			cat.Options = append(cat.Options, connectors.Option{ID: it.ID, Label: l, Detail: d})
		}
		return cat
	}
	switch scope.Level {
	case "site":
		q := scope.Query
		if q == "" {
			q = "*"
		}
		items, err := list("/sites", url.Values{"search": {q}})
		if err != nil {
			return connectors.Catalog{}, err
		}
		return options("site", items, func(n named) (string, string) { return n.DisplayName, n.WebURL }), nil
	case "drive":
		path := "/me/drives"
		if site := sel["site"]; site != "" {
			path = "/sites/" + Seg(site) + "/drives"
		}
		items, err := list(path, nil)
		if err != nil {
			return connectors.Catalog{}, err
		}
		return options("drive", items, func(n named) (string, string) { return n.Name, n.DriveType }), nil
	case fileLevel:
		drive := sel["drive"]
		if drive == "" {
			return connectors.Catalog{}, connectors.Errorf(connectors.CodeBadInput, "Pick a drive first.")
		}
		q := scope.Query
		if q == "" {
			q = strings.TrimPrefix(suffix, ".")
		}
		items, err := list("/drives/"+Seg(drive)+"/root/search(q='"+Quote(q)+"')", nil)
		if err != nil {
			return connectors.Catalog{}, err
		}
		var files []named
		for _, it := range items {
			if suffix == "" || strings.HasSuffix(strings.ToLower(it.Name), suffix) {
				files = append(files, it)
			}
		}
		return options(fileLevel, files, func(n named) (string, string) { return n.Name, n.WebURL }), nil
	}
	return more(ctx, c, sel)
}
