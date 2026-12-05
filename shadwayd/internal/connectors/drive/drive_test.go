package drive_test

import (
	"context"
	"encoding/base64"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/connectortest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/drive"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google/googletest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/webhook"
)

type bearer struct{ base http.RoundTripper }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+googletest.Token)
	return b.base.RoundTrip(r)
}

func noSleep(context.Context, time.Duration) error { return nil }

func conn(g *googletest.Server) connectors.Connection {
	return connectors.Connection{ID: "con_gd", ConnectorID: drive.ID, HTTP: &http.Client{Transport: bearer{base: g.Client().Transport}}}
}

func TestConformance(t *testing.T) {
	g := googletest.New(t)
	connectortest.Run(t, connectortest.Spec{
		New: func(t *testing.T, effects connectors.Effects, _ *slog.Logger) connectors.Connector {
			return drive.New(google.Options{APIBaseURL: g.URL, Effects: effects, Sleep: noSleep})
		},
		Connection: func(*testing.T) connectors.Connection { return conn(g) },
		Secrets:    []string{googletest.Token},
		Dispatches: g.Effects,
		Cases: map[string]connectortest.Case{
			"folder.lookup": {Request: connectors.Request{Object: "folder", Operation: connectors.OpLookup, Params: map[string]any{"folder_id": "fold-1"}}},
			"folder.create": {Request: connectors.Request{Object: "folder", Operation: connectors.OpCreate, IdempotencyKey: "k-folder",
				Params: map[string]any{"parent_id": "fold-1", "name": "2026-09"}}},
			"file.lookup": {Request: connectors.Request{Object: "file", Operation: connectors.OpLookup, Params: map[string]any{"query": "Track"}}},
			"file.create": {Request: connectors.Request{Object: "file", Operation: connectors.OpCreate, IdempotencyKey: "k-upload",
				Params: map[string]any{"parent_id": "fold-1", "name": "PO-1001.pdf", "content_base64": "JVBERi0xLjQKJcOkw7zDtsOf"}}},
			"file.update": {Request: connectors.Request{Object: "file", Operation: connectors.OpUpdate, IdempotencyKey: "k-move",
				Params: map[string]any{"file_id": "ss-1", "destination_folder_id": "fold-1", "new_name": "Tracker 2026"}}},
		},
		Errors: []connectortest.ErrorCase{
			{Name: "missing file", Request: connectors.Request{Object: "file", Operation: connectors.OpLookup, Params: map[string]any{"file_id": "nope"}}, WantCode: connectors.CodeNotFound},
			{Name: "not shared with the app", Request: connectors.Request{Object: "file", Operation: connectors.OpLookup, Params: map[string]any{"file_id": "ss-1"}},
				Arrange: func(*testing.T) { g.Fail("", 403, "appNotAuthorizedToFile", 1) }, WantCode: connectors.CodeRejected},
			{Name: "user rate limit", Request: connectors.Request{Object: "file", Operation: connectors.OpLookup, Params: map[string]any{"file_id": "ss-1"}},
				Arrange: func(*testing.T) { g.Fail("", 403, "userRateLimitExceeded", 1) }, WantCode: connectors.CodeUnavailable},
			{Name: "no content", Request: connectors.Request{Object: "file", Operation: connectors.OpCreate, IdempotencyKey: "k-empty",
				Params: map[string]any{"name": "x.txt"}}, WantCode: connectors.CodeBadInput},
			{Name: "upload lost", Request: connectors.Request{Object: "file", Operation: connectors.OpCreate, IdempotencyKey: "k-lost",
				Params: map[string]any{"name": "late.txt", "content_text": "hello"}},
				Arrange: func(*testing.T) { g.Fail(http.MethodPost, 503, "backendError", 1) }, WantCode: connectors.CodeUnknownOutcome},
		},
		Metadata: []connectors.Scope{{Level: "folder"}, {Level: "folder", Query: "Inv"}, {}},
		Triggers: map[string]connectortest.TriggerCase{
			"file_changed": {Params: map[string]string{"folder_id": "fold-1"}, Change: func(*testing.T) { g.AddFile("fold-1", "scan.pdf") }},
		},
	})
}

