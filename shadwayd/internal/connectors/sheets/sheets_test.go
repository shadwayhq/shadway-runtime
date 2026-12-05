package sheets_test

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/connectortest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google/googletest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/sheets"
)

type bearer struct{ base http.RoundTripper }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+googletest.Token)
	return b.base.RoundTrip(r)
}

func noSleep(context.Context, time.Duration) error { return nil }

func sheet(extra map[string]any) map[string]any {
	p := map[string]any{"spreadsheet_id": "ss-1", "sheet": "Invoices"}
	for k, v := range extra {
		p[k] = v
	}
	return p
}

func TestConformance(t *testing.T) {
	g := googletest.New(t)
	connectortest.Run(t, connectortest.Spec{
		New: func(t *testing.T, effects connectors.Effects, _ *slog.Logger) connectors.Connector {
			return sheets.New(google.Options{APIBaseURL: g.URL, Effects: effects, Sleep: noSleep})
		},
		Connection: func(*testing.T) connectors.Connection {
			return connectors.Connection{ID: "con_gs", ConnectorID: sheets.ID, HTTP: &http.Client{Transport: bearer{base: g.Client().Transport}}}
		},
		Secrets:    []string{googletest.Token},
		Dispatches: g.Effects,
		Cases: map[string]connectortest.Case{
			"row.lookup": {Request: connectors.Request{Object: "row", Operation: connectors.OpLookup, Params: sheet(map[string]any{"match_column": "Amount", "match_value": "250.5"})}},
			"row.create": {Request: connectors.Request{Object: "row", Operation: connectors.OpCreate, IdempotencyKey: "k-append",
				Params: sheet(map[string]any{"values": map[string]any{"Invoice": "INV-3", "Vendor": "Initech", "Amount": 75.0}})}},
			"row.update": {Request: connectors.Request{Object: "row", Operation: connectors.OpUpdate, IdempotencyKey: "k-update",
				Params: sheet(map[string]any{"match_column": "Invoice", "match_value": "INV-1", "values": map[string]any{"Vendor": "Acme Corp"}})}},
		},
		Errors: []connectortest.ErrorCase{
			{Name: "missing spreadsheet", Request: connectors.Request{Object: "row", Operation: connectors.OpLookup,
				Params: map[string]any{"spreadsheet_id": "nope", "sheet": "Invoices"}}, WantCode: connectors.CodeBadInput},
			{Name: "not found", Request: connectors.Request{Object: "row", Operation: connectors.OpUpdate, IdempotencyKey: "k-nf",
				Params: sheet(map[string]any{"match_column": "Invoice", "match_value": "INV-404", "values": map[string]any{"Vendor": "x"}})}, WantCode: connectors.CodeNotFound},
			{Name: "no access", Request: connectors.Request{Object: "row", Operation: connectors.OpLookup, Params: sheet(nil)},
				Arrange: func(*testing.T) { g.Fail("", 403, "appNotAuthorizedToFile", 1) }, WantCode: connectors.CodeRejected},
			{Name: "rate limited", Request: connectors.Request{Object: "row", Operation: connectors.OpLookup, Params: sheet(nil)},
				Arrange: func(*testing.T) { g.Fail("", 429, "RESOURCE_EXHAUSTED", 4) }, WantCode: connectors.CodeUnavailable},
			{Name: "append lost", Request: connectors.Request{Object: "row", Operation: connectors.OpCreate, IdempotencyKey: "k-lost",
				Params: sheet(map[string]any{"values": map[string]any{"Invoice": "INV-9"}})},
				Arrange: func(*testing.T) { g.Fail(http.MethodPost, 500, "backendError", 1) }, WantCode: connectors.CodeUnknownOutcome},
		},
		Metadata: []connectors.Scope{
			{Level: "spreadsheet"},
			{Level: "sheet", Selected: map[string]string{"spreadsheet": "ss-1"}},
			{Selected: map[string]string{"spreadsheet": "ss-1", "sheet": "Invoices"}},
		},
		Triggers: map[string]connectortest.TriggerCase{
			"new_row": {Params: map[string]string{"spreadsheet_id": "ss-1", "sheet": "Invoices"},
				Change: func(*testing.T) { g.AddRow("ss-1", "Invoices", "INV-8", "Hooli", 9.0, "") }},
		},
	})
}

func TestPollSkipsUnchangedFile(t *testing.T) {
	g := googletest.New(t)
	c := sheets.New(google.Options{APIBaseURL: g.URL, Sleep: noSleep})
	conn := connectors.Connection{ID: "c", HTTP: &http.Client{Transport: bearer{base: g.Client().Transport}}}
	w := connectors.Watch{Trigger: "new_row", Params: map[string]string{"spreadsheet_id": "ss-1", "sheet": "Invoices"}}
	base, err := c.Poll(context.Background(), conn, w, "")
	if err != nil {
		t.Fatal(err)
	}
	again, err := c.Poll(context.Background(), conn, w, base.Cursor)
	if err != nil || again.Cursor != base.Cursor || len(again.Events) != 0 {
		t.Fatalf("unchanged = %+v %v", again, err)
	}
}
