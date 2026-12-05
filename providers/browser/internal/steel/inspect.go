package steel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"
)

const (
	defaultConnectURL = "wss://connect.steel.dev"
	// inspectTimeout bounds one inspection end to end. The caller fails closed
	// on any error, so a slow inspection costs a gated step, never a hung one.
	inspectTimeout = 8 * time.Second
)

// Element is the control under a viewport point, as the page's DOM reports it.
type Element struct {
	Role        string `json:"role"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Href        string `json:"href"`
	NearbyText  string `json:"nearby"`
	InForm      bool   `json:"inForm"`
	FormMethod  string `json:"method"`
	FormAction  string `json:"action"`
	SubmitsForm bool   `json:"submits"`
}

// inspectScript resolves the point to its actionable control. It runs in an
// isolated world, so the page's own scripts cannot replace elementFromPoint or
// closest to misreport what sits under the click. Coordinates are screenshot
// pixels, scaled to CSS pixels by the device pixel ratio. A point inside a
// frame resolves to the frame itself, which is reported as not inspectable.
const inspectScript = `(() => {
  const r = window.devicePixelRatio || 1;
  const hit = document.elementFromPoint(%d / r, %d / r);
  if (!hit || hit.tagName === 'IFRAME' || hit.tagName === 'FRAME') return null;
  const el = hit.closest('a[href],button,input,select,textarea,summary,label,[role],[onclick]') || hit;
  const tag = el.tagName.toLowerCase();
  const type = (el.getAttribute('type') || '').toLowerCase();
  const implicit = tag === 'a' && el.hasAttribute('href') ? 'link'
    : tag === 'button' || (tag === 'input' && ['submit', 'button', 'reset', 'image'].includes(type)) ? 'button'
    : tag === 'input' && (type === 'checkbox' || type === 'radio') ? type
    : tag === 'input' || tag === 'textarea' ? 'textbox'
    : tag === 'select' ? 'combobox' : '';
  const clip = (s) => String(s || '').replace(/\s+/g, ' ').trim().slice(0, 200);
  const form = el.form || el.closest('form');
  const submits = !!form && ((tag === 'button' && (type === '' || type === 'submit')) || (tag === 'input' && (type === 'submit' || type === 'image')));
  return {
    role: (el.getAttribute('role') || implicit).toLowerCase(),
    name: clip(el.getAttribute('aria-label') || el.innerText || el.value || el.getAttribute('title') || el.getAttribute('alt')),
    type,
    href: tag === 'a' ? String(el.href || '') : '',
    nearby: clip(el.parentElement && el.parentElement.innerText),
    inForm: !!form,
    method: form ? (form.getAttribute('method') || 'get').toLowerCase() : '',
    action: form ? String(form.action || '') : '',
    submits,
  };
})()`

// InspectPoint reads the control at (x, y) on the session's active page over
// the Chrome DevTools Protocol. ok is false when the point is empty, inside a
// frame, or the active page is ambiguous; the caller treats that as "no
// evidence", never as a harmless control.
func (c *Client) InspectPoint(ctx context.Context, sessionID string, x, y int) (el Element, ok bool, err error) {
	raw, err := c.evaluate(ctx, sessionID, fmt.Sprintf(inspectScript, x, y))
	if err != nil || raw == nil {
		return Element{}, false, err
	}
	if err := json.Unmarshal(raw, &el); err != nil {
		return Element{}, false, fmt.Errorf("steel: decode inspection: %w", err)
	}
	return el, true, nil
}

// maxPageText bounds the visible text a page read returns. A page's readable
// content rarely needs more, and the reasoner's context is shared with the
// screenshot and the step history.
const maxPageText = 12000

// pageScript reads the active page's address, title, and visible text. Visible
// text is innerText, so hidden elements and script contents are left out.
var pageScript = fmt.Sprintf(`(() => ({
  url: String(location.href || ''),
  scrollY: Math.round(window.scrollY || 0),
  title: String(document.title || '').slice(0, 300),
  text: String((document.body && document.body.innerText) || '').replace(/\n{3,}/g, '\n\n').slice(0, %d),
}))()`, maxPageText)

// Page is what a page read returns. All of it is web content: untrusted.
type Page struct {
	URL     string `json:"url"`
	ScrollY int    `json:"scrollY"`
	Title   string `json:"title"`
	Text    string `json:"text"`
}

// ReadPage reads the active page's address, title, and visible text over CDP.
// ok is false when the active page is ambiguous.
func (c *Client) ReadPage(ctx context.Context, sessionID string) (page Page, ok bool, err error) {
	raw, err := c.evaluate(ctx, sessionID, pageScript)
	if err != nil || raw == nil {
		return Page{}, false, err
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		return Page{}, false, fmt.Errorf("steel: decode page: %w", err)
	}
	return page, true, nil
}

// CDPURL is the session's CDP websocket endpoint, for a driver that attaches
// to the browser directly. It embeds the API key: bearer material that must
// only travel to a trusted local driver.
func (c *Client) CDPURL(sessionID string) string {
	query := url.Values{"apiKey": {c.apiKey}, "sessionId": {sessionID}}
	return c.connectURL + "?" + query.Encode()
}

// evaluate runs expression on the session's active page, in an isolated world
// so the page's own scripts cannot replace the builtins it uses, and returns
// the result by value. A nil result with no error means there was no single
// active page, or the expression returned null.
func (c *Client) evaluate(ctx context.Context, sessionID, expression string) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()

	ws, err := dialWebSocket(ctx, c.CDPURL(sessionID))
	if err != nil {
		return nil, err
	}
	defer ws.Close()
	cdp := &cdpClient{ws: ws}

	target, err := c.activePage(ctx, cdp, sessionID)
	if err != nil || target == "" {
		return nil, err
	}

	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := cdp.call("", "Target.attachToTarget", map[string]any{"targetId": target, "flatten": true}, &attached); err != nil {
		return nil, err
	}
	defer func() {
		_ = cdp.call("", "Target.detachFromTarget", map[string]any{"sessionId": attached.SessionID}, nil)
	}()

	var tree struct {
		FrameTree struct {
			Frame struct {
				ID string `json:"id"`
			} `json:"frame"`
		} `json:"frameTree"`
	}
	if err := cdp.call(attached.SessionID, "Page.getFrameTree", nil, &tree); err != nil {
		return nil, err
	}
	var world struct {
		ContextID int `json:"executionContextId"`
	}
	if err := cdp.call(attached.SessionID, "Page.createIsolatedWorld", map[string]any{
		"frameId": tree.FrameTree.Frame.ID, "worldName": "shadway-inspect",
	}, &world); err != nil {
		return nil, err
	}
	var result struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
		Exception *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := cdp.call(attached.SessionID, "Runtime.evaluate", map[string]any{
		"expression": expression, "contextId": world.ContextID, "returnByValue": true,
	}, &result); err != nil {
		return nil, err
	}
	if result.Exception != nil {
		return nil, fmt.Errorf("steel: page script: %s", result.Exception.Text)
	}
	if len(result.Result.Value) == 0 || string(result.Result.Value) == "null" {
		return nil, nil
	}
	return result.Result.Value, nil
}

// activePage names the CDP target the computer API acts on. With one page
// open that is the page. With several, Steel's live details list the active
// page first but carry no target id, so the two are joined on URL; a URL two
// pages share is ambiguous and resolves to none.
func (c *Client) activePage(ctx context.Context, cdp *cdpClient, sessionID string) (string, error) {
	var list struct {
		Targets []struct {
			ID   string `json:"targetId"`
			Type string `json:"type"`
			URL  string `json:"url"`
		} `json:"targetInfos"`
	}
	if err := cdp.call("", "Target.getTargets", nil, &list); err != nil {
		return "", err
	}
	pages := list.Targets[:0]
	for _, t := range list.Targets {
		if t.Type == "page" {
			pages = append(pages, t)
		}
	}
	if len(pages) == 1 {
		return pages[0].ID, nil
	}
	details, err := c.GetLiveDetails(ctx, sessionID)
	if err != nil || len(details.Pages) == 0 {
		return "", err
	}
	match := ""
	for _, p := range pages {
		if p.URL == details.Pages[0].URL {
			if match != "" {
				return "", nil
			}
			match = p.ID
		}
	}
	return match, nil
}

// cdpClient issues one CDP call at a time over a connection it does not share.
type cdpClient struct {
	ws   *wsConn
	next int
}

func (c *cdpClient) call(session, method string, params, out any) error {
	c.next++
	id := c.next
	msg := map[string]any{"id": id, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if session != "" {
		msg["sessionId"] = session
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if err := c.ws.writeText(body); err != nil {
		return err
	}
	for {
		raw, err := c.ws.readMessage()
		if err != nil {
			return fmt.Errorf("steel: cdp %s: %w", method, err)
		}
		var reply struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(raw, &reply); err != nil {
			return fmt.Errorf("steel: cdp %s: %w", method, err)
		}
		if reply.ID != id {
			continue // an event, or a stale reply
		}
		if reply.Error != nil {
			return fmt.Errorf("steel: cdp %s: %s", method, reply.Error.Message)
		}
		if out == nil {
			return nil
		}
		if len(reply.Result) == 0 {
			return errors.New("steel: cdp " + method + ": empty result")
		}
		return json.Unmarshal(reply.Result, out)
	}
}
