package tabular

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
)

func TestBuildAndMarker(t *testing.T) {
	cols := []string{"Invoice", "Amount", "Shadway ID"}
	marker, err := MarkerColumn(cols, "")
	if err != nil || marker != 2 {
		t.Fatalf("default marker column = %d %v", marker, err)
	}
	row, err := Build(cols, map[string]any{"invoice": "INV-1", "Amount": 10.0}, marker, "sw-abc")
	if err != nil || row[0] != "INV-1" || row[1] != 10.0 || row[2] != "sw-abc" {
		t.Fatalf("row = %v %v", row, err)
	}
	if _, err := Build(cols, map[string]any{"Nope": 1}, marker, "m"); connectors.CodeOf(err) != connectors.CodeBadInput {
		t.Fatalf("unknown column: %v", err)
	}
	if _, err := Build(cols, map[string]any{"Shadway ID": "x"}, marker, "m"); connectors.CodeOf(err) != connectors.CodeBadInput {
		t.Fatalf("writing the marker: %v", err)
	}
	if _, err := MarkerColumn(cols, "Missing"); connectors.CodeOf(err) != connectors.CodeBadInput {
		t.Fatalf("named marker must exist: %v", err)
	}
	if m, _ := MarkerColumn([]string{"A"}, ""); m != -1 {
		t.Fatalf("no marker column = %d", m)
	}
}

func TestMatchAndEqual(t *testing.T) {
	cols := []string{"Vendor", "Amount"}
	rows := [][]any{{"Acme ", 100.0}, {"Globex", "100"}, {"acme", 5.0}}
	got, err := Match(cols, rows, "Amount", "100.00")
	if err != nil || len(got) != 2 {
		t.Fatalf("numeric match = %v %v", got, err)
	}
	got, _ = Match(cols, rows, "Vendor", "Acme")
	if len(got) != 1 || got[0] != 0 {
		t.Fatalf("text match trims, is case-sensitive: %v", got)
	}
	if mm := Mismatches(cols, rows[0], map[string]any{"Amount": 100, "Vendor": "Other"}); len(mm) != 1 || mm[0] != "Vendor" {
		t.Fatalf("mismatches = %v", mm)
	}
	merged, err := Merge(cols, []any{"Acme"}, map[string]any{"Amount": 7.0})
	if err != nil || merged[0] != "Acme" || merged[1] != 7.0 {
		t.Fatalf("merged = %v %v", merged, err)
	}
}
