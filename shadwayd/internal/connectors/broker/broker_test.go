package broker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
)

func TestTransportRelaysThroughProxy(t *testing.T) {
	var got proxyRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "key" || r.URL.Path != "/tools/execute/proxy" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"status":201,"data":{"id":"row1"},"headers":{"ETag":"e1"}}`))
	}))
	defer srv.Close()
	c, err := New(Config{APIKey: "key", BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: &Transport{Client: c, ConnectedAccountID: "ca_1"}}
	req, _ := http.NewRequest(http.MethodPost, "https://graph.microsoft.com/v1.0/me/x?y=1", strings.NewReader(`{"a":1}`))
	req.Header.Set("Authorization", "Bearer must-not-forward")
	req.Header.Set("Prefer", "respond-async")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 201 || string(body) != `{"id":"row1"}` || resp.Header.Get("ETag") != "e1" {
		t.Fatalf("resp %d %s", resp.StatusCode, body)
	}
	if got.Endpoint != "https://graph.microsoft.com/v1.0/me/x?y=1" || got.ConnectedAccountID != "ca_1" || string(got.Body) != `{"a":1}` {
		t.Fatalf("proxy request = %+v", got)
	}
	for _, p := range got.Parameters {
		if strings.EqualFold(p.Name, "Authorization") {
			t.Error("authorization header forwarded to the broker")
		}
	}
}

func TestTransportRefusesBinary(t *testing.T) {
	c, _ := New(Config{APIKey: "key", BaseURL: "http://127.0.0.1:1"})
	client := &http.Client{Transport: &Transport{Client: c, ConnectedAccountID: "ca_1"}}
	_, err := client.Post("https://x/upload", "application/octet-stream", strings.NewReader("\xff\xfe\x00"))
	if connectors.CodeOf(err) != connectors.CodeBadInput {
		t.Fatalf("err = %v", err)
	}
}

func TestLinkAndAccount(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/connected_accounts/link":
			_, _ = w.Write([]byte(`{"redirect_url":"https://broker/consent","connected_account_id":"ca_9"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/connected_accounts/ca_9":
			_, _ = w.Write([]byte(`{"id":"ca_9","status":"ACTIVE"}`))
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c, _ := New(Config{APIKey: "key", BaseURL: srv.URL, HTTPClient: srv.Client()})
	link, err := c.Link(context.Background(), "org:live", "ac_1", "https://api/cb?state=s")
	if err != nil || link.ConnectedAccountID != "ca_9" {
		t.Fatalf("link %+v %v", link, err)
	}
	acct, err := c.Account(context.Background(), "ca_9")
	if err != nil || !acct.Active() {
		t.Fatalf("account %+v %v", acct, err)
	}
	if err := c.Delete(context.Background(), "ca_9"); err != nil {
		t.Fatalf("delete of a gone account is a no-op: %v", err)
	}
}
