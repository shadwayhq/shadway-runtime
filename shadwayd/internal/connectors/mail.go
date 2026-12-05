package connectors

import (
	"encoding/base64"
	"html"
	"mime"
	"regexp"
	"strings"
)

// MaxBodyRunes bounds a message's text in a look-up: a job reads search
// results as a tool's output, and twenty-five long threads would flood it.
const MaxBodyRunes = 10_000

// MaxAttachmentBytes bounds the files one read or one send carries. Mail
// providers refuse messages over 25 MB, and the content travels
// base64-encoded through the step journal.
const MaxAttachmentBytes = 20 << 20

var (
	htmlDrop  = regexp.MustCompile(`(?is)<(script|style|head)\b.*?</(script|style|head)>`)
	htmlBreak = regexp.MustCompile(`(?i)<(br|/p|/div|/li|/tr|/h[1-6])\b[^>]*>`)
	htmlTag   = regexp.MustCompile(`<[^>]+>`)
	blankRuns = regexp.MustCompile(`\n[ \t]*\n(\s*\n)+`)
)

// HTMLText is an HTML mail body's text, with line breaks kept where blocks
// end.
func HTMLText(h string) string {
	h = htmlDrop.ReplaceAllString(h, "")
	h = htmlBreak.ReplaceAllString(h, "\n")
	h = html.UnescapeString(htmlTag.ReplaceAllString(h, ""))
	return strings.TrimSpace(blankRuns.ReplaceAllString(h, "\n\n"))
}

// BodyText bounds a message's text for a look-up, marking a cut with an
// ellipsis.
func BodyText(text string) string {
	text = strings.TrimSpace(text)
	if r := []rune(text); len(r) > MaxBodyRunes {
		return string(r[:MaxBodyRunes]) + "…"
	}
	return text
}

// MailFile is one file a send attaches.
type MailFile struct {
	Name     string
	MimeType string
	Data     []byte
}

// MailFiles reads a send's attachments: a list of records (or one record)
// with filename, mime_type and content_base64, the shape an attachment
// look-up returns, so a look-up's records forward as they are.
func MailFiles(params map[string]any, key string) ([]MailFile, error) {
	var items []any
	switch v := params[key].(type) {
	case nil:
		return nil, nil
	case []any:
		items = v
	case map[string]any:
		items = []any{v}
	default:
		return nil, Errorf(CodeBadInput, "Attachments must be records with filename, mime_type and content_base64.")
	}
	out := make([]MailFile, 0, len(items))
	total := 0
	for _, it := range items {
		rec, ok := it.(map[string]any)
		if !ok {
			return nil, Errorf(CodeBadInput, "Attachments must be records with filename, mime_type and content_base64.")
		}
		// A Drive or SharePoint record names its file "name".
		name := Str(rec, "filename")
		if name == "" {
			name = Str(rec, "name")
		}
		name = strings.TrimSpace(strings.NewReplacer("\r", " ", "\n", " ").Replace(name))
		if name == "" {
			return nil, Errorf(CodeBadInput, "Each attachment needs a file name.")
		}
		data, err := DecodeBase64(Str(rec, "content_base64"))
		if err != nil {
			return nil, Errorf(CodeBadInput, "The content of %q is not valid base64.", name)
		}
		// An empty file is almost always a file read without its content;
		// sending it would look done and attach nothing.
		if len(data) == 0 {
			return nil, Errorf(CodeBadInput, "%q has no content. Read the file with its content before attaching it.", name)
		}
		if total += len(data); total > MaxAttachmentBytes {
			return nil, Errorf(CodeRejected, "The attachments come to more than %d MB, more than one email carries.", MaxAttachmentBytes>>20)
		}
		mimeType := "application/octet-stream"
		if t, _, err := mime.ParseMediaType(Str(rec, "mime_type")); err == nil && strings.Contains(t, "/") {
			mimeType = t
		}
		out = append(out, MailFile{Name: name, MimeType: mimeType, Data: data})
	}
	return out, nil
}

// DecodeBase64 reads standard base64, padded or not.
func DecodeBase64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if raw, err := base64.StdEncoding.DecodeString(s); err == nil {
		return raw, nil
	}
	return base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "="))
}
