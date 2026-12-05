package retell

import (
	"context"
	"errors"
	"net/http"
	"net/url"
)

// AgentWeight binds an agent to a number with a selection weight. In v1 exactly
// one outbound agent is bound with weight 1; inbound agents are left empty so an
// inbound call fails closed to Shadway's synchronous decision hook.
type AgentWeight struct {
	AgentID      string `json:"agent_id"`
	AgentVersion *int   `json:"agent_version,omitempty"`
	Weight       int    `json:"weight"`
}

// ImportNumberRequest imports a number owned in our supplier account (already
// on a SIP trunk) into Retell. The termination URI and SIP auth identify
// the trunk for outbound calls; InboundWebhookURL points inbound calls at
// Shadway's synchronous decision hook. Agents are bound by a later update, so an
// import leaves both agent lists empty.
type ImportNumberRequest struct {
	PhoneNumber          string `json:"phone_number"`
	TerminationURI       string `json:"termination_uri"`
	SIPTrunkAuthUsername string `json:"sip_trunk_auth_username,omitempty"`
	SIPTrunkAuthPassword string `json:"sip_trunk_auth_password,omitempty"`
	InboundWebhookURL    string `json:"inbound_webhook_url,omitempty"`
	Nickname             string `json:"nickname,omitempty"`
}

// UpdateNumberRequest rebinds the agents on an imported number. Passing empty
// lists unbinds — the detach path — so a pooled number answers no call.
type UpdateNumberRequest struct {
	InboundAgents  []AgentWeight `json:"inbound_agents"`
	OutboundAgents []AgentWeight `json:"outbound_agents"`
}

// Number is the subset of Retell's phone-number object the provider reads.
type Number struct {
	PhoneNumber    string        `json:"phone_number"`
	Nickname       string        `json:"nickname"`
	InboundAgents  []AgentWeight `json:"inbound_agents"`
	OutboundAgents []AgentWeight `json:"outbound_agents"`
}

// ImportNumber imports a supplier-owned number into Retell. Import is adoptive:
// a number the account already holds (a provisioning re-drive, or a number
// imported out of band) is read back and returned rather than failing on
// Retell's "already exists" 4xx — the goal state is "Retell holds the number",
// and it does. Mirrors the supplier-side adoption that makes provisioning
// re-drivable without ever double-acquiring.
func (c *Client) ImportNumber(ctx context.Context, req ImportNumberRequest) (Number, error) {
	var out Number
	err := c.do(ctx, http.MethodPost, "/import-phone-number", req, &out)
	if err == nil {
		return out, nil
	}
	var httpErr *HTTPError
	if errors.As(err, &httpErr) && (httpErr.Status == http.StatusBadRequest || httpErr.Status == http.StatusConflict) {
		if existing, getErr := c.GetNumber(ctx, req.PhoneNumber); getErr == nil {
			return existing, nil
		}
	}
	return Number{}, err
}

// UpdateNumber rebinds the agents on a number (bind or, with empty lists,
// unbind).
func (c *Client) UpdateNumber(ctx context.Context, e164 string, req UpdateNumberRequest) (Number, error) {
	var out Number
	if err := c.do(ctx, http.MethodPatch, "/update-phone-number/"+url.PathEscape(e164), req, &out); err != nil {
		return Number{}, err
	}
	return out, nil
}

// GetNumber reads a number by its E.164, so the caller can verify Retell holds
// the binding it expects.
func (c *Client) GetNumber(ctx context.Context, e164 string) (Number, error) {
	var out Number
	if err := c.do(ctx, http.MethodGet, "/get-phone-number/"+url.PathEscape(e164), nil, &out); err != nil {
		return Number{}, err
	}
	return out, nil
}

// DeleteNumber removes a number from Retell (it stays owned in our supplier
// account). A 404 is success — the number is already gone.
func (c *Client) DeleteNumber(ctx context.Context, e164 string) error {
	err := c.do(ctx, http.MethodDelete, "/delete-phone-number/"+url.PathEscape(e164), nil, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}
