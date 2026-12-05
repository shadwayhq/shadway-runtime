// Package excel is the Microsoft Excel connector: rows in Excel tables in
// workbooks stored in OneDrive or SharePoint, through Microsoft Graph's
// workbook API.
//
// Objects. A row in a table: look up rows by a column's value, add a row,
// update a row found by index or by a column's value. The table's columns
// are the row's fields (metadata reads them), so the object is dynamic.
//
// Scopes. Site (optional, for SharePoint) → drive → workbook → table.
//
// Idempotency. Adding a row is lookup_before_create through a marker column
// (see package tabular); without one it is store-claimed. Updating a row sets
// its cells to target values, so it is natural; the claim still guarantees a
// replay sends nothing. Verify re-reads the row and compares the written
// cells.
//
// Trigger. new_row watches one table. Graph cannot subscribe to a workbook's
// cells, so the push is a change notification on the workbook's drive, which
// nudges a poll of the table's row count; the poll is also the backstop.
package excel

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/msgraph"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/rest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/tabular"
)

// ID is the connector id.
const ID = "microsoft_excel"

// Connector is the Excel adapter.
type Connector struct {
	o msgraph.Options
	m connectors.Manifest
}

var (
	_ connectors.Connector  = (*Connector)(nil)
	_ connectors.Poller     = (*Connector)(nil)
	_ connectors.Subscriber = (*Connector)(nil)
	_ connectors.Tester     = (*Connector)(nil)
)

// New returns the adapter.
func New(o msgraph.Options) *Connector { return &Connector{o: o, m: manifest(o)} }

// Manifest implements connectors.Connector.
func (c *Connector) Manifest() connectors.Manifest { return c.m }

