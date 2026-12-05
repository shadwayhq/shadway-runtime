// Package telnyxsupply is the phone binding's number-supply backend: a
// hand-written client for the Telnyx number-provisioning APIs it needs — search
// available numbers, order one attached to the deployment's voice connection
// and messaging profile, adopt a number by its E.164 after a crash, and delete
// one permanently.
//
// It lives in shadwayd, not the phone provider module, because buying a number
// is control-plane provisioning and needs the Telnyx account credentials the
// provider must never hold. It is stdlib-only, and its surface is exactly what
// the provisioner calls — nothing speculative.
package telnyxsupply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is Telnyx's API root. Overridable for the fake backend.
const DefaultBaseURL = "https://api.telnyx.com"

const maxResponseBodyBytes = 4 << 20

// ErrOrderPending reports that a number order was accepted but the number has
// not yet appeared on the account. Callers park the resource and retry: the
// adoption lookup finds the number once Telnyx activates it, so the order is
// never placed twice.
var ErrOrderPending = errors.New("telnyxsupply: number order accepted, awaiting activation")

// Config configures one Client with the deployment's Telnyx account material.
// ConnectionID is the SIP connection ordered numbers route voice through;
// MessagingProfileID is the profile they send SMS through. Either may be empty
// when the deployment does not use that half.
type Config struct {
	APIKey             string
	ConnectionID       string
	MessagingProfileID string
	BaseURL            string
	HTTPClient         *http.Client
}

// Client is a minimal Telnyx number-supply client.
type Client struct {
	apiKey             string
	connectionID       string
	messagingProfileID string
	baseURL            string
	http               *http.Client
}

// New validates cfg and returns a ready client.
func New(cfg Config) (*Client, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("telnyxsupply: API key is required")
	}
	base := cfg.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		apiKey: cfg.APIKey, connectionID: cfg.ConnectionID, messagingProfileID: cfg.MessagingProfileID,
		baseURL: strings.TrimRight(base, "/"), http: httpClient,
	}, nil
}

// HTTPError is a non-2xx Telnyx response.
type HTTPError struct {
	Status  int
	Message string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("telnyxsupply: telnyx api status %d: %s", e.Status, e.Message)
}

// AvailableNumber is one purchasable number Telnyx offers.
type AvailableNumber struct {
	PhoneNumber string `json:"phone_number"`
}

