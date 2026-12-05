// Package sheets is the Google Sheets connector: rows in a sheet whose first
// row holds the column names.
//
// Objects. A row: look up rows by a column's value, append a row, update a
// row found by index or by a column's value. The header row's names are the
// row's fields, so the object is dynamic.
//
// Scopes. Spreadsheet → sheet. With the drive.file scope the spreadsheet
// picker lists the spreadsheets this app created or the person opened with
// it (the Google Picker); a spreadsheet can also be given by its id.
//
// Idempotency. Appending is lookup_before_create through a marker column
// (see package tabular), else store-claimed. Updating is natural. Verify
// re-reads the row.
//
// Trigger. Sheets has no push notifications, so new_row polls. The cursor is
// the data row count plus the file's Drive version: an unchanged version skips
// reading the sheet.
package sheets

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/rest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/tabular"
)

// ID is the connector id.
const ID = "google_sheets"

// rps keeps a connection inside Sheets' 60 requests per minute per user.
const rps = 1

// Connector is the Sheets adapter.
type Connector struct {
	o google.Options
	m connectors.Manifest
}

var (
	_ connectors.Connector = (*Connector)(nil)
	_ connectors.Poller    = (*Connector)(nil)
	_ connectors.Tester    = (*Connector)(nil)
)

// New returns the adapter.
func New(o google.Options) *Connector { return &Connector{o: o, m: manifest()} }

// Manifest implements connectors.Connector.
func (c *Connector) Manifest() connectors.Manifest { return c.m }

func manifest() connectors.Manifest {
	lookup, create, update := connectors.OpLookup, connectors.OpCreate, connectors.OpUpdate
	return connectors.Manifest{
		ID: ID, Name: "Google Sheets", Domain: google.Domain, Family: google.Family, Status: connectors.StatusAvailable,
		Description: "Look up, append and update rows in Google Sheets, using the header row as column names.",
		Auth: google.Auth([]connectors.OAuthScope{
			{Name: "https://www.googleapis.com/auth/spreadsheets", Purpose: "Read and edit the spreadsheets you choose.", Sensitivity: "sensitive"},
			{Name: "https://www.googleapis.com/auth/drive.file", Purpose: "List spreadsheets you open with Shadway."},
		}, "googlesheets"),
		Scopes: []connectors.ScopeLevel{
			{Key: "spreadsheet", Label: "Spreadsheet"},
			{Key: "sheet", Label: "Sheet", Parent: "spreadsheet", Description: "The first row names the columns."},
		},
		Metadata: connectors.MetadataSource{Kind: connectors.MetadataEndpoint, CustomFields: true,
			Description: "Spreadsheets and sheets are listed live; the header row becomes the row's fields."},
		Objects: []connectors.Object{{
			Name: "row", Label: "Sheet row", Dynamic: true, Operations: []string{lookup, create, update},
			Fields: []connectors.Field{
				{Key: "spreadsheet_id", Location: true, Label: "Spreadsheet", Type: connectors.TypeString, Role: connectors.RoleNone, Required: true},
				{Key: "sheet", Location: true, Label: "Sheet", Type: connectors.TypeString, Role: connectors.RoleNone, Required: true},
				{Key: "values", Label: "Values", Type: connectors.TypeObject, Role: connectors.RoleRecord, Operations: []string{create, update}},
				{Key: "match_column", Location: true, Label: "Match column", Type: connectors.TypeString, Role: connectors.RoleNone, Operations: []string{lookup, update}},
				{Key: "match_value", Label: "Match value", Type: connectors.TypeString, Role: connectors.RoleRecord, Operations: []string{lookup, update}},
				{Key: "row_index", Location: true, Label: "Row index", Type: connectors.TypeInteger, Role: connectors.RoleNone, Operations: []string{update}},
				{Key: "idempotency_column", Location: true, Label: "Marker column", Type: connectors.TypeString, Role: connectors.RoleNone, Operations: []string{create}},
			},
			Idempotency: connectors.Idempotency{Strategy: connectors.IdempotencyLookupBeforeCreate, Marker: "the sheet's marker column",
				Notes: "An appended row carries a marker derived from the idempotency key in the marker column; a replay finds it before appending again. " +
					"A sheet with no marker column falls back to a store claim (an interrupted append is unknown_outcome). Updates are natural."},
			Effects: map[string]connectors.EffectType{connectors.OpCreate: connectors.EffectCreate, connectors.OpUpdate: connectors.EffectModify},
			Verify: map[string]connectors.VerifyTemplate{
				create: {Operation: lookup, By: "row_index", Compare: []string{"values"}},
				update: {Operation: lookup, By: "row_index", Compare: []string{"values"}},
			},
		}},
		Triggers: []connectors.Trigger{{
			Key: "new_row", Label: "New row in a sheet", Object: "row", Kind: connectors.TriggerPoll,
			Description: "Fires once for each row appended below the last one. Params: spreadsheet_id, sheet.",
			Poll:        connectors.PollSpec{Cursor: "data row count and the file's Drive version", PageSize: tabular.MaxRows, IntervalSeconds: 300},
		}},
		Limits: google.Limits(rps),
		Errors: google.ErrorRules(),
		Tools: []connectors.Tool{
			{Name: "sheets.find_rows", Object: "row", Operation: connectors.OpLookup, Description: "Find rows in a sheet."},
			{Name: "sheets.add_row", Object: "row", Operation: connectors.OpCreate, Description: "Add a row to a sheet."},
			{Name: "sheets.update_row", Object: "row", Operation: connectors.OpUpdate, Description: "Change a row in a sheet."},
		},
		Templates: []connectors.Template{
			{ID: "append_invoice_row", Name: "Log an invoice in a sheet", Kind: connectors.TemplateAction,
				Description: "Appends a row with the invoice number, vendor and amount.",
				Graph:       json.RawMessage(`{"version":1,"nodes":[{"id":"append","type":"connector","connector":"google_sheets","object":"row","operation":"create","params":{"values":{"Invoice":"{{input.invoice_number}}","Vendor":"{{input.vendor}}","Amount":"{{input.amount}}"}}},{"id":"verify","type":"verify","of":"append"}],"edges":[{"from":"append","to":"verify"}]}`)},
			{ID: "gmail_to_sheet", Name: "Track invoices from Gmail", Kind: connectors.TemplateAutomation,
				Description: "When an invoice email arrives in Gmail, save the attachment to Drive and log it in a sheet.",
				Graph:       json.RawMessage(`{"version":1,"trigger":{"connector":"google_gmail","trigger":"new_message"},"nodes":[{"id":"save","type":"connector","connector":"google_drive","object":"file","operation":"create"},{"id":"row","type":"connector","connector":"google_sheets","object":"row","operation":"create"}],"edges":[{"from":"save","to":"row"}]}`)},
		},
		Notes: "The spreadsheets scope is sensitive and needs Google app verification. Values are written with USER_ENTERED, so text that looks like a number or date is parsed as one.",
	}
}

