package excel_test

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/connectortest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/excel"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/msgraph"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/msgraph/graphtest"
)

type bearer struct{ base http.RoundTripper }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+graphtest.Token)
	return b.base.RoundTrip(r)
}

func noSleep(context.Context, time.Duration) error { return nil }

func table(extra map[string]any) map[string]any {
	p := map[string]any{"drive_id": "drive-1", "workbook_id": "book-1", "table": "Invoices"}
	for k, v := range extra {
		p[k] = v
	}
	return p
}

func TestConformance(t *testing.T) {
	g := graphtest.New(t)
	connectortest.Run(t, connectortest.Spec{
		New: func(t *testing.T, effects connectors.Effects, _ *slog.Logger) connectors.Connector {
			return excel.New(msgraph.Options{BaseURL: g.BaseURL(), Effects: effects, Sleep: noSleep})
		},
		Connection: func(*testing.T) connectors.Connection {
			return connectors.Connection{ID: "con_excel", ConnectorID: excel.ID, HTTP: &http.Client{Transport: bearer{base: g.Client().Transport}}}
		},
		Secrets:    []string{graphtest.Token},
		Dispatches: g.Effects,
		Cases: map[string]connectortest.Case{
			"row.lookup": {Request: connectors.Request{Object: "row", Operation: connectors.OpLookup, Params: table(map[string]any{"match_column": "Vendor", "match_value": "Acme"})}},
			"row.create": {Request: connectors.Request{Object: "row", Operation: connectors.OpCreate, IdempotencyKey: "k-create",
				Params: table(map[string]any{"values": map[string]any{"Invoice": "INV-3", "Vendor": "Initech", "Amount": 75.0}})}},
			"row.update": {Request: connectors.Request{Object: "row", Operation: connectors.OpUpdate, IdempotencyKey: "k-update",
				Params: table(map[string]any{"match_column": "Invoice", "match_value": "INV-2", "values": map[string]any{"Amount": 300.0}})}},
		},
		Errors: []connectortest.ErrorCase{
			{Name: "missing table", Request: connectors.Request{Object: "row", Operation: connectors.OpLookup,
				Params: map[string]any{"drive_id": "drive-1", "workbook_id": "book-1", "table": "Nope"}}, WantCode: connectors.CodeNotFound},
			{Name: "access denied", Request: connectors.Request{Object: "row", Operation: connectors.OpLookup, Params: table(nil)},
				Arrange: func(*testing.T) { g.Fail("", 403, "accessDenied", 1) }, WantCode: connectors.CodeRejected},
			{Name: "throttled", Request: connectors.Request{Object: "row", Operation: connectors.OpLookup, Params: table(nil)},
				Arrange: func(*testing.T) { g.Fail("", 429, "activityLimitReached", 4) }, WantCode: connectors.CodeUnavailable},
			{Name: "unknown column", Request: connectors.Request{Object: "row", Operation: connectors.OpCreate, IdempotencyKey: "k-bad",
				Params: table(map[string]any{"values": map[string]any{"Nope": 1.0}})}, WantCode: connectors.CodeBadInput},
			{Name: "server error on add", Request: connectors.Request{Object: "row", Operation: connectors.OpCreate, IdempotencyKey: "k-500",
				Params: table(map[string]any{"values": map[string]any{"Invoice": "INV-9"}})},
				Arrange: func(*testing.T) { g.Fail(http.MethodPost, 500, "generalException", 1) }, WantCode: connectors.CodeUnknownOutcome},
		},
		Metadata: []connectors.Scope{
			{Level: "site"},
			{Level: "drive"},
			{Level: "workbook", Selected: map[string]string{"drive": "drive-1"}},
			{Level: "table", Selected: map[string]string{"drive": "drive-1", "workbook": "book-1"}},
			{Selected: map[string]string{"drive": "drive-1", "workbook": "book-1", "table": "Invoices"}},
		},
		Triggers: map[string]connectortest.TriggerCase{
			"new_row": {Params: map[string]string{"drive_id": "drive-1", "workbook_id": "book-1", "table": "Invoices"},
				Change: func(*testing.T) { g.AddRow("book-1", "Invoices", "INV-7", "Umbrella", 12.0, "") }},
		},
	})
}

func TestCreateWithoutMarkerColumnIsStoreClaimed(t *testing.T) {
	g := graphtest.New(t)
	effects := connectortest.NewMemoryEffects()
	c := excel.New(msgraph.Options{BaseURL: g.BaseURL(), Effects: effects, Sleep: noSleep})
	conn := connectors.Connection{ID: "con_excel", HTTP: &http.Client{Transport: bearer{base: g.Client().Transport}}}
	req := connectors.Request{Object: "row", Operation: connectors.OpCreate, IdempotencyKey: "k1",
		Params: table(map[string]any{"values": map[string]any{"Invoice": "INV-5"}, "idempotency_column": "Vendor"})}
	// Naming a column as the marker is allowed; writing into it is not.
	req.Params["values"] = map[string]any{"Vendor": "x"}
	if _, err := c.Do(context.Background(), conn, req); connectors.CodeOf(err) != connectors.CodeBadInput {
		t.Fatalf("writing the marker column: %v", err)
	}
	g.Fail(http.MethodPost, 504, "", 1)
	req = connectors.Request{Object: "row", Operation: connectors.OpCreate, IdempotencyKey: "k2",
		Params: table(map[string]any{"values": map[string]any{"Invoice": "INV-6"}, "idempotency_column": "Shadway ID"})}
	if resp, err := c.Do(context.Background(), conn, req); connectors.CodeOf(err) != connectors.CodeUnknownOutcome || !resp.Indeterminate {
		t.Fatalf("gateway timeout on add: %v %+v", err, resp)
	}
	// The row did not land (the fake failed before storing); the marker probe
	// is authoritative, so the replay adds it once.
	before := g.Effects()
	resp, err := c.Do(context.Background(), conn, req)
	if err != nil || g.Effects()-before != 1 || resp.Output["row_index"] == nil {
		t.Fatalf("replay after a miss: %v %+v effects=%d", err, resp, g.Effects()-before)
	}
}
