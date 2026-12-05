package steel

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeCDP serves the CDP handshake and the calls InspectPoint makes, answering
// Runtime.evaluate with value.
func fakeCDP(t *testing.T, pages []map[string]string, value any, gotQuery *string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*gotQuery = r.URL.RawQuery
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + acceptKey(r.Header.Get("Sec-WebSocket-Key")) + "\r\n\r\n")
		_ = rw.Flush()
		ws := &wsConn{conn: conn, br: bufio.NewReader(rw), client: false}
		for {
			raw, err := ws.readMessage()
			if err != nil {
				return
			}
			var msg struct {
				ID     int    `json:"id"`
				Method string `json:"method"`
			}
			_ = json.Unmarshal(raw, &msg)
			var result any = map[string]any{}
			switch msg.Method {
			case "Target.getTargets":
				infos := []map[string]string{{"targetId": "worker", "type": "service_worker"}}
				infos = append(infos, pages...)
				result = map[string]any{"targetInfos": infos}
			case "Target.attachToTarget":
				result = map[string]any{"sessionId": "cdp-session"}
			case "Page.getFrameTree":
				result = map[string]any{"frameTree": map[string]any{"frame": map[string]any{"id": "frame-1"}}}
			case "Page.createIsolatedWorld":
				result = map[string]any{"executionContextId": 7}
			case "Runtime.evaluate":
				// An unrelated event first: the client must skip it.
				_ = ws.writeText([]byte(`{"method":"Runtime.consoleAPICalled","params":{}}`))
				result = map[string]any{"result": map[string]any{"value": value}}
			}
			reply, _ := json.Marshal(map[string]any{"id": msg.ID, "result": result})
			if err := ws.writeText(reply); err != nil {
				return
			}
		}
	}))
}

func TestInspectPoint(t *testing.T) {
	var query string
	link := map[string]any{"role": "link", "name": "F-Droid 2.0", "href": "https://f-droid.org/"}
	srv := fakeCDP(t, []map[string]string{{"targetId": "page-1", "type": "page", "url": "https://news.ycombinator.com/"}}, link, &query)
	defer srv.Close()

	c, err := NewClient(Config{APIKey: "key", BaseURL: srv.URL, ConnectURL: "ws" + strings.TrimPrefix(srv.URL, "http")})
	if err != nil {
		t.Fatal(err)
	}
	el, ok, err := c.InspectPoint(context.Background(), "sess-1", 40, 90)
	if err != nil || !ok {
		t.Fatalf("InspectPoint = %v, %v", ok, err)
	}
	if el.Role != "link" || el.Href != "https://f-droid.org/" || el.Name != "F-Droid 2.0" {
		t.Fatalf("element = %+v", el)
	}
	if !strings.Contains(query, "sessionId=sess-1") || !strings.Contains(query, "apiKey=key") {
		t.Fatalf("connect query = %q", query)
	}
}

func TestInspectPointEmptyIsUnavailable(t *testing.T) {
	var query string
	srv := fakeCDP(t, []map[string]string{{"targetId": "page-1", "type": "page"}}, nil, &query)
	defer srv.Close()

	c, err := NewClient(Config{APIKey: "key", BaseURL: srv.URL, ConnectURL: "ws" + strings.TrimPrefix(srv.URL, "http")})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := c.InspectPoint(context.Background(), "sess-1", 1, 1); err != nil || ok {
		t.Fatalf("InspectPoint = %v, %v; want unavailable", ok, err)
	}
}