// Search returns available numbers to order, filtered by country and (when
// non-empty) area code. Country defaults to US. Only numbers supporting both
// voice and SMS are returned, so one number serves calls and messaging.
func (c *Client) Search(ctx context.Context, country, areaCode string) ([]AvailableNumber, error) {
	if country == "" {
		country = "US"
	}
	q := url.Values{}
	q.Set("filter[country_code]", country)
	q.Set("filter[phone_number_type]", "local")
	q.Add("filter[features][]", "voice")
	q.Add("filter[features][]", "sms")
	q.Set("filter[limit]", "10")
	if areaCode != "" {
		q.Set("filter[national_destination_code]", areaCode)
	}
	var out struct {
		Data []AvailableNumber `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/v2/available_phone_numbers?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

// Offer is a number Telnyx would sell now, with where it rings.
type Offer struct {
	PhoneNumber string
	Locality    string
	Region      string
	Type        string
}

// OfferQuery narrows a number search. Type is "local" or "toll_free";
// AreaCode applies to local numbers.
type OfferQuery struct {
	AreaCode string
	Locality string
	Type     string
	Limit    int
}

// Offers lists numbers Telnyx would sell now. Local numbers must support both
// voice and SMS so one number can serve calls and texts; toll-free numbers
// need voice only, since toll-free texting is a separate registration.
func (c *Client) Offers(ctx context.Context, f OfferQuery) ([]Offer, error) {
	kind := f.Type
	if kind != "toll_free" {
		kind = "local"
	}
	limit := f.Limit
	if limit <= 0 || limit > 20 {
		limit = 10
	}
	q := url.Values{}
	q.Set("filter[country_code]", "US")
	q.Set("filter[phone_number_type]", kind)
	q.Add("filter[features][]", "voice")
	if kind == "local" {
		q.Add("filter[features][]", "sms")
		if f.AreaCode != "" {
			q.Set("filter[national_destination_code]", f.AreaCode)
		}
		if f.Locality != "" {
			q.Set("filter[locality]", f.Locality)
		}
	}
	q.Set("filter[limit]", strconv.Itoa(limit))
	offers, err := c.offers(ctx, kind, q)
	if err == nil && len(offers) == 0 && kind == "local" && (f.AreaCode != "" || f.Locality != "") {
		// Nothing exact: ask for nearby numbers, the way a person searching 415
		// would happily take a 628 or 510 number.
		q.Set("filter[best_effort]", "true")
		offers, err = c.offers(ctx, kind, q)
	}
	return offers, err
}

// offers runs one search. Telnyx answers a search with no matches as a 400
// rather than an empty list; that reads as no offers.
func (c *Client) offers(ctx context.Context, kind string, q url.Values) ([]Offer, error) {
	var out struct {
		Data []struct {
			PhoneNumber string `json:"phone_number"`
			Regions     []struct {
				Type string `json:"region_type"`
				Name string `json:"region_name"`
			} `json:"region_information"`
		} `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/v2/available_phone_numbers?"+q.Encode(), nil, &out); err != nil {
		var httpErr *HTTPError
		if errors.As(err, &httpErr) && httpErr.Status == http.StatusBadRequest && strings.Contains(httpErr.Message, "No numbers found") {
			return nil, nil
		}
		return nil, err
	}
	offers := make([]Offer, 0, len(out.Data))
	for _, d := range out.Data {
		// Telnyx masks some numbers it will not sell individually ("+18555------");
		// a person cannot pick one, so it is not offered.
		if strings.Contains(d.PhoneNumber, "-") {
			continue
		}
		o := Offer{PhoneNumber: d.PhoneNumber, Type: kind}
		for _, r := range d.Regions {
			if strings.Trim(r.Name, "- ") == "" {
				continue
			}
			switch r.Type {
			case "rate_center", "location":
				if o.Locality == "" {
					o.Locality = titleCase(r.Name)
				}
			case "state":
				o.Region = r.Name
			}
		}
		offers = append(offers, o)
	}
	return offers, nil
}

// SetCallerName lists the name people see when the number calls them (its
// CNAM listing): letters, digits and spaces, at most 15. Carriers pick it up
// over one to three days. An empty name removes the listing.
func (c *Client) SetCallerName(ctx context.Context, id, name string) error {
	type listing struct {
		Enabled bool   `json:"cnam_listing_enabled"`
		Details string `json:"cnam_listing_details,omitempty"`
	}
	body := struct {
		CNAM listing `json:"cnam_listing"`
	}{CNAM: listing{Enabled: name != "", Details: name}}
	return c.do(ctx, http.MethodPatch, "/v2/phone_numbers/"+url.PathEscape(id)+"/voice", body, nil)
}

// titleCase turns a rate center like "SAN FRANCISCO" into "San Francisco".
func titleCase(s string) string {
	words := strings.Fields(strings.ToLower(s))
	for i, w := range words {
		words[i] = strings.ToUpper(w[:1]) + w[1:]
	}
	return strings.Join(words, " ")
}

// PurchasedNumber is a provisioned Telnyx number. ID is the phone-number
// configuration id Release deletes by — not the number-order id. OrderID is set
// only by Purchase, alongside [ErrOrderPending], so the caller can record which
// order it is waiting on.
type PurchasedNumber struct {
	ID          string `json:"id"`
	PhoneNumber string `json:"phone_number"`
	OrderID     string `json:"-"`
}