func (c *Connector) sheetsClient(conn connectors.Connection) *rest.Client {
	return google.Client(c.o, conn, google.SheetsHost, rps)
}

func (c *Connector) driveClient(conn connectors.Connection) *rest.Client {
	return google.Client(c.o, conn, google.DriveHost, rps)
}

type ref struct{ spreadsheet, sheet string }

func refOf(params map[string]any) (ref, error) {
	var r ref
	var err error
	if r.spreadsheet, err = connectors.Need(params, "spreadsheet_id", "The spreadsheet"); err != nil {
		return ref{}, err
	}
	if r.sheet, err = connectors.Need(params, "sheet", "The sheet"); err != nil {
		return ref{}, err
	}
	return r, nil
}

func quoteSheet(name string) string { return "'" + strings.ReplaceAll(name, "'", "''") + "'" }

func colLetter(n int) string {
	out := ""
	for n > 0 {
		n--
		out = string(rune('A'+n%26)) + out
		n /= 26
	}
	return out
}

func (r ref) values(a1 string) string {
	rng := quoteSheet(r.sheet)
	if a1 != "" {
		rng += "!" + a1
	}
	return "/v4/spreadsheets/" + google.Seg(r.spreadsheet) + "/values/" + google.Seg(rng)
}

// read returns the header and the data rows.
func (c *Connector) read(ctx context.Context, cl *rest.Client, r ref) ([]string, [][]any, bool, error) {
	var out struct {
		Values [][]any `json:"values"`
	}
	q := url.Values{"valueRenderOption": {"UNFORMATTED_VALUE"}, "majorDimension": {"ROWS"}}
	if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: r.values(""), Query: q}, &out); err != nil {
		return nil, nil, false, err
	}
	if len(out.Values) == 0 {
		return nil, nil, false, connectors.Errorf(connectors.CodeBadInput, "The sheet has no header row naming its columns.")
	}
	header := make([]string, 0, len(out.Values[0]))
	for _, h := range out.Values[0] {
		header = append(header, strings.TrimSpace(tabularText(h)))
	}
	rows := out.Values[1:]
	truncated := len(rows) > tabular.MaxRows
	if truncated {
		rows = rows[:tabular.MaxRows]
	}
	return header, rows, truncated, nil
}

