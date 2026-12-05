package recipebind

import (
	"bytes"
	"context"
	"net/http"
	"testing"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connections"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/drive"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/gmail"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google/googletest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/sheets"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type bearer struct{ base http.RoundTripper }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+googletest.Token)
	return b.base.RoundTrip(r)
}

// googleConnections opens the workspace's Google connections on the fake
// server. The ids are real connection rows, which the idempotency store's
// claims reference.
type googleConnections struct {
	g   *googletest.Server
	ids map[string]string // connector id -> connection id
}

func (c googleConnections) Open(_ context.Context, req ConnectionRequest) (recipe.Connection, error) {
	cn := connectors.Connection{
		ID: c.ids[req.ConnectorID], OrgID: req.OrgID, Mode: req.Mode, ConnectorID: req.ConnectorID,
		HTTP: &http.Client{Transport: bearer{base: c.g.Client().Transport}},
	}
	return recipe.Connection{ID: cn.ID, OrgID: cn.OrgID, Mode: cn.Mode, ConnectorID: cn.ConnectorID, Handle: cn}, nil
}

// contractGraph files a signed contract in Drive and adds it to the register
// sheet, verifying both. Both writes are keyed on the file name, so filing
// the same contract twice changes nothing the second time.
func contractGraph() recipe.Graph {
	return recipe.Graph{
		Nodes: []recipe.Node{
			{ID: "inputs", Type: recipe.NodeInputs, Fields: []recipe.Field{
				{Name: "counterparty", Type: recipe.TypeText, Required: true},
				{Name: "file_name", Type: recipe.TypeText, Required: true},
				{Name: "text", Type: recipe.TypeText, Required: true},
				{Name: "term_months", Type: recipe.TypeNumber, Required: true},
			}},
			{ID: "save", Type: recipe.NodeCreate, Connector: &recipe.ConnectorSpec{Connector: drive.ID, Object: "file"},
				Values: map[string]string{"name": "inputs.file_name", "parent_id": `"fold-1"`, "content_text": "inputs.text"},
				Write:  &recipe.WriteSpec{Key: "inputs.file_name"}},
			{ID: "check_save", Type: recipe.NodeVerify, Target: "save"},
			{ID: "register", Type: recipe.NodeCreate, Connector: &recipe.ConnectorSpec{Connector: sheets.ID, Object: "row"},
				Values: map[string]string{
					"spreadsheet_id": `"ss-1"`, "sheet": `"Invoices"`, "idempotency_column": `"Shadway ID"`,
					"values.Invoice": "inputs.file_name", "values.Vendor": "inputs.counterparty", "values.Amount": "inputs.term_months",
				},
				Write: &recipe.WriteSpec{Key: "inputs.file_name"}},
			{ID: "check_register", Type: recipe.NodeVerify, Target: "register"},
			{ID: "result", Type: recipe.NodeOutput, Values: map[string]string{"file": "save.id", "filed": "check_save.verified", "registered": "check_register.verified"}},
		},
		Edges: []recipe.Edge{
			{From: "inputs", To: "save"}, {From: "save", To: "check_save"}, {From: "check_save", To: "register"},
			{From: "register", To: "check_register"}, {From: "check_register", To: "result"},
		},
	}
}

