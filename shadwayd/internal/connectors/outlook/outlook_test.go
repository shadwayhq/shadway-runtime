package outlook_test

import (
	"bytes"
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
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/outlook"
)

type bearer struct{ base http.RoundTripper }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+graphtest.Token)
	return b.base.RoundTrip(r)
}

func noSleep(context.Context, time.Duration) error { return nil }

func conn(g *graphtest.Server) connectors.Connection {
	return connectors.Connection{ID: "con_ol", ConnectorID: outlook.ID, HTTP: &http.Client{Transport: bearer{base: g.Client().Transport}},
		Now: func() time.Time { return time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC) }}
}

func TestConformance(t *testing.T) {
	g := graphtest.New(t)
	withFile := g.AddInboxFile("Invoice INV-7", "Attached.", "INV-7.pdf", "application/pdf", []byte("%PDF-1.7 invoice"))
	connectortest.Run(t, connectortest.Spec{
		New: func(t *testing.T, effects connectors.Effects, _ *slog.Logger) connectors.Connector {
			return outlook.New(msgraph.Options{BaseURL: g.BaseURL(), Effects: effects, Sleep: noSleep})
		},
		Connection: func(*testing.T) connectors.Connection { return conn(g) },
		Secrets:    []string{graphtest.Token},
		Dispatches: g.Effects,
		Cases: map[string]connectortest.Case{
			"message.lookup": {Request: connectors.Request{Object: "message", Operation: connectors.OpLookup, Params: map[string]any{"limit": 10.0}}},
			"message.create": {Request: connectors.Request{Object: "message", Operation: connectors.OpCreate, IdempotencyKey: "k-send",
				Params: map[string]any{"to": []any{"ap@fabrikam.com"}, "subject": "Invoice INV-3 received", "body": "Thanks, we have it."}}},
			"message.update": {Request: connectors.Request{Object: "message", Operation: connectors.OpUpdate, IdempotencyKey: "k-read",
				Params: map[string]any{"message_id": "msg-1", "is_read": true, "categories": []any{"Filed"}}}},
			"attachment.lookup": {Request: connectors.Request{Object: "attachment", Operation: connectors.OpLookup, Params: map[string]any{"message_id": withFile}}},
			"event.lookup": {Request: connectors.Request{Object: "event", Operation: connectors.OpLookup,
				Params: map[string]any{"start": "2026-09-02T00:00:00Z", "end": "2026-09-03T00:00:00Z"}}},
			"event.create": {Request: connectors.Request{Object: "event", Operation: connectors.OpCreate, IdempotencyKey: "k-event",
				Params: map[string]any{"subject": "Site walk", "start": "2026-09-04T14:00:00", "end": "2026-09-04T15:00:00", "attendees": []any{"pm@contoso.com"}}}},
			"event.update": {Request: connectors.Request{Object: "event", Operation: connectors.OpUpdate, IdempotencyKey: "k-move",
				Params: map[string]any{"event_id": "evt-1", "start": "2026-09-02T10:00:00", "end": "2026-09-02T10:15:00"}}},
		},
		Errors: []connectortest.ErrorCase{
			{Name: "missing message", Request: connectors.Request{Object: "message", Operation: connectors.OpUpdate, IdempotencyKey: "k-nf",
				Params: map[string]any{"message_id": "nope", "is_read": true}}, WantCode: connectors.CodeNotFound},
			{Name: "no recipients", Request: connectors.Request{Object: "message", Operation: connectors.OpCreate, IdempotencyKey: "k-norcpt",
				Params: map[string]any{"subject": "x"}}, WantCode: connectors.CodeBadInput},
			{Name: "send denied", Request: connectors.Request{Object: "message", Operation: connectors.OpCreate, IdempotencyKey: "k-denied",
				Params: map[string]any{"to": "a@b.com", "subject": "x"}}, Arrange: func(*testing.T) { g.Fail("", 403, "ErrorAccessDenied", 1) }, WantCode: connectors.CodeRejected},
			{Name: "throttled", Request: connectors.Request{Object: "message", Operation: connectors.OpLookup},
				Arrange: func(*testing.T) { g.Fail("", 429, "throttledRequest", 4) }, WantCode: connectors.CodeUnavailable},
			{Name: "send lost", Request: connectors.Request{Object: "event", Operation: connectors.OpUpdate, IdempotencyKey: "k-lost",
				Params: map[string]any{"event_id": "evt-1", "subject": "Moved"}}, Arrange: func(*testing.T) { g.Fail(http.MethodPatch, 502, "generalException", 1) },
				WantCode: connectors.CodeUnknownOutcome},
		},
		Metadata: []connectors.Scope{{Level: "folder"}, {Level: "calendar"}, {}},
		Triggers: map[string]connectortest.TriggerCase{
			"new_message":   {Change: func(*testing.T) { g.AddInboxMessage("PO 1001 attached") }},
			"event_changed": {Change: func(*testing.T) { g.AddEvent("Inspection") }},
		},
	})
}

func TestSendReplayAdoptsTheSentMessage(t *testing.T) {
	g := graphtest.New(t)
	effects := connectortest.NewMemoryEffects()
	c := outlook.New(msgraph.Options{BaseURL: g.BaseURL(), Effects: effects, Sleep: noSleep})
	req := connectors.Request{Object: "message", Operation: connectors.OpCreate, IdempotencyKey: "k1",
		Params: map[string]any{"to": "ap@fabrikam.com", "subject": "Hello"}}
	resp, err := c.Do(context.Background(), conn(g), req)
	if err != nil || g.Effects() != 1 {
		t.Fatalf("send: %+v %v", resp, err)
	}
	effects.Interrupt(connectors.EffectKey{ConnectionID: "con_ol", IdempotencyKey: "k1"})
	again, err := c.Do(context.Background(), conn(g), req)
	if err != nil || g.Effects() != 1 || again.Output["internet_message_id"] != resp.Output["internet_message_id"] {
		t.Fatalf("replay adopts the sent message: %+v %v effects=%d", again, err, g.Effects())
	}
}