// Purchase orders the exact E.164 number, attaching it to the configured voice
// connection and messaging profile in the same call, so there is no separate
// attach step to crash between. Orders settle asynchronously: the number's
// account row is looked up after ordering, and a number not yet visible returns
// [ErrOrderPending], with the order id, for the caller to park and adopt on
// retry.
func (c *Client) Purchase(ctx context.Context, e164 string) (PurchasedNumber, error) {
	body := struct {
		PhoneNumbers []struct {
			PhoneNumber string `json:"phone_number"`
		} `json:"phone_numbers"`
		ConnectionID       string `json:"connection_id,omitempty"`
		MessagingProfileID string `json:"messaging_profile_id,omitempty"`
	}{
		PhoneNumbers: []struct {
			PhoneNumber string `json:"phone_number"`
		}{{PhoneNumber: e164}},
		ConnectionID:       c.connectionID,
		MessagingProfileID: c.messagingProfileID,
	}
	var order struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	// The order id is only a note for operators. An accepted order whose body
	// did not decode is still placed, and failing here would let a retry order
	// the number a second time.
	if err := c.do(ctx, http.MethodPost, "/v2/number_orders", body, &order); err != nil && !errors.Is(err, errDecodeResponse) {
		return PurchasedNumber{}, err
	}
	owned, err := c.FindOwnedByE164(ctx, e164)
	if err != nil {
		return PurchasedNumber{}, err
	}
	if owned.ID == "" {
		return PurchasedNumber{PhoneNumber: e164, OrderID: order.Data.ID}, ErrOrderPending
	}
	return owned, nil
}

// FindOwnedByE164 returns the number our account already owns for an E.164, or
// an empty ID when none — the adoption lookup crash recovery relies on so a
// purchase that landed before a crash is never bought twice.
func (c *Client) FindOwnedByE164(ctx context.Context, e164 string) (PurchasedNumber, error) {
	// Telnyx's phone-number filter matches digits only; a "+" yields no results.
	q := url.Values{}
	q.Set("filter[phone_number]", strings.TrimPrefix(e164, "+"))
	var out struct {
		Data []PurchasedNumber `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/v2/phone_numbers?"+q.Encode(), nil, &out); err != nil {
		return PurchasedNumber{}, err
	}
	// The filter is a substring match; only an exact E.164 is ours.
	for _, n := range out.Data {
		if n.PhoneNumber == e164 {
			return n, nil
		}
	}
	return PurchasedNumber{}, nil
}

// Release permanently deletes an owned number by its id. A 404 is success — the
// number is already gone.
func (c *Client) Release(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodDelete, "/v2/phone_numbers/"+url.PathEscape(id), nil, nil)
	var httpErr *HTTPError
	if errors.As(err, &httpErr) && httpErr.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// do is the one HTTP path: JSON body in (nil skips it), JSON out (nil skips
// decoding), bearer auth from the API key.
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("telnyxsupply: encode request: %w", err)
		}
		reader = strings.NewReader(string(encoded))
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return fmt.Errorf("telnyxsupply: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("telnyxsupply: telnyx api request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return &HTTPError{Status: resp.StatusCode, Message: errorMessage(raw)}
	}
	if out == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes+1))
	if err != nil {
		return fmt.Errorf("telnyxsupply: read response: %w", err)
	}
	if len(raw) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("telnyxsupply: %w: %w", errDecodeResponse, err)
	}
	return nil
}

// Number order statuses Telnyx reports. Only pending can still become a number.
const (
	OrderPending   = "pending"
	OrderSuccess   = "success"
	OrderFailure   = "failure"
	OrderCancelled = "cancelled"
	OrderDeleted   = "deleted"
)

// OrderStatus reads a number order's status.
func (c *Client) OrderStatus(ctx context.Context, orderID string) (string, error) {
	var out struct {
		Data struct {
			Status string `json:"status"`
		} `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/v2/number_orders/"+url.PathEscape(orderID), nil, &out); err != nil {
		return "", err
	}
	return out.Data.Status, nil
}

// errDecodeResponse marks a 2xx whose body did not decode: the request itself
// took effect, which matters to a caller that must not repeat it.
var errDecodeResponse = errors.New("decode response")

// errorMessage extracts the first detail from Telnyx's error envelope
// ({"errors":[{"code","title","detail"}]}), falling back to the raw body.
func errorMessage(raw []byte) string {
	var env struct {
		Errors []struct {
			Title  string `json:"title"`
			Detail string `json:"detail"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &env); err == nil && len(env.Errors) > 0 {
		e := env.Errors[0]
		if e.Detail != "" {
			return e.Title + ": " + e.Detail
		}
		return e.Title
	}
	return strings.TrimSpace(string(raw))
}
