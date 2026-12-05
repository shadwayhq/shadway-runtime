package sharepoint_test

import (
	"context"
	"encoding/base64"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/connectortest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/msgraph"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/msgraph/graphtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/sharepoint"
)

type bearer struct{ base http.RoundTripper }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+graphtest.Token)
	return b.base.RoundTrip(r)
}

func noSleep(context.Context, time.Duration) error { return nil }

func conn(g *graphtest.Server) connectors.Connection {
	return connectors.Connection{ID: "con_sp", ConnectorID: sharepoint.ID, HTTP: &http.Client{Transport: bearer{base: g.Client().Transport}}}
}

func p(kv ...any) map[string]any {
	out := map[string]any{"drive_id": "drive-1"}
	for i := 0; i < len(kv); i += 2 {
		out[kv[i].(string)] = kv[i+1]
	}
	return out
}

func TestConformance(t *testing.T) {
	g := graphtest.New(t)
	connectortest.Run(t, connectortest.Spec{
		New: func(t *testing.T, effects connectors.Effects, _ *slog.Logger) connectors.Connector {
			return sharepoint.New(msgraph.Options{BaseURL: g.BaseURL(), Effects: effects, Sleep: noSleep})
		},
		Connection: func(*testing.T) connectors.Connection { return conn(g) },
		Secrets:    []string{graphtest.Token},
		Dispatches: g.Effects,
		Cases: map[string]connectortest.Case{
			"folder.lookup": {Request: connectors.Request{Object: "folder", Operation: connectors.OpLookup, Params: p("path", "Invoices")}},
			"folder.create": {Request: connectors.Request{Object: "folder", Operation: connectors.OpCreate, IdempotencyKey: "k-folder", Params: p("parent_id", "folder-1", "name", "2026-09")}},
			"file.lookup":   {Request: connectors.Request{Object: "file", Operation: connectors.OpLookup, Params: p("query", "invoices")}},
			"file.create": {Request: connectors.Request{Object: "file", Operation: connectors.OpCreate, IdempotencyKey: "k-upload",
				Params: p("parent_id", "folder-1", "name", "PO-1001.txt", "content_text", "purchase order 1001")}},
			"file.update": {Request: connectors.Request{Object: "file", Operation: connectors.OpUpdate, IdempotencyKey: "k-move",
				Params: p("item_id", "book-1", "destination_folder_id", "folder-1")}},
		},
		Errors: []connectortest.ErrorCase{
			{Name: "missing path", Request: connectors.Request{Object: "file", Operation: connectors.OpLookup, Params: p("path", "Nope/None.pdf")}, WantCode: connectors.CodeNotFound},
			{Name: "access denied", Request: connectors.Request{Object: "file", Operation: connectors.OpLookup, Params: p("item_id", "book-1")},
				Arrange: func(*testing.T) { g.Fail("", 403, "accessDenied", 1) }, WantCode: connectors.CodeRejected},
			{Name: "unavailable", Request: connectors.Request{Object: "file", Operation: connectors.OpLookup, Params: p("item_id", "book-1")},
				Arrange: func(*testing.T) { g.Fail("", 503, "serviceNotAvailable", 4) }, WantCode: connectors.CodeUnavailable},
			{Name: "name taken", Request: connectors.Request{Object: "file", Operation: connectors.OpCreate, IdempotencyKey: "k-taken",
				Params: p("parent_id", "folder-1", "name", "PO-1001.txt", "content_text", "a different, longer body")}, WantCode: connectors.CodeRejected},
			{Name: "bad name", Request: connectors.Request{Object: "file", Operation: connectors.OpCreate, IdempotencyKey: "k-badname",
				Params: p("name", "a/b.txt", "content_text", "x")}, WantCode: connectors.CodeBadInput},
			{Name: "upload interrupted", Request: connectors.Request{Object: "file", Operation: connectors.OpCreate, IdempotencyKey: "k-504",
				Params: p("parent_id", "folder-1", "name", "late.txt", "content_text", "x")},
				Arrange: func(*testing.T) { g.Fail(http.MethodPut, 504, "", 1) }, WantCode: connectors.CodeUnknownOutcome},
		},
		Metadata: []connectors.Scope{
			{Level: "site"}, {Level: "drive", Selected: map[string]string{"site": "site-1"}},
			{Level: "folder", Selected: map[string]string{"drive": "drive-1"}},
			{Level: "file", Selected: map[string]string{"drive": "drive-1"}, Query: "xlsx"},
			{Selected: map[string]string{"drive": "drive-1"}},
		},
		Triggers: map[string]connectortest.TriggerCase{
			"file_changed": {Params: map[string]string{"drive_id": "drive-1", "folder_id": "folder-1"},
				Change: func(*testing.T) { g.AddFile("drive-1", "folder-1", "scan.pdf") }},
		},
	})
}