func manifest(o msgraph.Options) connectors.Manifest {
	scoping := []connectors.Field{
		{Key: "drive_id", Location: true, Label: "Drive", Type: connectors.TypeString, Role: connectors.RoleNone, Required: true},
		{Key: "workbook_id", Location: true, Label: "Workbook", Type: connectors.TypeString, Role: connectors.RoleNone, Required: true},
		{Key: "table", Location: true, Label: "Table", Type: connectors.TypeString, Role: connectors.RoleNone, Required: true},
	}
	return connectors.Manifest{
		ID: ID, Name: "Excel", Domain: msgraph.Domain, Family: msgraph.Family, Status: connectors.StatusAvailable,
		Description: "Look up, add and update rows in Excel tables stored in OneDrive or SharePoint.",
		Auth: msgraph.Auth(o, []connectors.OAuthScope{
			{Name: "Files.ReadWrite.All", Purpose: "Read and edit the Excel workbooks you choose."},
			{Name: "Sites.Read.All", Purpose: "Find workbooks in your organization's SharePoint sites."},
		}, true, "excel"),
		Scopes: []connectors.ScopeLevel{
			{Key: "site", Label: "SharePoint site", Optional: true, Description: "Leave empty for your own OneDrive."},
			{Key: "drive", Label: "Drive", Parent: "site"},
			{Key: "workbook", Label: "Workbook", Parent: "drive"},
			{Key: "table", Label: "Table", Parent: "workbook", Description: "Rows live in Excel tables (Insert → Table)."},
		},
		Metadata: connectors.MetadataSource{Kind: connectors.MetadataEndpoint, CustomFields: true,
			Description: "Sites, drives, workbooks and tables are listed live; a table's columns become the row's fields."},
		Objects: []connectors.Object{{
			Name: "row", Label: "Table row", Dynamic: true,
			Description: "A row in an Excel table. Values are given by column name.",
			Operations:  []string{connectors.OpLookup, connectors.OpCreate, connectors.OpUpdate},
			Fields: append(scoping,
				connectors.Field{Key: "values", Label: "Values", Type: connectors.TypeObject, Role: connectors.RoleRecord, Operations: []string{connectors.OpCreate, connectors.OpUpdate}, Description: "Cell values by column name."},
				connectors.Field{Key: "match_column", Location: true, Label: "Match column", Type: connectors.TypeString, Role: connectors.RoleNone, Operations: []string{connectors.OpLookup, connectors.OpUpdate}},
				connectors.Field{Key: "match_value", Label: "Match value", Type: connectors.TypeString, Role: connectors.RoleRecord, Operations: []string{connectors.OpLookup, connectors.OpUpdate}},
				connectors.Field{Key: "row_index", Location: true, Label: "Row index", Type: connectors.TypeInteger, Role: connectors.RoleNone, Operations: []string{connectors.OpUpdate}},
				connectors.Field{Key: "idempotency_column", Location: true, Label: "Marker column", Type: connectors.TypeString, Role: connectors.RoleNone, Operations: []string{connectors.OpCreate}, Description: `Column that stores the row's replay marker; "Shadway ID" is used when the table has it.`},
			),
			Idempotency: connectors.Idempotency{
				Strategy: connectors.IdempotencyLookupBeforeCreate, Marker: "the table's marker column",
				Notes: "A new row carries a marker derived from the idempotency key in the marker column, and a replay finds it before adding again. " +
					"A table with no marker column falls back to a store claim: an interrupted add is reported unknown_outcome for the Verify node. Updates set target values and are natural.",
			},
			Effects: map[string]connectors.EffectType{connectors.OpCreate: connectors.EffectCreate, connectors.OpUpdate: connectors.EffectModify},
			Verify: map[string]connectors.VerifyTemplate{
				connectors.OpCreate: {Operation: connectors.OpLookup, By: "row_index", Compare: []string{"values"}, Notes: "Re-reads the row (by marker when present) and compares the written cells."},
				connectors.OpUpdate: {Operation: connectors.OpLookup, By: "row_index", Compare: []string{"values"}, Notes: "Re-reads the row and compares the written cells."},
			},
		}},
		Triggers: []connectors.Trigger{{
			Key: "new_row", Label: "New row in a table", Object: "row", Kind: connectors.TriggerWebhook,
			Description: "Fires once for each row added to the table. Params: drive_id, workbook_id, table.",
			Webhook: &connectors.WebhookSpec{
				Subscribe:    "Graph change notification on the workbook's drive root (changeType updated); it nudges the row poll.",
				Verification: "Validation token handshake at subscribe; clientState on every notification.",
				// driveItem subscriptions last up to 42,300 minutes (about 29 days).
				MaxLifetimeMinutes: 41760, RenewBeforeMinutes: 2880,
			},
			Poll: connectors.PollSpec{Cursor: "table row count", PageSize: 500, IntervalSeconds: 900},
		}},
		Limits: msgraph.Limits(),
		Errors: msgraph.ErrorRules(),
		Tools: []connectors.Tool{
			{Name: "excel.find_rows", Object: "row", Operation: connectors.OpLookup, Description: "Find rows in a table."},
			{Name: "excel.add_row", Object: "row", Operation: connectors.OpCreate, Description: "Add a row to a table."},
			{Name: "excel.update_row", Object: "row", Operation: connectors.OpUpdate, Description: "Change a row in a table."},
		},
		Templates: []connectors.Template{
			{ID: "log_invoice_row", Name: "Log an invoice in a tracker", Kind: connectors.TemplateAction,
				Description: "Adds a row with the invoice number, vendor and amount to an Excel table.",
				Graph:       json.RawMessage(`{"version":1,"nodes":[{"id":"add_row","type":"connector","connector":"microsoft_excel","object":"row","operation":"create","params":{"values":{"Invoice":"{{input.invoice_number}}","Vendor":"{{input.vendor}}","Amount":"{{input.amount}}"}}},{"id":"verify","type":"verify","of":"add_row"}],"edges":[{"from":"add_row","to":"verify"}]}`)},
			{ID: "po_email_to_tracker", Name: "Track purchase orders from email", Kind: connectors.TemplateAutomation,
				Description: "When a purchase order arrives in Outlook, file the attachment in SharePoint and add a row to the tracker.",
				Graph:       json.RawMessage(`{"version":1,"trigger":{"connector":"microsoft_outlook","trigger":"new_message"},"nodes":[{"id":"file","type":"connector","connector":"microsoft_sharepoint","object":"file","operation":"create"},{"id":"row","type":"connector","connector":"microsoft_excel","object":"row","operation":"create"},{"id":"verify","type":"verify","of":"row"}],"edges":[{"from":"file","to":"row"},{"from":"row","to":"verify"}]}`)},
		},
		Notes: "Excel tables only: loose cell ranges are not rows. Graph's workbook API works on OneDrive for Business and SharePoint; " +
			"personal OneDrive workbooks work with limits. Concurrent edits by people are fine; a sort or row insert above a row changes its index, " +
			"which is why the marker column is preferred for Verify.",
	}
}

