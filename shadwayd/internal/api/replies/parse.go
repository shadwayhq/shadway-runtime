package replies

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime"
)

// quoteStarts are lines where mail clients begin the quoted original. Every
// line from the first of them on is the question coming back, not the answer.
var quoteStarts = []*regexp.Regexp{
	regexp.MustCompile(`^On .+wrote:\s*$`),
	regexp.MustCompile(`^On .+\d{4}.*$`), // Gmail wraps "On <date>, X wrote:" over two lines
	regexp.MustCompile(`^-{2,}\s*Original Message\s*-{2,}`),
	regexp.MustCompile(`^_{10,}\s*$`), // Outlook's separator
	regexp.MustCompile(`^From:\s.+`),
	regexp.MustCompile(`^Sent from my `),
}

// leadingChoice reads a reply that starts with a choice number: "2", "2.",
// "(2)", "2 - but call first".
var leadingChoice = regexp.MustCompile(`^\(?([1-9])\)?(?:\s*[.):,\-–—]|\s|$)\s*(.*)$`)

// Parse reads a reply's text against the question it answers. A reply that
// starts with a choice's number picks it, and anything after the number is a
// note; a reply that repeats a choice's label picks it too. Otherwise the
// reply is the person's own words, when the question takes them. ok is false
// for a reply that answers nothing (empty, or words the question does not
// take).
func Parse(text string, q shadway.Ask) (shadway.AskAnswer, bool) {
	lines := ownLines(text)
	if len(lines) == 0 {
		return shadway.AskAnswer{}, false
	}
	if m := leadingChoice.FindStringSubmatch(lines[0]); m != nil {
		if _, ok := q.Choice(m[1]); ok {
			note := strings.TrimSpace(strings.Join(append([]string{m[2]}, lines[1:]...), "\n"))
			return shadway.AskAnswer{ChoiceID: m[1], Note: clip(note, shadway.MaxAnswerNote)}, true
		}
	}
	for _, c := range q.Choices {
		if strings.EqualFold(strings.Trim(lines[0], " .!"), c.Label) {
			note := strings.TrimSpace(strings.Join(lines[1:], "\n"))
			return shadway.AskAnswer{ChoiceID: c.ID, Note: clip(note, shadway.MaxAnswerNote)}, true
		}
	}
	if q.NoOther {
		return shadway.AskAnswer{}, false
	}
	return shadway.AskAnswer{Text: clip(strings.Join(lines, "\n"), shadway.MaxAnswerText)}, true
}

// ownLines returns the reply's own lines: trimmed, without the quoted
// original or a signature, and without blank lines at either end.
func ownLines(text string) []string {
	var out []string
	for _, raw := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, ">") || line == "--" || line == "-- " {
			break
		}
		quoted := false
		for _, re := range quoteStarts {
			if re.MatchString(line) {
				quoted = true
				break
			}
		}
		if quoted {
			break
		}
		out = append(out, line)
	}
	for len(out) > 0 && out[0] == "" {
		out = out[1:]
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