func tabularText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	raw, _ := json.Marshal(v)
	return strings.Trim(string(raw), `"`)
}

// Metadata implements connectors.Connector.
func (c *Connector) Metadata(ctx context.Context, conn connectors.Connection, scope connectors.Scope) (connectors.Catalog, error) {
	switch scope.Level {
	case "spreadsheet":
		q := "mimeType = 'application/vnd.google-apps.spreadsheet' and trashed = false"
		if scope.Query != "" {
			q += " and name contains '" + google.QuoteQuery(scope.Query) + "'"
		}
		var out struct {
			Files []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
				Link string `json:"webViewLink"`
			} `json:"files"`
		}
		params := url.Values{"q": {q}, "pageSize": {"100"}, "fields": {"files(id,name,webViewLink)"}}
		if _, err := c.driveClient(conn).Do(ctx, rest.Call{Method: http.MethodGet, Path: "/drive/v3/files", Query: params}, &out); err != nil {
			return connectors.Catalog{}, err
		}
		cat := connectors.Catalog{Level: "spreadsheet"}
		for _, f := range out.Files {
			cat.Options = append(cat.Options, connectors.Option{ID: f.ID, Label: f.Name, Detail: f.Link})
		}
		return cat, nil
	case "sheet":
		id := scope.Selected["spreadsheet"]
		if id == "" {
			return connectors.Catalog{}, connectors.Errorf(connectors.CodeBadInput, "Pick a spreadsheet first.")
		}
		var out struct {
			Sheets []struct {
				Properties struct {
					Title string `json:"title"`
				} `json:"properties"`
			} `json:"sheets"`
		}
		q := url.Values{"fields": {"sheets.properties"}}
		if _, err := c.sheetsClient(conn).Do(ctx, rest.Call{Method: http.MethodGet, Path: "/v4/spreadsheets/" + google.Seg(id), Query: q}, &out); err != nil {
			return connectors.Catalog{}, err
		}
		cat := connectors.Catalog{Level: "sheet"}
		for _, s := range out.Sheets {
			cat.Options = append(cat.Options, connectors.Option{ID: s.Properties.Title, Label: s.Properties.Title})
		}
		return cat, nil
	case "":
		r := ref{spreadsheet: scope.Selected["spreadsheet"], sheet: scope.Selected["sheet"]}
		if r.spreadsheet == "" || r.sheet == "" {
			return connectors.Catalog{}, connectors.Errorf(connectors.CodeBadInput, "Pick a spreadsheet and a sheet first.")
		}
		var out struct {
			Values [][]any `json:"values"`
		}
		if _, err := c.sheetsClient(conn).Do(ctx, rest.Call{Method: http.MethodGet, Path: r.values("1:1")}, &out); err != nil {
			return connectors.Catalog{}, err
		}
		var header []string
		if len(out.Values) > 0 {
			for _, h := range out.Values[0] {
				header = append(header, tabularText(h))
			}
		}
		return connectors.Catalog{Objects: []connectors.ObjectMeta{{Name: "row", Label: r.sheet + " row", Fields: tabular.Fields(header)}}}, nil
	}
	return connectors.Catalog{}, connectors.Errorf(connectors.CodeBadInput, "Unknown scope level %q.", scope.Level)
}

// Do implements connectors.Connector.
func (c *Connector) Do(ctx context.Context, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	if req.Object != "row" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Google Sheets has no object %q.", req.Object)
	}
	r, err := refOf(req.Params)
	if err != nil {
		return connectors.Response{}, err
	}
	cl := c.sheetsClient(conn)
	switch req.Operation {
	case connectors.OpLookup:
		return c.lookup(ctx, cl, r, req.Params)
	case connectors.OpCreate:
		return c.appendRow(ctx, cl, conn, r, req)
	case connectors.OpUpdate:
		return c.update(ctx, cl, conn, r, req)
	}
	return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Sheet rows cannot %s.", req.Operation)
}