func TestShareIsReused(t *testing.T) {
	g := googletest.New(t)
	c := drive.New(google.Options{APIBaseURL: g.URL, Effects: connectortest.NewMemoryEffects(), Sleep: noSleep})
	req := connectors.Request{Object: "file", Operation: connectors.OpCall, IdempotencyKey: "s1",
		Params: map[string]any{"operation": "share", "file_id": "ss-1", "email": "PM@Example.com", "role": "writer"}}
	if _, err := c.Do(context.Background(), conn(g), req); err != nil {
		t.Fatal(err)
	}
	req.IdempotencyKey = "s2"
	out, err := c.Do(context.Background(), conn(g), req)
	if err != nil || g.Effects() != 1 || out.Output["email"] != "pm@example.com" {
		t.Fatalf("second share = %+v %v effects=%d", out, err, g.Effects())
	}
}

func TestPushChannelLifecycle(t *testing.T) {
	g := googletest.New(t)
	c := drive.New(google.Options{APIBaseURL: g.URL, Sleep: noSleep})
	until := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	sub, err := c.Subscribe(context.Background(), conn(g), connectors.Watch{Trigger: "file_changed"},
		connectors.WebhookTarget{ID: "cnw_1", URL: "https://api.test/ingress/connectors/h", Secret: "tok", Until: until})
	if err != nil || sub.VendorID == "" || sub.ResourceID == "" || !sub.ExpiresAt.Equal(until) {
		t.Fatalf("subscribe = %+v %v", sub, err)
	}
	if ch := g.Channels()[sub.VendorID]; ch["token"] != "tok" || ch["type"] != "web_hook" {
		t.Fatalf("channel = %v", ch)
	}
	d := connectors.Delivery{Header: http.Header{"X-Goog-Channel-Token": {"tok"}, "X-Goog-Channel-Id": {sub.VendorID}, "X-Goog-Resource-State": {"change"}}}
	if acc, err := c.Accept(sub, "tok", d); err != nil || !acc.Nudge {
		t.Fatalf("change = %+v %v", acc, err)
	}
	d.Header.Set("X-Goog-Resource-State", "sync")
	if acc, err := c.Accept(sub, "tok", d); err != nil || acc.Nudge {
		t.Fatalf("sync = %+v %v", acc, err)
	}
	d.Header.Set("X-Goog-Channel-Token", "forged")
	if _, err := c.Accept(sub, "tok", d); err != webhook.ErrUnverified {
		t.Fatalf("forged = %v", err)
	}
	if _, err := c.Renew(context.Background(), conn(g), sub, until.Add(time.Hour)); connectors.CodeOf(err) != connectors.CodeNotFound {
		t.Fatalf("renewal asks for a new channel: %v", err)
	}
	if len(g.Channels()) != 0 {
		t.Fatal("renewal stops the old channel")
	}
}

func TestALookUpReadsFileContent(t *testing.T) {
	g := googletest.New(t)
	c := drive.New(google.Options{APIBaseURL: g.URL, Effects: connectortest.NewMemoryEffects(), Sleep: noSleep})
	pdf := []byte("%PDF-1.7 MSA")
	file := g.AddFileContent("fold-1", "MSA.pdf", "application/pdf", pdf)
	doc := g.AddFileContent("fold-1", "Statement of work", "application/vnd.google-apps.document", nil)

	cases := []struct {
		name         string
		id           string
		wantFilename string
		wantMime     string
		wantContent  string
	}{
		{name: "an uploaded file", id: file, wantFilename: "MSA.pdf", wantMime: "application/pdf", wantContent: string(pdf)},
		{name: "a Google document, as PDF", id: doc, wantFilename: "Statement of work.pdf", wantMime: "application/pdf", wantContent: "%PDF export of Statement of work"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := c.Do(context.Background(), conn(g), connectors.Request{Object: "file", Operation: connectors.OpLookup,
				Params: map[string]any{"file_id": tc.id, "with_content": true}})
			if err != nil {
				t.Fatal(err)
			}
			f := resp.Output["files"].([]any)[0].(map[string]any)
			got, _ := base64.StdEncoding.DecodeString(f["content_base64"].(string))
			if f["filename"] != tc.wantFilename || f["mime_type"] != tc.wantMime || string(got) != tc.wantContent {
				t.Fatalf("file = %v %v %q", f["filename"], f["mime_type"], got)
			}
		})
	}
}
