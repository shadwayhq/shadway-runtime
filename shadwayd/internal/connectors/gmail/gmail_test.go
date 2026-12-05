package gmail_test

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
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/gmail"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google/googletest"
)

type bearer struct{ base http.RoundTripper }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+googletest.Token)
	return b.base.RoundTrip(r)
}

func noSleep(context.Context, time.Duration) error { return nil }

func conn(g *googletest.Server) connectors.Connection {
	return connectors.Connection{ID: "con_gm", ConnectorID: gmail.ID, HTTP: &http.Client{Transport: bearer{base: g.Client().Transport}}}
}

func TestConformance(t *testing.T) {
	g := googletest.New(t)
	withFile := g.ReceiveFile("Invoice INV-7", "Attached.", "INV-7.pdf", "application/pdf", []byte("%PDF-1.7 invoice"))
	connectortest.Run(t, connectortest.Spec{
		New: func(t *testing.T, effects connectors.Effects, _ *slog.Logger) connectors.Connector {
			return gmail.New(google.Options{APIBaseURL: g.URL, Effects: effects, Sleep: noSleep})
		},
		Connection: func(*testing.T) connectors.Connection { return conn(g) },
		Secrets:    []string{googletest.Token},
		Dispatches: g.Effects,
		Cases: map[string]connectortest.Case{
			"message.lookup": {Request: connectors.Request{Object: "message", Operation: connectors.OpLookup, Params: map[string]any{"label": "INBOX"}}},
			"message.create": {Request: connectors.Request{Object: "message", Operation: connectors.OpCreate, IdempotencyKey: "k-send",
				Params: map[string]any{"to": []any{"ap@example.org"}, "subject": "Invoice INV-3 received ✓", "body": "Thanks."}}},
			"message.update": {Request: connectors.Request{Object: "message", Operation: connectors.OpUpdate, IdempotencyKey: "k-label",
				Params: map[string]any{"message_id": "gm-1", "add_labels": []any{"Filed"}}}},
			"attachment.lookup": {Request: connectors.Request{Object: "attachment", Operation: connectors.OpLookup, Params: map[string]any{"message_id": withFile}}},
			"label.lookup":      {Request: connectors.Request{Object: "label", Operation: connectors.OpLookup}},
			"label.create": {Request: connectors.Request{Object: "label", Operation: connectors.OpCreate, IdempotencyKey: "k-newlabel",
				Params: map[string]any{"name": "Invoices"}}},
		},
		Errors: []connectortest.ErrorCase{
			{Name: "missing message", Request: connectors.Request{Object: "message", Operation: connectors.OpUpdate, IdempotencyKey: "k-nf",
				Params: map[string]any{"message_id": "nope", "add_labels": "Filed"}}, WantCode: connectors.CodeNotFound},
			{Name: "header injection", Request: connectors.Request{Object: "message", Operation: connectors.OpCreate, IdempotencyKey: "k-inj",
				Params: map[string]any{"to": "a@example.org\r\nBcc: evil@example.org", "subject": "x"}}, WantCode: connectors.CodeBadInput},
			{Name: "insufficient scope", Request: connectors.Request{Object: "label", Operation: connectors.OpLookup},
				Arrange: func(*testing.T) { g.Fail("", 403, "insufficientPermissions", 1) }, WantCode: connectors.CodeRejected},
			{Name: "rate limited", Request: connectors.Request{Object: "label", Operation: connectors.OpLookup},
				Arrange: func(*testing.T) { g.Fail("", 429, "rateLimitExceeded", 4) }, WantCode: connectors.CodeUnavailable},
			{Name: "send lost", Request: connectors.Request{Object: "message", Operation: connectors.OpCreate, IdempotencyKey: "k-lost",
				Params: map[string]any{"to": "a@example.org", "subject": "x"}}, Arrange: func(*testing.T) { g.Fail(http.MethodPost, 500, "backendError", 1) },
				WantCode: connectors.CodeUnknownOutcome},
		},
		Metadata: []connectors.Scope{{Level: "label"}, {}},
		Triggers: map[string]connectortest.TriggerCase{
			"new_message": {Change: func(*testing.T) { g.Receive("PO 1001") }},
		},
	})
}

func TestLabelCreateReturnsExisting(t *testing.T) {
	g := googletest.New(t)
	c := gmail.New(google.Options{APIBaseURL: g.URL, Effects: connectortest.NewMemoryEffects(), Sleep: noSleep})
	resp, err := c.Do(context.Background(), conn(g), connectors.Request{Object: "label", Operation: connectors.OpCreate, IdempotencyKey: "k", Params: map[string]any{"name": "filed"}})
	if err != nil || resp.Output["id"] != "Label_1" || g.Effects() != 0 {
		t.Fatalf("existing label = %+v %v", resp, err)
	}
}