func (c *Connector) lookup(ctx context.Context, cl *rest.Client, r ref, params map[string]any) (connectors.Response, error) {
	header, rows, truncated, err := c.read(ctx, cl, r)
	if err != nil {
		return connectors.Response{}, err
	}
	var indexes []int
	if col := connectors.Str(params, "match_column"); col != "" {
		if indexes, err = tabular.Match(header, rows, col, connectors.Str(params, "match_value")); err != nil {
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
		out = append(out, map[string]any{"row_index": i, "values": tabular.RowMap(header, rows[i])})
	}
	return connectors.Response{Output: map[string]any{"rows": out, "count": len(indexes), "truncated": truncated || len(indexes) > limit}}, nil
}

var updatedRow = regexp.MustCompile(`![A-Z]+(\d+)`)

func (c *Connector) appendRow(ctx context.Context, cl *rest.Client, conn connectors.Connection, r ref, req connectors.Request) (connectors.Response, error) {
	values, err := tabular.Values(req.Params)
	if err != nil {
		return connectors.Response{}, err
	}
	if req.IdempotencyKey == "" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "An idempotency key is required for a change.")
	}
	header, _, _, err := c.read(ctx, cl, r)
	if err != nil {
		return connectors.Response{}, err
	}
	markerCol, err := tabular.MarkerColumn(header, connectors.Str(req.Params, "idempotency_column"))
	if err != nil {
		return connectors.Response{}, err
	}
	marker := connectors.Marker(conn, req.IdempotencyKey)
	row, err := tabular.Build(header, values, markerCol, marker)
	if err != nil {
		return connectors.Response{}, err
	}
	var probe connectors.Probe
	if markerCol >= 0 {
		probe = func(ctx context.Context) (map[string]any, bool, error) {
			_, rows, truncated, err := c.read(ctx, cl, r)
			if err != nil {
				return nil, false, err
			}
			for i, existing := range rows {
				if markerCol < len(existing) && tabular.Equal(existing[markerCol], marker) {
					return map[string]any{"row_index": i, "values": tabular.RowMap(header, existing)}, true, nil
				}
			}
			if truncated {
				return nil, false, connectors.Errorf(connectors.CodeUnknownOutcome, "The sheet is too large to search for the earlier row.")
			}
			return nil, false, nil
		}
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		var out struct {
			Updates struct {
				UpdatedRange string `json:"updatedRange"`
			} `json:"updates"`
		}
		q := url.Values{"valueInputOption": {"USER_ENTERED"}, "insertDataOption": {"INSERT_ROWS"}}
		path := "/v4/spreadsheets/" + google.Seg(r.spreadsheet) + "/values/" + google.Seg(quoteSheet(r.sheet)) + ":append"
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: path, Query: q, JSON: map[string]any{"values": [][]any{row}}}, &out); err != nil {
			return nil, err
		}
		m := updatedRow.FindStringSubmatch(out.Updates.UpdatedRange)
		if m == nil {
			return nil, connectors.Errorf(connectors.CodeUnknownOutcome, "Google did not say where the row was added.")
		}
		n, _ := strconv.Atoi(m[1])
		return map[string]any{"row_index": n - 2, "values": tabular.RowMap(header, row)}, nil
	})
}