func TestFreeBusy(t *testing.T) {
	g := graphtest.New(t)
	c := outlook.New(msgraph.Options{BaseURL: g.BaseURL(), Sleep: noSleep})
	resp, err := c.Do(context.Background(), conn(g), connectors.Request{Object: "event", Operation: connectors.OpCall,
		Params: map[string]any{"operation": "free_busy", "schedules": []any{"pm@contoso.com"}, "start": "2026-09-02T00:00:00", "end": "2026-09-03T00:00:00"}})
	if err != nil {
		t.Fatal(err)
	}
	people, _ := resp.Output["schedules"].([]any)
	if len(people) != 1 || g.Effects() != 0 {
		t.Fatalf("free/busy = %+v", resp.Output)
	}
}

func TestOlderMessageChangesDoNotFire(t *testing.T) {
	g := graphtest.New(t)
	c := outlook.New(msgraph.Options{BaseURL: g.BaseURL(), Effects: connectortest.NewMemoryEffects(), Sleep: noSleep})
	w := connectors.Watch{Trigger: "new_message"}
	base, err := c.Poll(context.Background(), conn(g), w, "")
	if err != nil {
		t.Fatal(err)
	}
	// Marking the pre-existing message read is a delta change, not a new message.
	if _, err := c.Do(context.Background(), conn(g), connectors.Request{Object: "message", Operation: connectors.OpUpdate, IdempotencyKey: "r",
		Params: map[string]any{"message_id": "msg-1", "is_read": true}}); err != nil {
		t.Fatal(err)
	}
	res, err := c.Poll(context.Background(), conn(g), w, base.Cursor)
	if err != nil || len(res.Events) != 0 {
		t.Fatalf("events = %+v %v", res.Events, err)
	}
}

func newConnector(g *graphtest.Server) *outlook.Connector {
	return outlook.New(msgraph.Options{BaseURL: g.BaseURL(), Effects: connectortest.NewMemoryEffects(), Sleep: noSleep, UploadClient: g.Client()})
}

func TestReadingAMessageGivesItsTextAndFiles(t *testing.T) {
	g := graphtest.New(t)
	c := newConnector(g)
	id := g.AddInboxFile("Signed NDA", "Signed copy attached.", "NDA-Acme.pdf", "application/pdf", []byte("%PDF-1.7 nda"))

	resp, err := c.Do(context.Background(), conn(g), connectors.Request{Object: "message", Operation: connectors.OpLookup, Params: map[string]any{"query": "signed nda"}})
	if err != nil {
		t.Fatal(err)
	}
	msgs, _ := resp.Output["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("search = %+v, want the one message", resp.Output)
	}
	m := msgs[0].(map[string]any)
	if m["message_id"] != id || m["body_text"] != "Signed copy attached." || m["attachment_count"] != 1 {
		t.Fatalf("message = %+v", m)
	}

	resp, err = c.Do(context.Background(), conn(g), connectors.Request{Object: "attachment", Operation: connectors.OpLookup, Params: map[string]any{"message_id": id}})
	if err != nil {
		t.Fatal(err)
	}
	files, _ := resp.Output["attachments"].([]any)
	if len(files) != 1 {
		t.Fatalf("attachments = %+v, want the file and not the attached message", resp.Output)
	}
	f := files[0].(map[string]any)
	got, _ := base64.StdEncoding.DecodeString(f["content_base64"].(string))
	if f["filename"] != "NDA-Acme.pdf" || string(got) != "%PDF-1.7 nda" {
		t.Fatalf("attachment = %+v", f)
	}
}

// A reply joins the conversation and carries its files: a small one inline
// and one over Graph's 3 MB request limit through an upload session.
func TestAReplyCarriesSmallAndLargeFiles(t *testing.T) {
	g := graphtest.New(t)
	c := newConnector(g)
	in := g.AddInboxFile("Contract", "Please sign.", "Contract.pdf", "application/pdf", []byte("contract"))
	big := bytes.Repeat([]byte("0123456789"), 500_000) // 5 MB
	files := []any{
		map[string]any{"filename": "Signed.pdf", "mime_type": "application/pdf", "content_base64": base64.StdEncoding.EncodeToString([]byte("signed"))},
		map[string]any{"filename": "Scans.zip", "mime_type": "application/zip", "content_base64": base64.StdEncoding.EncodeToString(big)},
	}
	req := connectors.Request{Object: "message", Operation: connectors.OpCreate, IdempotencyKey: "k-reply",
		Params: map[string]any{"reply_to": in, "body": "Signed and attached.", "attachments": files}}
	resp, err := c.Do(context.Background(), conn(g), req)
	if err != nil {
		t.Fatal(err)
	}
	orig := g.Message(in)
	sent := g.ReplyTo(in)
	if sent == nil || sent.IsDraft || sent.ConversationID != orig.ConversationID || sent.Subject != "RE: Contract" || sent.To[0] != orig.From {
		t.Fatalf("reply = %+v", sent)
	}
	if len(sent.Attachments) != 2 || sent.Attachments[0].Name != "Signed.pdf" || !bytes.Equal(sent.Attachments[1].Data, big) {
		t.Fatalf("reply carried %d files", len(sent.Attachments))
	}
	obs, err := c.Verify(context.Background(), conn(g), req, resp)
	if err != nil || !obs.Found || !obs.Matches {
		t.Fatalf("verify of the reply = %+v %v", obs, err)
	}
}