func TestReadingAMessageGivesItsTextAndFiles(t *testing.T) {
	g := googletest.New(t)
	c := gmail.New(google.Options{APIBaseURL: g.URL, Effects: connectortest.NewMemoryEffects(), Sleep: noSleep})
	pdf := bytes.Repeat([]byte("%PDF-1.7 "), 40) // large enough that Gmail serves it by attachment id
	id := g.ReceiveFile("Signed NDA", "Signed copy attached.", "NDA-Acme.pdf", "application/pdf", pdf)

	resp, err := c.Do(context.Background(), conn(g), connectors.Request{Object: "message", Operation: connectors.OpLookup, Params: map[string]any{"message_id": id}})
	if err != nil {
		t.Fatal(err)
	}
	msgs, _ := resp.Output["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("look-up by id = %+v, want one message", resp.Output)
	}
	m := msgs[0].(map[string]any)
	if m["body_text"] != "Signed copy attached." || m["attachment_count"] != 1 || m["from"] != "vendor@example.org" {
		t.Fatalf("message = %+v", m)
	}

	resp, err = c.Do(context.Background(), conn(g), connectors.Request{Object: "attachment", Operation: connectors.OpLookup, Params: map[string]any{"message_id": id, "filename": "nda"}})
	if err != nil {
		t.Fatal(err)
	}
	files, _ := resp.Output["attachments"].([]any)
	if len(files) != 1 {
		t.Fatalf("attachments = %+v", resp.Output)
	}
	f := files[0].(map[string]any)
	got, _ := base64.StdEncoding.DecodeString(f["content_base64"].(string))
	if f["filename"] != "NDA-Acme.pdf" || f["mime_type"] != "application/pdf" || !bytes.Equal(got, pdf) {
		t.Fatalf("attachment = %v %v, %d bytes", f["filename"], f["mime_type"], len(got))
	}

	resp, err = c.Do(context.Background(), conn(g), connectors.Request{Object: "attachment", Operation: connectors.OpLookup, Params: map[string]any{"message_id": id, "filename": "invoice"}})
	if err != nil || resp.Output["count"] != 0 {
		t.Fatalf("a name that matches nothing = %+v %v", resp.Output, err)
	}
}

func TestAReplyStaysInItsThreadWithItsFiles(t *testing.T) {
	g := googletest.New(t)
	c := gmail.New(google.Options{APIBaseURL: g.URL, Effects: connectortest.NewMemoryEffects(), Sleep: noSleep})
	in := g.ReceiveFile("Contract", "Please sign.", "Contract.pdf", "application/pdf", []byte("contract"))
	orig := g.Message(in)

	read, err := c.Do(context.Background(), conn(g), connectors.Request{Object: "attachment", Operation: connectors.OpLookup, Params: map[string]any{"message_id": in}})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(context.Background(), conn(g), connectors.Request{
		Object: "message", Operation: connectors.OpCreate, IdempotencyKey: "k-reply",
		Params: map[string]any{"to": "vendor@example.org", "body": "Signed and attached.", "thread_id": orig.ThreadID, "attachments": read.Output["attachments"]},
	})
	if err != nil {
		t.Fatal(err)
	}
	sent := g.Message(resp.Output["message_id"].(string))
	if sent.ThreadID != orig.ThreadID || sent.InReplyTo != orig.MessageID || sent.Subject != "Re: Contract" {
		t.Fatalf("reply = thread %s in-reply-to %s subject %q; want %s, %s, Re: Contract", sent.ThreadID, sent.InReplyTo, sent.Subject, orig.ThreadID, orig.MessageID)
	}
	if sent.Body != "Signed and attached." || len(sent.Attachments) != 1 || sent.Attachments[0].Filename != "Contract.pdf" || string(sent.Attachments[0].Data) != "contract" {
		t.Fatalf("reply carried %q and %+v", sent.Body, sent.Attachments)
	}
}

func TestASendRefusesFilesThatAreNotFiles(t *testing.T) {
	g := googletest.New(t)
	c := gmail.New(google.Options{APIBaseURL: g.URL, Effects: connectortest.NewMemoryEffects(), Sleep: noSleep})
	_, err := c.Do(context.Background(), conn(g), connectors.Request{
		Object: "message", Operation: connectors.OpCreate, IdempotencyKey: "k-bad",
		Params: map[string]any{"to": "a@example.org", "subject": "x", "attachments": []any{map[string]any{"filename": "a.pdf", "content_base64": "%%%"}}},
	})
	if connectors.CodeOf(err) != connectors.CodeBadInput || g.Effects() != 0 {
		t.Fatalf("bad attachment = %v, %d sends", err, g.Effects())
	}
}
