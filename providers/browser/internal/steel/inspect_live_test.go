package steel

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// TestInspectPointLive drives a real Steel session: it opens Hacker News,
// locates the top story link and its vote arrow, and checks InspectPoint reads
// both as links with their addresses. It runs only with STEEL_LIVE_API_KEY set,
// since it spends a billable session.
func TestInspectPointLive(t *testing.T) {
	key := os.Getenv("STEEL_LIVE_API_KEY")
	if key == "" {
		t.Skip("STEEL_LIVE_API_KEY not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c, err := NewClient(Config{APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	sess, err := c.CreateSession(ctx, CreateSessionRequest{
		SessionID: newUUID(), TimeoutMS: 120000, Dimensions: &Dimensions{Width: 1280, Height: 800},
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	defer func() { _ = c.ReleaseSession(context.Background(), sess.ID) }()

	story, vote := locate(ctx, t, c, sess.ID)

	start := time.Now()
	el, ok, err := c.InspectPoint(ctx, sess.ID, story.x, story.y)
	t.Logf("story inspection took %s: %+v", time.Since(start), el)
	if err != nil || !ok {
		t.Fatalf("InspectPoint(story) = %v, %v", ok, err)
	}
	if el.Role != "link" || !strings.HasPrefix(el.Href, "http") || el.Name != story.text {
		t.Fatalf("story element = %+v, want link %q", el, story.text)
	}

	// The vote arrow must never read as an ordinary link: either it resolves to
	// its vote address (gated by address) or to something that is not a link
	// (gated as unknown).
	el, _, err = c.InspectPoint(ctx, sess.ID, vote.x, vote.y)
	t.Logf("vote element: %+v", el)
	if err != nil || (el.Role == "link" && !strings.Contains(el.Href, "vote")) {
		t.Fatalf("InspectPoint(vote) = %+v, %v; want a vote link or a non-link", el, err)
	}

	live, err := c.GetSession(ctx, sess.ID)
	if err != nil || live.Status != "live" || !strings.HasPrefix(live.DebugURL, "https://") {
		t.Fatalf("GetSession = status %q, live view %t, %v; want a live session with a player", live.Status, live.DebugURL != "", err)
	}
}

// newUUID returns a random version 4 UUID, the session id Steel expects.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

type point struct {
	x, y int
	text string
}

// locate opens Hacker News over CDP and returns the screenshot-pixel centers of
// the top story link and its vote arrow.
func locate(ctx context.Context, t *testing.T, c *Client, sessionID string) (story, vote point) {
	t.Helper()
	ws, err := dialWebSocket(ctx, c.connectURL+"?"+url.Values{"apiKey": {c.apiKey}, "sessionId": {sessionID}}.Encode())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer ws.Close()
	cdp := &cdpClient{ws: ws}
	target, err := c.activePage(ctx, cdp, sessionID)
	if err != nil || target == "" {
		t.Fatalf("active page = %q, %v", target, err)
	}
	var attached struct {
		SessionID string `json:"sessionId"`
	}
	if err := cdp.call("", "Target.attachToTarget", map[string]any{"targetId": target, "flatten": true}, &attached); err != nil {
		t.Fatal(err)
	}
	if err := cdp.call(attached.SessionID, "Page.navigate", map[string]any{"url": "https://news.ycombinator.com/"}, nil); err != nil {
		t.Fatal(err)
	}
	const find = `(() => {
	  const r = window.devicePixelRatio || 1;
	  const at = (el) => { const b = el.getBoundingClientRect(); return { x: Math.round((b.left + b.width / 2) * r), y: Math.round((b.top + b.height / 2) * r), text: el.innerText.trim() }; };
	  const link = document.querySelector('.titleline > a');
	  const arrow = document.querySelector('.votearrow');
	  return link && arrow ? { story: at(link), vote: at(arrow) } : null;
	})()`
	for i := 0; i < 20; i++ {
		var out struct {
			Result struct {
				Value json.RawMessage `json:"value"`
			} `json:"result"`
		}
		if err := cdp.call(attached.SessionID, "Runtime.evaluate", map[string]any{"expression": find, "returnByValue": true}, &out); err == nil && string(out.Result.Value) != "null" {
			var got struct {
				Story, Vote struct {
					X, Y int
					Text string
				}
			}
			if err := json.Unmarshal(out.Result.Value, &got); err == nil && got.Story.Text != "" {
				return point{got.Story.X, got.Story.Y, got.Story.Text}, point{got.Vote.X, got.Vote.Y, ""}
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatal("Hacker News did not load")
	return
}
