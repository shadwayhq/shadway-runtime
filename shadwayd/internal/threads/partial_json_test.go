package threads

import (
	"maps"
	"strings"
	"testing"
)

func TestStreamedStringField(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty", raw: ``, want: ""},
		{name: "key not yet arrived", raw: `{"kind":"none","te`, want: ""},
		{name: "value not yet started", raw: `{"text": `, want: ""},
		{name: "partial value", raw: `{"text":"I paused the jo`, want: "I paused the jo"},
		{name: "complete value", raw: `{"text":"Done.","kind":"none"}`, want: "Done."},
		{name: "after other fields", raw: `{"kind":"none","configuration":null,"text":"Yes`, want: "Yes"},
		{name: "nested key is ignored", raw: `{"configuration":{"text":"no"},"text":"yes`, want: "yes"},
		{name: "string value that looks like a key", raw: `{"reason":"text","text":"ok`, want: "ok"},
		{name: "escaped quote", raw: `{"text":"say \"hi\" now`, want: `say "hi" now`},
		{name: "cut escape is held back", raw: `{"text":"line\`, want: "line"},
		{name: "cut unicode escape is held back", raw: `{"text":"caf\u00`, want: "caf"},
		{name: "unicode escape", raw: `{"text":"caf\u00e9`, want: "café"},
		{name: "high surrogate waits for its pair", raw: `{"text":"ok \ud83d`, want: "ok "},
		{name: "surrogate pair", raw: `{"text":"ok \ud83d\ude00`, want: "ok 😀"},
		{name: "cut multi-byte character is held back", raw: "{\"text\":\"caf\xc3", want: "caf"},
		{name: "newline escape", raw: `{"text":"a\nb`, want: "a\nb"},
		{name: "not a string", raw: `{"text":42}`, want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := streamedStringField(tc.raw, "text"); got != tc.want {
				t.Errorf("streamedStringField(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

// Every prefix of a streamed argument must decode to a prefix of the final
// text, or the client would be sent a delta that later has to be retracted.
func TestStreamedStringFieldOnlyGrows(t *testing.T) {
	raw := `{"kind":"none","text":"Caf\u00e9 raw é \"open\" \ud83d\ude00\nnext","configuration":null}`
	want := "Café raw é \"open\" 😀\nnext"
	previous := ""
	for end := 0; end <= len(raw); end++ {
		got := streamedStringField(raw[:end], "text")
		if !strings.HasPrefix(got, previous) || !strings.HasPrefix(want, got) {
			t.Fatalf("prefix %q decoded to %q after %q", raw[:end], got, previous)
		}
		previous = got
	}
	if previous != want {
		t.Fatalf("final text = %q, want %q", previous, want)
	}
}

func TestArrivedFields(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want map[string]string
	}{
		{name: "empty", raw: ``, want: map[string]string{}},
		{name: "string still arriving", raw: `{"action":"sta`, want: map[string]string{}},
		{name: "string arrived", raw: `{"action":"start",`, want: map[string]string{"action": `"start"`}},
		{name: "string arrived without a comma yet", raw: `{"action":"start"`, want: map[string]string{"action": `"start"`}},
		{name: "object still arriving", raw: `{"action":"start","job":{"title":"T","steps":["a"`, want: map[string]string{"action": `"start"`}},
		{name: "brace inside a string", raw: `{"job":{"title":"a } b"`, want: map[string]string{}},
		{name: "object arrived", raw: `{"job":{"title":"a } b","steps":["x"]}`, want: map[string]string{"job": `{"title":"a } b","steps":["x"]}`}},
		{name: "number waits for a delimiter", raw: `{"n":12`, want: map[string]string{}},
		{name: "number arrived", raw: `{"n":12,"t":true}`, want: map[string]string{"n": "12", "t": "true"}},
		{name: "spaced", raw: "{ \"a\" : \"b\" ,\n \"c\": [1, 2] }", want: map[string]string{"a": `"b"`, "c": "[1, 2]"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := arrivedFields(tc.raw); !maps.Equal(got, tc.want) {
				t.Errorf("arrivedFields(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}
