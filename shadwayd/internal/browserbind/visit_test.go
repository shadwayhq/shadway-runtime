package browserbind

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCleanStepText(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "Filling in Jun's home address", "Filling in Jun's home address"},
		{"trailing period and spaces", "  Signing in.  ", "Signing in"},
		{"control characters and runs of space", "Opening\n\tPeople\x00 then  Hire", "Opening People then Hire"},
		{"empty", "   ", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cleanStepText(tc.in); got != tc.want {
				t.Fatalf("cleanStepText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
	long := strings.Repeat("word ", 60)
	got := cleanStepText(long)
	if len([]rune(got)) > maxStepText || strings.HasSuffix(got, " ") {
		t.Fatalf("long text cut to %d runes %q", len([]rune(got)), got)
	}
}

func TestWorkingOn(t *testing.T) {
	if got := workingOn("https://www.adp.com/hire?x=1"); got != "Working on adp.com" {
		t.Fatalf("workingOn = %q", got)
	}
	if got := workingOn(""); got != "Opening the page" {
		t.Fatalf("workingOn empty = %q", got)
	}
}

// TestPageToolsTakeAStep proves every action tool offers the optional step
// property and the terminal tools do not.
func TestPageToolsTakeAStep(t *testing.T) {
	for _, tl := range pageToolsFor([]string{"adp_password"}, true) {
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if err := json.Unmarshal(tl.InputSchema, &schema); err != nil {
			t.Fatalf("%s: schema no longer JSON: %v", tl.Name, err)
		}
		_, has := schema.Properties["step"]
		terminal := tl.Name == "done" || tl.Name == "fail" || tl.Name == "request_input"
		if has == terminal {
			t.Fatalf("%s: has step = %v", tl.Name, has)
		}
		for _, r := range schema.Required {
			if r == "step" {
				t.Fatalf("%s: step must stay optional", tl.Name)
			}
		}
	}
}
