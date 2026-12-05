package steel

import (
	"context"
	"encoding/json"
	"net/http"
)

// Session is the vendor's session view — only the fields the provider reads.
type Session struct {
	ID               string `json:"id"`
	Status           string `json:"status"` // live | released | failed
	SessionViewerURL string `json:"sessionViewerUrl"`
	// DebugURL is the embeddable live player. It carries no credential: anyone
	// holding it can watch the session and, unless told otherwise, drive it.
	DebugURL      string `json:"debugUrl"`
	ReleaseReason string `json:"releaseReason"`
}

// Dimensions is the browser viewport.
type Dimensions struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

// CreateSessionRequest configures POST /v1/sessions. SessionID is the
// client-chosen UUID — the adoption handle after an ambiguous create.
type CreateSessionRequest struct {
	SessionID  string      `json:"sessionId,omitempty"`
	TimeoutMS  int         `json:"timeout,omitempty"`
	Dimensions *Dimensions `json:"dimensions,omitempty"`
	ProxyURL   string      `json:"proxyUrl,omitempty"`
	// Headless is sent explicitly false: only headful sessions stream the
	// live view over WebRTC, and a vendor default change must not silently
	// switch every run to the legacy screencast.
	Headless *bool `json:"headless,omitempty"`
	// Fullscreen drops the browser UI from the screen the viewer streams.
	Fullscreen bool `json:"fullscreen,omitempty"`
	// SessionContext seeds cookies and storage from an earlier session.
	SessionContext json.RawMessage `json:"sessionContext,omitempty"`
}

// CreateSession starts a browser session. NOT retry-safe: Steel documents no
// create idempotency, so the caller treats an ambiguous failure as
// effect-unknown and probes GetSession with its chosen id instead of POSTing
// again.
func (c *Client) CreateSession(ctx context.Context, req CreateSessionRequest) (Session, error) {
	var out Session
	if err := c.do(ctx, http.MethodPost, "/v1/sessions", req, &out); err != nil {
		return Session{}, err
	}
	return out, nil
}

// GetSession reads a session. Retry-safe.
func (c *Client) GetSession(ctx context.Context, id string) (Session, error) {
	var out Session
	if err := c.do(ctx, http.MethodGet, "/v1/sessions/"+id, nil, &out); err != nil {
		return Session{}, err
	}
	return out, nil
}

// GetSessionContext reads a live session's cookies and storage, the shape
// CreateSessionRequest.SessionContext takes. Retry-safe. The body holds live
// credentials; callers keep it in memory only.
func (c *Client) GetSessionContext(ctx context.Context, id string) (json.RawMessage, error) {
	var out json.RawMessage
	if err := c.do(ctx, http.MethodGet, "/v1/sessions/"+id+"/context", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// LiveDetails is the live session view; pages[0] is the active page.
type LiveDetails struct {
	Pages []LivePage `json:"pages"`
}

// LivePage is one open page.
type LivePage struct {
	URL string `json:"url"`
}

// GetLiveDetails reads the live page list. Retry-safe; fails once the session
// is no longer live.
func (c *Client) GetLiveDetails(ctx context.Context, id string) (LiveDetails, error) {
	var out LiveDetails
	if err := c.do(ctx, http.MethodGet, "/v1/sessions/"+id+"/live-details", nil, &out); err != nil {
		return LiveDetails{}, err
	}
	return out, nil
}

// ReleaseSession ends a session. Idempotent in effect: releasing a session
// that is already gone is success for the caller's purposes, so a 404 is
// swallowed here.
func (c *Client) ReleaseSession(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodPost, "/v1/sessions/"+id+"/release", struct{}{}, nil)
	if Status(err) == http.StatusNotFound {
		return nil
	}
	return err
}
