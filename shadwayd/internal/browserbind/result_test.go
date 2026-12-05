package browserbind

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// TestTruncateNeverSplitsACharacter proves a cut lands between characters:
// "—" is three bytes, and cutting through it would leave text Postgres
// refuses to store.
func TestTruncateNeverSplitsACharacter(t *testing.T) {
	s := "Whistle — speech to text"
	for n := 0; n <= len(s); n++ {
		got := truncate(s, n)
		if !utf8.ValidString(got) || len(got) > n {
			t.Fatalf("truncate(%d) = %q (%d bytes), want valid and at most %d", n, got, len(got), n)
		}
	}
}

// TestResultTextSaysWhenItCuts proves a result that fits is kept whole, and
// one that does not is cut at a line, says so, and stays within the bound.
func TestResultTextSaysWhenItCuts(t *testing.T) {
	short := "Top comment: skolos — whistle on an Echo Show, 164/170 correct."
	if got := resultText(short); got != short {
		t.Fatalf("short result changed: %q", got)
	}
	var b strings.Builder
	for i := 0; b.Len() < 3*maxResult; i++ {
		b.WriteString("Comment by user — Whistle ran on my Echo Show and got 206 of 208 phrases right.\n")
	}
	long := b.String()
	got := resultText(long)
	if len(got) > maxResult || !utf8.ValidString(got) {
		t.Fatalf("cut result is %d bytes (valid %v), want at most %d", len(got), utf8.ValidString(got), maxResult)
	}
	if !strings.Contains(got, "more characters were left out") {
		t.Fatalf("cut result does not say it was cut:\n%s", got[len(got)-200:])
	}
	body := got[:strings.Index(got, "\n\n[The browsing agent")]
	if !strings.HasSuffix(body, "right.") {
		t.Fatalf("cut mid-line: ...%q", body[len(body)-40:])
	}
}
