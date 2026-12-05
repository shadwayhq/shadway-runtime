package steel

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"

	"github.com/shadwayhq/shadway-runtime/providers/browser/internal/secretjson"
)

// protectedTypeAction exists only at the provider sink. MarshalJSON escapes
// the broker-owned bytes directly into the transient request body without
// first converting them to a Go string.
type protectedTypeAction struct{ text []byte }

func (protectedTypeAction) clearEncodedJSON() {}

func (a protectedTypeAction) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`{"action":"type_text","text":`)
	secretjson.WriteString(&b, a.text)
	b.WriteByte('}')
	return b.Bytes(), nil
}

// ComputerAction is one POST /v1/sessions/{id}/computer body. Steel's action
// union is flattened: only the fields for the chosen Action are set.
type ComputerAction struct {
	Action string `json:"action"`
	// Coordinates is [x, y] for mouse actions and the scroll origin.
	Coordinates []float64 `json:"coordinates,omitempty"`
	NumClicks   int       `json:"num_clicks,omitempty"`
	DeltaX      float64   `json:"delta_x,omitempty"`
	DeltaY      float64   `json:"delta_y,omitempty"`
	Keys        []string  `json:"keys,omitempty"`
	Text        string    `json:"text,omitempty"`
	// Duration is seconds (wait action).
	Duration float64 `json:"duration,omitempty"`
}

// Steel computer action names.
const (
	ActionMoveMouse      = "move_mouse"
	ActionClickMouse     = "click_mouse"
	ActionScroll         = "scroll"
	ActionPressKey       = "press_key"
	ActionTypeText       = "type_text"
	ActionWait           = "wait"
	ActionTakeScreenshot = "take_screenshot"
)

// computerResponse is the wire response; base64_image is set for screenshots.
type computerResponse struct {
	Base64Image string `json:"base64_image"`
	Error       string `json:"error"`
}

// Computer executes one computer action. NOT retry-safe for mutating actions —
// the caller's step discipline owns at-most-once.
func (c *Client) Computer(ctx context.Context, sessionID string, action ComputerAction) error {
	var out computerResponse
	if err := c.do(ctx, http.MethodPost, "/v1/sessions/"+sessionID+"/computer", action, &out); err != nil {
		return err
	}
	if out.Error != "" {
		// A 2xx carrying an action-level error is definitive: the action was
		// received and refused, not lost.
		return definite(fmt.Errorf("steel: computer %s: %s", action.Action, out.Error))
	}
	return nil
}

// ProtectedType sends plaintext only at the vendor boundary. The byte slice is
// never stored on a general computer action and is serialized solely into the
// transient HTTP request body.
func (c *Client) ProtectedType(ctx context.Context, sessionID string, text []byte) error {
	var out computerResponse
	if err := c.do(ctx, http.MethodPost, "/v1/sessions/"+sessionID+"/computer", protectedTypeAction{text: text}, &out); err != nil {
		return err
	}
	if out.Error != "" {
		return definite(fmt.Errorf("steel: protected type: %s", out.Error))
	}
	return nil
}

// TakeScreenshot captures the current frame as PNG bytes. Retry-safe.
func (c *Client) TakeScreenshot(ctx context.Context, sessionID string) ([]byte, error) {
	var out computerResponse
	err := c.do(ctx, http.MethodPost, "/v1/sessions/"+sessionID+"/computer",
		ComputerAction{Action: ActionTakeScreenshot}, &out)
	if err != nil {
		return nil, err
	}
	if out.Error != "" {
		return nil, fmt.Errorf("steel: take_screenshot: %s", out.Error)
	}
	if out.Base64Image == "" {
		return nil, errors.New("steel: take_screenshot returned no image")
	}
	png, err := base64.StdEncoding.DecodeString(out.Base64Image)
	if err != nil {
		return nil, fmt.Errorf("steel: decode screenshot: %w", err)
	}
	return png, nil
}
