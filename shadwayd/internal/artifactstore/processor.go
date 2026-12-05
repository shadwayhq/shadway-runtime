package artifactstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode"

	"github.com/dslipak/pdf"
	"golang.org/x/net/html"
)

// ErrNoText is returned by a processor that handled the media type but found
// no text: a scanned PDF with no text layer, an empty page. The store records
// no representation for it and the handle reports text_status "none".
var ErrNoText = errors.New("artifactstore: no extractable text")

// Extracted is one unit of text a processor produced. Page is the 1-based
// page number for paginated originals and nil for a whole-document text.
type Extracted struct {
	Page *int
	Text string
}

// Processor derives text from an artifact's bytes. Processors are pure
// functions of their input: the same bytes always produce the same text, and
// Name() changes when the extraction logic changes, so a representation's
// processor field identifies exactly what produced it.
type Processor interface {
	// Name is the processor identity written to the representation, in the
	// form "<processor>/<version>".
	Name() string
	// Handles reports whether the processor accepts the media type.
	Handles(mediaType string) bool
	// Process extracts text from the body. maxBytes bounds the total text
	// returned; a processor truncates at that bound.
	Process(ctx context.Context, body io.ReaderAt, size int64, maxBytes int) ([]Extracted, error)
}

// DefaultProcessors returns the in-process processors the store runs on
// ingestion, in match order.
func DefaultProcessors() []Processor {
	return []Processor{plaintextProcessor{}, htmlProcessor{}, pdfProcessor{}}
}

// plaintextProcessor passes text/* bodies through unchanged apart from
// truncation.
type plaintextProcessor struct{}

func (plaintextProcessor) Name() string { return "plaintext/1" }

func (plaintextProcessor) Handles(mediaType string) bool {
	mt := baseMediaType(mediaType)
	return mt != "text/html" && (strings.HasPrefix(mt, "text/") || mt == "application/json")
}

func (plaintextProcessor) Process(_ context.Context, body io.ReaderAt, size int64, maxBytes int) ([]Extracted, error) {
	text, err := readBounded(body, size, maxBytes)
	if err != nil {
		return nil, err
	}
	if !sniffText([]byte(text)) {
		return nil, errors.New("artifactstore: body declared as text contains NUL bytes")
	}
	if strings.TrimSpace(text) == "" {
		return nil, ErrNoText
	}
	return []Extracted{{Text: text}}, nil
}

// htmlProcessor extracts visible text from an HTML document. It drops script,
// style, and head content and collapses whitespace so paragraph boundaries
// survive as single newlines.
type htmlProcessor struct{}

func (htmlProcessor) Name() string { return "html/1" }

func (htmlProcessor) Handles(mediaType string) bool {
	mt := baseMediaType(mediaType)
	return mt == "text/html" || mt == "application/xhtml+xml"
}

func (htmlProcessor) Process(_ context.Context, body io.ReaderAt, size int64, maxBytes int) ([]Extracted, error) {
	doc, err := html.Parse(io.NewSectionReader(body, 0, size))
	if err != nil {
		return nil, fmt.Errorf("artifactstore: parse html: %w", err)
	}
	var b strings.Builder
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if b.Len() > maxBytes {
			return
		}
		switch n.Type {
		case html.ElementNode:
			switch n.Data {
			case "script", "style", "noscript", "head", "template":
				return
			case "p", "div", "br", "li", "tr", "h1", "h2", "h3", "h4", "h5", "h6", "section", "article", "blockquote", "pre", "table":
				b.WriteByte('\n')
			}
		case html.TextNode:
			b.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
		if n.Type == html.ElementNode {
			switch n.Data {
			case "p", "div", "li", "tr", "h1", "h2", "h3", "h4", "h5", "h6", "section", "article", "blockquote", "pre", "table":
				b.WriteByte('\n')
			case "td", "th":
				b.WriteByte(' ')
			}
		}
	}
	walk(doc)
	text := collapseWhitespace(b.String())
	if text == "" {
		return nil, ErrNoText
	}
	return []Extracted{{Text: truncateRunes(text, maxBytes)}}, nil
}

// pdfProcessor extracts the text layer of each page. It performs no OCR: a
// page with no text layer contributes nothing, and a document whose pages all
// lack text returns ErrNoText. The underlying parser panics on some malformed
// inputs; the panic is converted to an error here so a bad file fails one
// ingestion and never the worker.
type pdfProcessor struct{}

func (pdfProcessor) Name() string { return "pdf/1" }

func (pdfProcessor) Handles(mediaType string) bool {
	return baseMediaType(mediaType) == "application/pdf"
}

func (pdfProcessor) Process(ctx context.Context, body io.ReaderAt, size int64, maxBytes int) (out []Extracted, err error) {
	defer func() {
		if r := recover(); r != nil {
			out, err = nil, fmt.Errorf("artifactstore: pdf parser failed: %v", r)
		}
	}()
	reader, err := pdf.NewReader(body, size)
	if err != nil {
		return nil, fmt.Errorf("artifactstore: open pdf: %w", err)
	}
	total := 0
	for i := 1; i <= reader.NumPage(); i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if total >= maxBytes {
			break
		}
		page := reader.Page(i)
		if page.V.IsNull() {
			continue
		}
		text, err := page.GetPlainText(nil)
		if err != nil {
			return nil, fmt.Errorf("artifactstore: pdf page %d: %w", i, err)
		}
		text = collapseWhitespace(text)
		if text == "" {
			continue
		}
		text = truncateRunes(text, maxBytes-total)
		total += len(text)
		n := i
		out = append(out, Extracted{Page: &n, Text: text})
	}
	if len(out) == 0 {
		return nil, ErrNoText
	}
	return out, nil
}

// readBounded reads at most maxBytes of the body as UTF-8 text, dropping an
// invalid trailing partial rune.
func readBounded(body io.ReaderAt, size int64, maxBytes int) (string, error) {
	n := min(size, int64(maxBytes))
	buf := make([]byte, n)
	if _, err := io.ReadFull(io.NewSectionReader(body, 0, n), buf); err != nil {
		return "", fmt.Errorf("artifactstore: read body: %w", err)
	}
	return strings.ToValidUTF8(string(buf), "�"), nil
}

// collapseWhitespace turns runs of spaces and tabs into one space and runs of
// blank lines into one newline, and trims the result.
func collapseWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	pendingSpace, pendingNewline := false, false
	for _, r := range s {
		switch {
		case r == '\n' || r == '\r':
			pendingNewline = true
		case unicode.IsSpace(r):
			pendingSpace = true
		default:
			if b.Len() > 0 {
				if pendingNewline {
					b.WriteByte('\n')
				} else if pendingSpace {
					b.WriteByte(' ')
				}
			}
			pendingSpace, pendingNewline = false, false
			b.WriteRune(r)
		}
	}
	return b.String()
}

// truncateRunes cuts s to at most maxBytes without splitting a rune.
func truncateRunes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	if maxBytes <= 0 {
		return ""
	}
	cut := maxBytes
	for cut > 0 && !isRuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

// baseMediaType strips parameters: "text/html; charset=utf-8" → "text/html".
func baseMediaType(mediaType string) string {
	mt, _, _ := strings.Cut(mediaType, ";")
	return strings.ToLower(strings.TrimSpace(mt))
}

// sniffText reports whether the first bytes look like text rather than a
// binary body. It guards the plaintext processor against a mislabeled binary.
func sniffText(b []byte) bool {
	if len(b) > 512 {
		b = b[:512]
	}
	return !bytes.ContainsRune(b, 0)
}