type ref struct{ drive, workbook, table string }

func refOf(params map[string]any) (ref, error) {
	var r ref
	var err error
	if r.drive, err = connectors.Need(params, "drive_id", "The drive"); err != nil {
		return ref{}, err
	}
	if r.workbook, err = connectors.Need(params, "workbook_id", "The workbook"); err != nil {
		return ref{}, err
	}
	if r.table, err = connectors.Need(params, "table", "The table"); err != nil {
		return ref{}, err
	}
	return r, nil
}

func (r ref) base() string {
	return "/drives/" + msgraph.Seg(r.drive) + "/items/" + msgraph.Seg(r.workbook) + "/workbook/tables/" + msgraph.Seg(r.table)
}

func (c *Connector) client(conn connectors.Connection) *rest.Client { return msgraph.Client(c.o, conn) }

func (c *Connector) columns(ctx context.Context, cl *rest.Client, r ref) ([]string, error) {
	var out struct {
		Value []struct {
			Name string `json:"name"`
		} `json:"value"`
	}
	if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: r.base() + "/columns"}, &out); err != nil {
		return nil, err
	}
	cols := make([]string, 0, len(out.Value))
	for _, col := range out.Value {
		cols = append(cols, col.Name)
	}
	return cols, nil
}

type rowWire struct {
	Index  int     `json:"index"`
	Values [][]any `json:"values"`
}

func (w rowWire) cells() []any {
	if len(w.Values) == 0 {
		return nil
	}
	return w.Values[0]
}

const rowPage = 500

func (c *Connector) rows(ctx context.Context, cl *rest.Client, r ref) ([][]any, bool, error) {
	rows, truncated, err := rest.Collect(ctx, tabular.MaxRows, func(ctx context.Context, next string) (rest.Page[[]any], error) {
		skip, _ := strconv.Atoi(next)
		var out struct {
			Value []rowWire `json:"value"`
		}
		q := url.Values{"$top": {strconv.Itoa(rowPage)}, "$skip": {strconv.Itoa(skip)}}
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: r.base() + "/rows", Query: q}, &out); err != nil {
			return rest.Page[[]any]{}, err
		}
		page := rest.Page[[]any]{}
		for _, row := range out.Value {
			page.Items = append(page.Items, row.cells())
		}
		if len(out.Value) == rowPage {
			page.Next = strconv.Itoa(skip + rowPage)
		}
		return page, nil
	})
	return rows, truncated, err
}

func (c *Connector) row(ctx context.Context, cl *rest.Client, r ref, index int) ([]any, error) {
	var out rowWire
	if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: r.base() + fmt.Sprintf("/rows/itemAt(index=%d)", index)}, &out); err != nil {
		return nil, err
	}
	return out.cells(), nil
}