// TestActionFilesAContractInGoogle is Phase 1's exit test: a published action
// runs its steps through the real Drive and Sheets connectors, against the
// Google fake, with the store's idempotency floor.
func TestActionFilesAContractInGoogle(t *testing.T) {
	const name = "legal.file_contract"
	store := testStore(t)
	g := googletest.New(t)
	opts := google.Options{APIBaseURL: g.URL, Effects: connections.StoreEffects(store)}
	reg, err := connectors.NewRegistry([]connectors.Connector{drive.New(opts), sheets.New(opts)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	graph := contractGraph()
	recipe.Stamp(&graph, Facts(reg))
	if w := graph.Nodes[1].Write; w.Idempotency != recipe.IdemLookupBeforeCreate || graph.Nodes[1].Connector.EffectType != recipe.EffectTypeCreate {
		t.Fatalf("save was stamped %+v %+v", w, graph.Nodes[1].Connector)
	}

	h, _ := newHarness(t, name, graph)
	ids := map[string]string{}
	for _, app := range []string{drive.ID, sheets.ID} {
		c, err := store.InsertConnection(context.Background(), storage.NewConnection{
			OrgID: h.orgID, Mode: "test", ConnectorID: app, AuthKind: string(connectors.AuthOAuth2), DisplayName: app,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids[app] = c.ID
	}
	h.apps, h.conns = Connectors(reg), googleConnections{g: g, ids: ids}
	h.rebuild()
	inputs := map[string]any{"counterparty": "Acme Supply", "file_name": "MSA - Acme Supply.pdf", "text": "signed", "term_months": 24.0}

	first := h.place(name, inputs, 0)
	if err := h.drive(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	op := h.op(first)
	if op.Status != storage.OpCompleted {
		effs, _ := h.store.ListRecentOperationEffects(context.Background(), first, 10)
		for _, e := range effs {
			t.Logf("effect %d: %s %s %s %s", e.EffectIndex, e.Status, e.Resolution, e.Error, e.GuardReason)
		}
		t.Fatalf("status = %s (%s) %s", op.Status, op.ErrorCode, op.ProgressSummary)
	}
	out := outcomeOf(t, op)["outputs"].(map[string]any)
	if out["file"] == nil || out["filed"] != true || out["registered"] != true {
		t.Fatalf("outputs = %+v", out)
	}
	if g.Effects() != 2 {
		t.Fatalf("Google saw %d changes, want 2", g.Effects())
	}

	// The job runs the action again for the same contract: nothing changes.
	second := h.place(name, inputs, 1)
	if err := h.drive(context.Background(), second); err != nil {
		t.Fatal(err)
	}
	if op := h.op(second); op.Status != storage.OpCompleted {
		t.Fatalf("second status = %s (%s) %s", op.Status, op.ErrorCode, op.ProgressSummary)
	}
	if g.Effects() != 2 {
		t.Fatalf("Google saw %d changes after the repeat, want still 2", g.Effects())
	}
}

// TestAnAppToolRunsAgainstTheApp runs drive.upload, generated from the Drive
// manifest, the way a job's call to it runs: a firing carrying its graph,
// covered by the actions.run grant.
func TestAnAppToolRunsAgainstTheApp(t *testing.T) {
	store := testStore(t)
	g := googletest.New(t)
	opts := google.Options{APIBaseURL: g.URL, Effects: connections.StoreEffects(store)}
	reg, err := connectors.NewRegistry([]connectors.Connector{drive.New(opts)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tools, err := AppTools(reg)
	if err != nil {
		t.Fatal(err)
	}
	upload := tools["drive.upload"]

	// The harness's mandate grants actions.run, which covers the tool.
	h, taskID := newHarness(t, "actions.run", recipe.Graph{Nodes: []recipe.Node{{ID: "inputs", Type: recipe.NodeInputs}}})
	c, err := store.InsertConnection(context.Background(), storage.NewConnection{
		OrgID: h.orgID, Mode: "test", ConnectorID: drive.ID, AuthKind: string(connectors.AuthOAuth2), DisplayName: "Drive",
	})
	if err != nil {
		t.Fatal(err)
	}
	h.apps, h.conns = Connectors(reg), googleConnections{g: g, ids: map[string]string{drive.ID: c.ID}}
	h.rebuild()

	res, err := PlaceGraph(context.Background(), store, shadway.Execution{
		Action: shadway.Action{Name: "actions.run"}, IdempotencyKey: "exec:" + taskID + ":0:0",
		Authority: shadway.Authority{MaxSpendMinor: harnessSpendCap},
	}, taskID, "drive.upload", upload.Description, upload.Graph,
		map[string]any{"name": "MSA - Acme.pdf", "parent_id": "fold-1", "content_text": "signed"}, "actions.run")
	if err != nil || !res.OK {
		t.Fatalf("place = %+v, %v", res, err)
	}
	if err := h.drive(context.Background(), res.Operation.ID); err != nil {
		t.Fatal(err)
	}
	op := h.op(res.Operation.ID)
	if op.Status != storage.OpCompleted {
		t.Fatalf("status = %s (%s) %s", op.Status, op.ErrorCode, op.ProgressSummary)
	}
	out := outcomeOf(t, op)["outputs"].(map[string]any)
	if out["id"] == nil || out["verified"] != true || g.Effects() != 1 {
		t.Fatalf("outputs = %+v, Google changes = %d", out, g.Effects())
	}
}

// TestActionFilesAnEmailAttachmentInDrive runs the task a job asked for in
// the pilot: read an email's attachment and file it in Drive, the file's
// content carried from one app to the other.
func TestActionFilesAnEmailAttachmentInDrive(t *testing.T) {
	const name = "documents.file_email_attachment"
	store := testStore(t)
	g := googletest.New(t)
	opts := google.Options{APIBaseURL: g.URL, Effects: connections.StoreEffects(store)}
	reg, err := connectors.NewRegistry([]connectors.Connector{gmail.New(opts), drive.New(opts)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pdf := bytes.Repeat([]byte("%PDF-1.7 signed "), 20)
	msg := g.ReceiveFile("Signed NDA", "Attached.", "NDA - Acme.pdf", "application/pdf", pdf)

	graph := recipe.Graph{
		Nodes: []recipe.Node{
			{ID: "inputs", Type: recipe.NodeInputs, Fields: []recipe.Field{
				{Name: "message_id", Type: recipe.TypeText, Required: true},
				{Name: "folder_id", Type: recipe.TypeText, Required: true},
			}},
			{ID: "file", Type: recipe.NodeLookUp, Connector: &recipe.ConnectorSpec{Connector: gmail.ID, Object: "attachment"},
				Values: map[string]string{"message_id": "inputs.message_id"}},
			{ID: "save", Type: recipe.NodeCreate, Connector: &recipe.ConnectorSpec{Connector: drive.ID, Object: "file"},
				Values: map[string]string{"name": "file.filename", "parent_id": "inputs.folder_id", "mime_type": "file.mime_type", "content_base64": "file.content_base64"},
				Write:  &recipe.WriteSpec{Key: "inputs.message_id & file.filename"}},
			{ID: "check_save", Type: recipe.NodeVerify, Target: "save"},
			{ID: "result", Type: recipe.NodeOutput, Values: map[string]string{"file": "save.id", "filed": "check_save.verified"}},
		},
		Edges: []recipe.Edge{{From: "inputs", To: "file"}, {From: "file", To: "save"}, {From: "save", To: "check_save"}, {From: "check_save", To: "result"}},
	}
	recipe.Stamp(&graph, Facts(reg))

	h, _ := newHarnessFor(t, name, graph, Facts(reg))
	ids := map[string]string{}
	for _, app := range []string{gmail.ID, drive.ID} {
		c, err := store.InsertConnection(context.Background(), storage.NewConnection{
			OrgID: h.orgID, Mode: "test", ConnectorID: app, AuthKind: string(connectors.AuthOAuth2), DisplayName: app,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids[app] = c.ID
	}
	h.apps, h.conns = Connectors(reg), googleConnections{g: g, ids: ids}
	h.rebuild()

	id := h.place(name, map[string]any{"message_id": msg, "folder_id": "fold-1"}, 0)
	if err := h.drive(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if op := h.op(id); op.Status != storage.OpCompleted {
		t.Fatalf("status = %s (%s) %s", op.Status, op.ErrorCode, op.ProgressSummary)
	}
	f := g.FileNamed("NDA - Acme.pdf")
	if f == nil || !bytes.Equal(f.Content, pdf) || f.MimeType != "application/pdf" {
		t.Fatalf("Drive holds %+v, want the attachment's bytes", f)
	}
}

// TestActionRepliesWithADriveFile replies in an email's thread with a file
// from Drive attached: the file's bytes read from Drive, sent through Gmail.
func TestActionRepliesWithADriveFile(t *testing.T) {
	const name = "documents.reply_with_drive_file"
	store := testStore(t)
	g := googletest.New(t)
	opts := google.Options{APIBaseURL: g.URL, Effects: connections.StoreEffects(store)}
	reg, err := connectors.NewRegistry([]connectors.Connector{gmail.New(opts), drive.New(opts)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	msg := g.ReceiveFile("Need the signed MSA", "Can you send it over?", "note.txt", "text/plain", []byte("x"))
	pdf := []byte("%PDF-1.7 signed MSA")
	file := g.AddFileContent("fold-1", "MSA - Acme.pdf", "application/pdf", pdf)

	graph := recipe.Graph{
		Nodes: []recipe.Node{
			{ID: "inputs", Type: recipe.NodeInputs, Fields: []recipe.Field{
				{Name: "message_id", Type: recipe.TypeText, Required: true},
				{Name: "file_id", Type: recipe.TypeText, Required: true},
			}},
			{ID: "email", Type: recipe.NodeLookUp, Connector: &recipe.ConnectorSpec{Connector: gmail.ID, Object: "message"},
				Values: map[string]string{"message_id": "inputs.message_id"}},
			{ID: "doc", Type: recipe.NodeLookUp, Connector: &recipe.ConnectorSpec{Connector: drive.ID, Object: "file"},
				Values: map[string]string{"file_id": "inputs.file_id", "with_content": "true"}},
			{ID: "reply", Type: recipe.NodeCreate, Connector: &recipe.ConnectorSpec{Connector: gmail.ID, Object: "message"},
				Values: map[string]string{"to": "email.from", "thread_id": "email.thread_id", "body": "inputs.file_id", "attachments": "doc.records"},
				Write:  &recipe.WriteSpec{Key: "inputs.message_id & inputs.file_id"}},
			{ID: "check", Type: recipe.NodeVerify, Target: "reply"},
			{ID: "result", Type: recipe.NodeOutput, Values: map[string]string{"sent": "check.verified"}},
		},
		Edges: []recipe.Edge{{From: "inputs", To: "email"}, {From: "email", To: "doc"}, {From: "doc", To: "reply"}, {From: "reply", To: "check"}, {From: "check", To: "result"}},
	}
	recipe.Stamp(&graph, Facts(reg))
	h, _ := newHarnessFor(t, name, graph, Facts(reg))
	ids := map[string]string{}
	for _, app := range []string{gmail.ID, drive.ID} {
		c, err := store.InsertConnection(context.Background(), storage.NewConnection{
			OrgID: h.orgID, Mode: "test", ConnectorID: app, AuthKind: string(connectors.AuthOAuth2), DisplayName: app,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids[app] = c.ID
	}
	h.apps, h.conns = Connectors(reg), googleConnections{g: g, ids: ids}
	h.rebuild()

	id := h.place(name, map[string]any{"message_id": msg, "file_id": file}, 0)
	if err := h.drive(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if op := h.op(id); op.Status != storage.OpCompleted {
		t.Fatalf("status = %s (%s) %s", op.Status, op.ErrorCode, op.ProgressSummary)
	}
	orig := g.Message(msg)
	sent := g.ReplyTo(orig.MessageID)
	if sent == nil || sent.ThreadID != orig.ThreadID || len(sent.Attachments) != 1 || !bytes.Equal(sent.Attachments[0].Data, pdf) || sent.Attachments[0].Filename != "MSA - Acme.pdf" {
		t.Fatalf("reply = %+v", sent)
	}
}