func TestCreateFolderIsNatural(t *testing.T) {
	g := graphtest.New(t)
	c := sharepoint.New(msgraph.Options{BaseURL: g.BaseURL(), Effects: connectortest.NewMemoryEffects(), Sleep: noSleep})
	resp, err := c.Do(context.Background(), conn(g), connectors.Request{Object: "folder", Operation: connectors.OpCreate, IdempotencyKey: "k1", Params: p("name", "Invoices")})
	if err != nil || resp.Output["id"] != "folder-1" || g.Effects() != 0 {
		t.Fatalf("an existing folder is returned, not recreated: %+v %v effects=%d", resp, err, g.Effects())
	}
}

func TestShareLinkReusesExisting(t *testing.T) {
	g := graphtest.New(t)
	c := sharepoint.New(msgraph.Options{BaseURL: g.BaseURL(), Effects: connectortest.NewMemoryEffects(), Sleep: noSleep})
	req := connectors.Request{Object: "file", Operation: connectors.OpCall, IdempotencyKey: "s1", Params: p("operation", "share_link", "item_id", "book-1")}
	first, err := c.Do(context.Background(), conn(g), req)
	if err != nil || first.Output["web_url"] == "" {
		t.Fatalf("share: %+v %v", first, err)
	}
	req.IdempotencyKey = "s2"
	second, err := c.Do(context.Background(), conn(g), req)
	if err != nil || second.Output["web_url"] != first.Output["web_url"] || g.Effects() != 1 {
		t.Fatalf("a second link of the same kind is reused: %+v %v effects=%d", second, err, g.Effects())
	}
	req.Params["link_type"] = "admin"
	if _, err := c.Do(context.Background(), conn(g), req); connectors.CodeOf(err) != connectors.CodeBadInput {
		t.Fatalf("bad link type: %v", err)
	}
}

func TestSubscribeUsesDriveRoot(t *testing.T) {
	g := graphtest.New(t)
	c := sharepoint.New(msgraph.Options{BaseURL: g.BaseURL(), Sleep: noSleep})
	sub, err := c.Subscribe(context.Background(), conn(g), connectors.Watch{Trigger: "file_changed", Params: map[string]string{"drive_id": "drive-1"}},
		connectors.WebhookTarget{ID: "w1", URL: "https://api.test/ingress/connectors/h", Secret: "s", Until: time.Now().Add(time.Hour)})
	if err != nil || sub.Resource != "/drives/drive-1/root" {
		t.Fatalf("subscribe: %+v %v", sub, err)
	}
}

func TestALookUpReadsFileContent(t *testing.T) {
	g := graphtest.New(t)
	c := sharepoint.New(msgraph.Options{BaseURL: g.BaseURL(), Effects: connectortest.NewMemoryEffects(), Sleep: noSleep})
	resp, err := c.Do(context.Background(), conn(g), connectors.Request{Object: "file", Operation: connectors.OpLookup, Params: p("item_id", "book-1", "with_content", true)})
	if err != nil {
		t.Fatal(err)
	}
	f := resp.Output["files"].([]any)[0].(map[string]any)
	got, _ := base64.StdEncoding.DecodeString(f["content_base64"].(string))
	if f["filename"] != "Invoices.xlsx" || string(got) != "xlsx" || f["mime_type"] == "application/octet-stream" {
		t.Fatalf("file = %v %v %q", f["filename"], f["mime_type"], got)
	}
}