// Metadata implements connectors.Connector.
func (c *Connector) Metadata(ctx context.Context, conn connectors.Connection, scope connectors.Scope) (connectors.Catalog, error) {
	return msgraph.Browse(ctx, c.client(conn), scope, "workbook", ".xlsx", func(ctx context.Context, cl *rest.Client, sel map[string]string) (connectors.Catalog, error) {
		switch {
		case scope.Level == "table":
			var out struct {
				Value []struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"value"`
			}
			path := "/drives/" + msgraph.Seg(sel["drive"]) + "/items/" + msgraph.Seg(sel["workbook"]) + "/workbook/tables"
			if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: path}, &out); err != nil {
				return connectors.Catalog{}, err
			}
			cat := connectors.Catalog{Level: "table"}
			for _, t := range out.Value {
				cat.Options = append(cat.Options, connectors.Option{ID: t.Name, Label: t.Name, Detail: t.ID})
			}
			return cat, nil
		case scope.Level == "":
			cols, err := c.columns(ctx, cl, ref{drive: sel["drive"], workbook: sel["workbook"], table: sel["table"]})
			if err != nil {
				return connectors.Catalog{}, err
			}
			return connectors.Catalog{Objects: []connectors.ObjectMeta{{Name: "row", Label: sel["table"] + " row", Fields: tabular.Fields(cols)}}}, nil
		}
		return connectors.Catalog{}, connectors.Errorf(connectors.CodeBadInput, "Unknown scope level %q.", scope.Level)
	})
}

// Do implements connectors.Connector.
func (c *Connector) Do(ctx context.Context, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	if req.Object != "row" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Excel has no object %q.", req.Object)
	}
	r, err := refOf(req.Params)
	if err != nil {
		return connectors.Response{}, err
	}
	cl := c.client(conn)
	switch req.Operation {
	case connectors.OpLookup:
		return c.lookup(ctx, cl, r, req.Params)
	case connectors.OpCreate:
		return c.create(ctx, cl, conn, r, req)
	case connectors.OpUpdate:
		return c.update(ctx, cl, conn, r, req)
	}
	return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Excel rows cannot %s.", req.Operation)
}

func (c *Connector) lookup(ctx context.Context, cl *rest.Client, r ref, params map[string]any) (connectors.Response, error) {
	cols, err := c.columns(ctx, cl, r)
	if err != nil {
		return connectors.Response{}, err
	}
	rows, truncated, err := c.rows(ctx, cl, r)
	if err != nil {
		return connectors.Response{}, err
	}
	indexes := make([]int, 0, len(rows))
	if col := connectors.Str(params, "match_column"); col != "" {
		if indexes, err = tabular.Match(cols, rows, col, connectors.Str(params, "match_value")); err != nil {
			return connectors.Response{}, err
		}
	} else {
		for i := range rows {
			indexes = append(indexes, i)
		}
	}
	limit, ok, err := connectors.Int(params, "limit")
	if err != nil {
		return connectors.Response{}, err
	}
	if !ok || limit == 0 || limit > 500 {
		limit = 500
	}
	out := make([]any, 0, min(limit, len(indexes)))
	for _, i := range indexes[:min(limit, len(indexes))] {
		out = append(out, map[string]any{"row_index": i, "values": tabular.RowMap(cols, rows[i])})
	}
	return connectors.Response{Output: map[string]any{"rows": out, "count": len(indexes), "truncated": truncated || len(indexes) > limit}}, nil
}

func (c *Connector) create(ctx context.Context, cl *rest.Client, conn connectors.Connection, r ref, req connectors.Request) (connectors.Response, error) {
	values, err := tabular.Values(req.Params)
	if err != nil {
		return connectors.Response{}, err
	}
	if req.IdempotencyKey == "" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "An idempotency key is required for a change.")
	}
	cols, err := c.columns(ctx, cl, r)
	if err != nil {
		return connectors.Response{}, err
	}
	markerCol, err := tabular.MarkerColumn(cols, connectors.Str(req.Params, "idempotency_column"))
	if err != nil {
		return connectors.Response{}, err
	}
	marker := connectors.Marker(conn, req.IdempotencyKey)
	row, err := tabular.Build(cols, values, markerCol, marker)
	if err != nil {
		return connectors.Response{}, err
	}
	var probe connectors.Probe
	if markerCol >= 0 {
		probe = func(ctx context.Context) (map[string]any, bool, error) {
			rows, truncated, err := c.rows(ctx, cl, r)
			if err != nil {
				return nil, false, err
			}
			for i, existing := range rows {
				if markerCol < len(existing) && tabular.Equal(existing[markerCol], marker) {
					return map[string]any{"row_index": i, "values": tabular.RowMap(cols, existing)}, true, nil
				}
			}
			if truncated {
				return nil, false, connectors.Errorf(connectors.CodeUnknownOutcome, "The table is too large to search for the earlier row.")
			}
			return nil, false, nil
		}
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		var out rowWire
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: r.base() + "/rows", JSON: map[string]any{"values": [][]any{row}}}, &out); err != nil {
			return nil, err
		}
		return map[string]any{"row_index": out.Index, "values": tabular.RowMap(cols, row)}, nil
	})
}

func (c *Connector) locate(ctx context.Context, cl *rest.Client, r ref, cols []string, params map[string]any) (int, error) {
	if i, ok, err := connectors.Int(params, "row_index"); err != nil || ok {
		return i, err
	}
	col := connectors.Str(params, "match_column")
	if col == "" {
		return 0, connectors.Errorf(connectors.CodeBadInput, "Say which row to update: a row index, or a match column and value.")
	}
	rows, _, err := c.rows(ctx, cl, r)
	if err != nil {
		return 0, err
	}
	matches, err := tabular.Match(cols, rows, col, connectors.Str(params, "match_value"))
	if err != nil {
		return 0, err
	}
	switch len(matches) {
	case 0:
		return 0, connectors.Errorf(connectors.CodeNotFound, "No row has %q equal to the match value.", col)
	case 1:
		return matches[0], nil
	}
	return 0, connectors.Errorf(connectors.CodeBadInput, "%d rows match; the match must pick exactly one row.", len(matches))
}

func (c *Connector) update(ctx context.Context, cl *rest.Client, conn connectors.Connection, r ref, req connectors.Request) (connectors.Response, error) {
	values, err := tabular.Values(req.Params)
	if err != nil {
		return connectors.Response{}, err
	}
	if req.IdempotencyKey == "" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "An idempotency key is required for a change.")
	}
	cols, err := c.columns(ctx, cl, r)
	if err != nil {
		return connectors.Response{}, err
	}
	index, err := c.locate(ctx, cl, r, cols, req.Params)
	if err != nil {
		return connectors.Response{}, err
	}
	current, err := c.row(ctx, cl, r, index)
	if err != nil {
		return connectors.Response{}, err
	}
	merged, err := tabular.Merge(cols, current, values)
	if err != nil {
		return connectors.Response{}, err
	}
	probe := func(ctx context.Context) (map[string]any, bool, error) {
		now, err := c.row(ctx, cl, r, index)
		if err != nil {
			return nil, false, err
		}
		if len(tabular.Mismatches(cols, now, values)) == 0 {
			return map[string]any{"row_index": index, "values": tabular.RowMap(cols, now)}, true, nil
		}
		return nil, false, nil
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		path := r.base() + fmt.Sprintf("/rows/itemAt(index=%d)", index)
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPatch, Path: path, JSON: map[string]any{"values": [][]any{merged}}}, nil); err != nil {
			return nil, err
		}
		return map[string]any{"row_index": index, "values": tabular.RowMap(cols, merged)}, nil
	})
}

// Verify implements connectors.Connector.
func (c *Connector) Verify(ctx context.Context, conn connectors.Connection, req connectors.Request, prior connectors.Response) (connectors.Observation, error) {
	r, err := refOf(req.Params)
	if err != nil {
		return connectors.Observation{}, err
	}
	values, err := tabular.Values(req.Params)
	if err != nil {
		return connectors.Observation{}, err
	}
	cl := c.client(conn)
	cols, err := c.columns(ctx, cl, r)
	if err != nil {
		return connectors.Observation{}, err
	}
	index, ok, err := connectors.Int(prior.Output, "row_index")
	if err != nil || !ok {
		return connectors.Observation{}, connectors.Errorf(connectors.CodeBadInput, "The earlier result has no row index to verify.")
	}
	row, err := c.row(ctx, cl, r, index)
	if connectors.CodeOf(err) == connectors.CodeNotFound {
		return connectors.Observation{}, nil
	}
	if err != nil {
		return connectors.Observation{}, err
	}
	if req.Operation == connectors.OpCreate {
		if markerCol, _ := tabular.MarkerColumn(cols, connectors.Str(req.Params, "idempotency_column")); markerCol >= 0 {
			marker := connectors.Marker(conn, req.IdempotencyKey)
			if markerCol >= len(row) || !tabular.Equal(row[markerCol], marker) {
				// The row moved (a sort or an insert above it): find it by marker.
				rows, _, err := c.rows(ctx, cl, r)
				if err != nil {
					return connectors.Observation{}, err
				}
				row = nil
				for _, candidate := range rows {
					if markerCol < len(candidate) && tabular.Equal(candidate[markerCol], marker) {
						row = candidate
						break
					}
				}
				if row == nil {
					return connectors.Observation{}, nil
				}
			}
		}
	}
	mismatches := tabular.Mismatches(cols, row, values)
	return connectors.Observation{Found: true, Matches: len(mismatches) == 0, Mismatches: mismatches,
		Output: map[string]any{"row_index": index, "values": tabular.RowMap(cols, row)}}, nil
}

// Poll implements connectors.Poller for new_row. The cursor is the table's
// row count; each row past it fires once, keyed by its position and content.
func (c *Connector) Poll(ctx context.Context, conn connectors.Connection, w connectors.Watch, cursor string) (connectors.PollResult, error) {
	r, err := refOf(stringParams(w.Params))
	if err != nil {
		return connectors.PollResult{}, err
	}
	cl := c.client(conn)
	cols, err := c.columns(ctx, cl, r)
	if err != nil {
		return connectors.PollResult{}, err
	}
	rows, _, err := c.rows(ctx, cl, r)
	if err != nil {
		return connectors.PollResult{}, err
	}
	next := strconv.Itoa(len(rows))
	if cursor == "" {
		return connectors.PollResult{Cursor: next}, nil
	}
	seen, err := strconv.Atoi(cursor)
	if err != nil || seen > len(rows) {
		// Rows were deleted: re-baseline rather than fire for shifted rows.
		return connectors.PollResult{Cursor: next}, nil
	}
	res := connectors.PollResult{Cursor: next}
	for i := seen; i < len(rows); i++ {
		values := tabular.RowMap(cols, rows[i])
		res.Events = append(res.Events, connectors.TriggerEvent{
			Trigger: w.Trigger, ItemID: strconv.Itoa(i), Key: rowKey(i, rows[i]),
			Data: map[string]any{"row_index": i, "values": values},
		})
	}
	return res, nil
}

func rowKey(i int, row []any) string {
	raw, _ := json.Marshal(row)
	return "row:" + strconv.Itoa(i) + ":" + connectors.Digest(string(raw))
}

// Subscribe implements connectors.Subscriber on the workbook's drive root.
func (c *Connector) Subscribe(ctx context.Context, conn connectors.Connection, w connectors.Watch, target connectors.WebhookTarget) (connectors.Subscription, error) {
	drive := w.Params["drive_id"]
	if drive == "" {
		return connectors.Subscription{}, connectors.Errorf(connectors.CodeBadInput, "The drive is required.")
	}
	return msgraph.Subscribe(ctx, c.client(conn), w.Trigger, "/drives/"+msgraph.Seg(drive)+"/root", "updated", target)
}

// Renew implements connectors.Subscriber.
func (c *Connector) Renew(ctx context.Context, conn connectors.Connection, sub connectors.Subscription, until time.Time) (connectors.Subscription, error) {
	return msgraph.Renew(ctx, c.client(conn), sub, until)
}

// Unsubscribe implements connectors.Subscriber.
func (c *Connector) Unsubscribe(ctx context.Context, conn connectors.Connection, sub connectors.Subscription) error {
	return msgraph.Unsubscribe(ctx, c.client(conn), sub)
}

// Accept implements connectors.Subscriber.
func (c *Connector) Accept(sub connectors.Subscription, secret string, d connectors.Delivery) (connectors.Acceptance, error) {
	return msgraph.Accept(sub, secret, d)
}

// Test implements connectors.Tester.
func (c *Connector) Test(ctx context.Context, conn connectors.Connection) (connectors.TestResult, error) {
	return msgraph.Test(ctx, c.client(conn), "/me/drive", "Can't open your OneDrive. Grant Files.ReadWrite.All.")
}

func stringParams(p map[string]string) map[string]any {
	out := make(map[string]any, len(p))
	for k, v := range p {
		out[k] = strings.TrimSpace(v)
	}
	return out
}
