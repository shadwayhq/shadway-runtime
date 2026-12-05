// Package tabular is the row logic shared by the spreadsheet connectors
// (Excel tables and Google Sheets): matching rows by a column, building a row
// from named values, the idempotency marker column, and comparing a row read
// back against what was written.
//
// Idempotency for new rows. A spreadsheet has no idempotency key, so a new
// row carries one: when the table has a marker column (named by the node's
// idempotency_column, or "Shadway ID" by default), the row's marker is
// written there and a replay finds it before appending again
// (lookup_before_create). A table without one falls back to the
// store-claimed floor: a replay after an interrupted append is reported as
// unknown_outcome and the Verify node decides.
package tabular

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
)

// DefaultMarkerColumn is the marker column used when a table has one and the
// node names none.
const DefaultMarkerColumn = "Shadway ID"

// MaxRows bounds how many rows a lookup reads.
const MaxRows = 5000

// Fields describes a table's columns for the builder.
func Fields(cols []string) []connectors.Field {
	out := make([]connectors.Field, 0, len(cols))
	for _, c := range cols {
		if strings.TrimSpace(c) == "" {
			continue
		}
		out = append(out, connectors.Field{Key: c, Label: c, Type: connectors.TypeString, Role: connectors.GuessRole(c)})
	}
	return out
}

// RowMap names a row's cells by column.
func RowMap(cols []string, row []any) map[string]any {
	out := make(map[string]any, len(cols))
	for i, c := range cols {
		if c == "" {
			continue
		}
		if i < len(row) {
			out[c] = row[i]
		} else {
			out[c] = ""
		}
	}
	return out
}

// Index returns a column's position, matching case-insensitively.
func Index(cols []string, name string) int {
	for i, c := range cols {
		if strings.EqualFold(strings.TrimSpace(c), strings.TrimSpace(name)) {
			return i
		}
	}
	return -1
}

// MarkerColumn picks the marker column for a new row: the named one (which
// must exist), else the default when the table has it, else none (-1).
func MarkerColumn(cols []string, named string) (int, error) {
	if named != "" {
		i := Index(cols, named)
		if i < 0 {
			return -1, connectors.Errorf(connectors.CodeBadInput, "The table has no column named %q for the idempotency marker.", named)
		}
		return i, nil
	}
	return Index(cols, DefaultMarkerColumn), nil
}

// Build lays out a new row from named values. Unknown column names are
// refused so a typo never drops data silently.
func Build(cols []string, values map[string]any, marker int, markerValue string) ([]any, error) {
	row := make([]any, len(cols))
	for i := range row {
		row[i] = ""
	}
	for k, v := range values {
		i := Index(cols, k)
		if i < 0 {
			return nil, connectors.Errorf(connectors.CodeBadInput, "The table has no column named %q.", k)
		}
		if i == marker {
			return nil, connectors.Errorf(connectors.CodeBadInput, "The column %q holds the idempotency marker and cannot be written.", cols[i])
		}
		row[i] = Cell(v)
	}
	if marker >= 0 {
		row[marker] = markerValue
	}
	return row, nil
}

// Merge applies named values to an existing row.
func Merge(cols []string, row []any, values map[string]any) ([]any, error) {
	out := make([]any, len(cols))
	for i := range out {
		if i < len(row) {
			out[i] = row[i]
		} else {
			out[i] = ""
		}
	}
	for k, v := range values {
		i := Index(cols, k)
		if i < 0 {
			return nil, connectors.Errorf(connectors.CodeBadInput, "The table has no column named %q.", k)
		}
		out[i] = Cell(v)
	}
	return out, nil
}

// Cell normalizes a node value into a cell value: strings, numbers and
// booleans pass through; anything else is written as its text.
func Cell(v any) any {
	switch x := v.(type) {
	case nil:
		return ""
	case string, bool, float64, int, int64:
		return x
	}
	return fmt.Sprint(v)
}

// Match returns the positions of rows whose column equals value.
func Match(cols []string, rows [][]any, column, value string) ([]int, error) {
	i := Index(cols, column)
	if i < 0 {
		return nil, connectors.Errorf(connectors.CodeBadInput, "The table has no column named %q.", column)
	}
	var out []int
	for r, row := range rows {
		if i < len(row) && Equal(row[i], value) {
			out = append(out, r)
		}
	}
	return out, nil
}

// Equal compares two cell values the way a person would: numbers by value,
// text trimmed.
func Equal(a, b any) bool {
	as, bs := text(a), text(b)
	if as == bs {
		return true
	}
	af, aerr := strconv.ParseFloat(as, 64)
	bf, berr := strconv.ParseFloat(bs, 64)
	return aerr == nil && berr == nil && math.Abs(af-bf) < 1e-9
}

func text(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case string:
		return strings.TrimSpace(x)
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

// Mismatches lists the written columns whose read-back value differs.
func Mismatches(cols []string, row []any, written map[string]any) []string {
	var out []string
	for k, v := range written {
		i := Index(cols, k)
		if i < 0 || i >= len(row) || !Equal(row[i], Cell(v)) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// Values reads the node's "values" parameter.
func Values(params map[string]any) (map[string]any, error) {
	raw, ok := params["values"]
	if !ok {
		return nil, connectors.Errorf(connectors.CodeBadInput, "Give the row's values by column name.")
	}
	values, ok := raw.(map[string]any)
	if !ok || len(values) == 0 {
		return nil, connectors.Errorf(connectors.CodeBadInput, "The row's values must name at least one column.")
	}
	return values, nil
}