func (c *Connector) update(ctx context.Context, cl *rest.Client, conn connectors.Connection, r ref, req connectors.Request) (connectors.Response, error) {
	values, err := tabular.Values(req.Params)
	if err != nil {
		return connectors.Response{}, err
	}
	if req.IdempotencyKey == "" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "An idempotency key is required for a change.")
	}
	header, rows, _, err := c.read(ctx, cl, r)
	if err != nil {
		return connectors.Response{}, err
	}
	index, ok, err := connectors.Int(req.Params, "row_index")
	if err != nil {
		return connectors.Response{}, err
	}
	if !ok {
		col := connectors.Str(req.Params, "match_column")
		if col == "" {
			return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Say which row to update: a row index, or a match column and value.")
		}
		matches, err := tabular.Match(header, rows, col, connectors.Str(req.Params, "match_value"))
		if err != nil {
			return connectors.Response{}, err
		}
		switch len(matches) {
		case 0:
			return connectors.Response{}, connectors.Errorf(connectors.CodeNotFound, "No row has %q equal to the match value.", col)
		case 1:
			index = matches[0]
		default:
			return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "%d rows match; the match must pick exactly one row.", len(matches))
		}
	}
	if index >= len(rows) {
		return connectors.Response{}, connectors.Errorf(connectors.CodeNotFound, "The sheet has no row %d.", index)
	}
	merged, err := tabular.Merge(header, rows[index], values)
	if err != nil {
		return connectors.Response{}, err
	}
	probe := func(ctx context.Context) (map[string]any, bool, error) {
		_, now, _, err := c.read(ctx, cl, r)
		if err != nil || index >= len(now) {
			return nil, false, err
		}
		if len(tabular.Mismatches(header, now[index], values)) == 0 {
			return map[string]any{"row_index": index, "values": tabular.RowMap(header, now[index])}, true, nil
		}
		return nil, false, nil
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		n := index + 2
		a1 := "A" + strconv.Itoa(n) + ":" + colLetter(len(header)) + strconv.Itoa(n)
		q := url.Values{"valueInputOption": {"USER_ENTERED"}}
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPut, Path: r.values(a1), Query: q, JSON: map[string]any{"values": [][]any{merged}}}, nil); err != nil {
			return nil, err
		}
		return map[string]any{"row_index": index, "values": tabular.RowMap(header, merged)}, nil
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
	header, rows, _, err := c.read(ctx, c.sheetsClient(conn), r)
	if err != nil {
		return connectors.Observation{}, err
	}
	index, ok, err := connectors.Int(prior.Output, "row_index")
	if err != nil || !ok {
		return connectors.Observation{}, connectors.Errorf(connectors.CodeBadInput, "The earlier result has no row index to verify.")
	}
	var row []any
	if index < len(rows) {
		row = rows[index]
	}
	if req.Operation == connectors.OpCreate {
		if markerCol, _ := tabular.MarkerColumn(header, connectors.Str(req.Params, "idempotency_column")); markerCol >= 0 {
			marker := connectors.Marker(conn, req.IdempotencyKey)
			row = nil
			for i, candidate := range rows {
				if markerCol < len(candidate) && tabular.Equal(candidate[markerCol], marker) {
					row, index = candidate, i
					break
				}
			}
		}
	}
	if row == nil {
		return connectors.Observation{}, nil
	}
	mismatches := tabular.Mismatches(header, row, values)
	return connectors.Observation{Found: true, Matches: len(mismatches) == 0, Mismatches: mismatches,
		Output: map[string]any{"row_index": index, "values": tabular.RowMap(header, row)}}, nil
}

// Poll implements connectors.Poller for new_row.
func (c *Connector) Poll(ctx context.Context, conn connectors.Connection, w connectors.Watch, cursor string) (connectors.PollResult, error) {
	r := ref{spreadsheet: w.Params["spreadsheet_id"], sheet: w.Params["sheet"]}
	if r.spreadsheet == "" || r.sheet == "" {
		return connectors.PollResult{}, connectors.Errorf(connectors.CodeBadInput, "The spreadsheet and sheet are required.")
	}
	var file struct {
		Version string `json:"version"`
	}
	if _, err := c.driveClient(conn).Do(ctx, rest.Call{Method: http.MethodGet, Path: "/drive/v3/files/" + google.Seg(r.spreadsheet), Query: url.Values{"fields": {"version"}}}, &file); err != nil {
		return connectors.PollResult{}, err
	}
	seenText, seenVersion, _ := strings.Cut(cursor, "|")
	if cursor != "" && seenVersion == file.Version {
		return connectors.PollResult{Cursor: cursor}, nil
	}
	header, rows, _, err := c.read(ctx, c.sheetsClient(conn), r)
	if err != nil {
		return connectors.PollResult{}, err
	}
	next := strconv.Itoa(len(rows)) + "|" + file.Version
	seen, err := strconv.Atoi(seenText)
	if cursor == "" || err != nil || seen > len(rows) {
		return connectors.PollResult{Cursor: next}, nil
	}
	res := connectors.PollResult{Cursor: next}
	for i := seen; i < len(rows); i++ {
		raw, _ := json.Marshal(rows[i])
		res.Events = append(res.Events, connectors.TriggerEvent{
			Trigger: w.Trigger, ItemID: strconv.Itoa(i), Key: "row:" + strconv.Itoa(i) + ":" + connectors.Digest(string(raw)),
			Data: map[string]any{"row_index": i, "values": tabular.RowMap(header, rows[i])},
		})
	}
	return res, nil
}

// Test implements connectors.Tester.
func (c *Connector) Test(ctx context.Context, conn connectors.Connection) (connectors.TestResult, error) {
	return google.Test(ctx, c.driveClient(conn), "/drive/v3/about?fields=user", "Can't reach your Google Drive. Grant access to your files.")
}
