package steel

import (
	"context"
	"net/http"
)

// DOMElement is one interactive node of a session's DOM/accessibility
// snapshot. Handle is the vendor's stable node reference; FrameOrigin is the
// origin of the frame the node lives in, which is the destination a protected
// fill is authorized against — never the top page's URL alone.
type DOMElement struct {
	Handle      string  `json:"handle"`
	FrameOrigin string  `json:"frameOrigin"`
	Role        string  `json:"role"`
	Name        string  `json:"name"`
	InputType   string  `json:"inputType"`
	Editable    bool    `json:"editable"`
	Visible     bool    `json:"visible"`
	X           float64 `json:"x"`
	Y           float64 `json:"y"`
	Width       float64 `json:"width"`
	Height      float64 `json:"height"`
}

// DOMSnapshot is the session's current DOM/accessibility view: the active
// page URL, its visible text, and the interactive elements with their frame
// origins and viewport bounds.
type DOMSnapshot struct {
	URL      string       `json:"url"`
	Text     string       `json:"text"`
	Elements []DOMElement `json:"elements"`
}

// DOMSnapshot reads the session's live DOM/accessibility snapshot. Retry-safe
// read. A vendor or plan without the endpoint answers 404/405/501, which
// [IsDOMUnavailable] classifies; the caller must treat that as "no DOM
// evidence" and block any feature that needs it — never fall back to pixels.
func (c *Client) DOMSnapshot(ctx context.Context, sessionID string) (DOMSnapshot, error) {
	var out DOMSnapshot
	if err := c.do(ctx, http.MethodGet, "/v1/sessions/"+sessionID+"/dom", nil, &out); err != nil {
		return DOMSnapshot{}, err
	}
	return out, nil
}

// IsDOMUnavailable reports whether err means the vendor cannot serve a DOM
// snapshot at all — the endpoint (or the session) is not there — as opposed to
// a transient failure. Both block a DOM-gated feature; only this one is
// definitive.
func IsDOMUnavailable(err error) bool {
	switch Status(err) {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return true
	default:
		return false
	}
}
