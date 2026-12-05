package discovery

import (
	"context"
	"encoding/base64"
	"errors"
	"mime"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"
)

// Reader is a connected mailbox the run can read: a Mail (Gmail, listed by
// id and fetched one message at a time) or a PagedMail (Outlook, listed a
// page of whole messages at a time).
type Reader interface {
	// Address returns the mailbox's own address.
	Address(ctx context.Context) (string, error)
}

// Mail is the read-only view of one person's Gmail the run needs. The
// Composio implementation calls Gmail's own API through Composio's proxy;
// tests substitute a fixed mailbox.
type Mail interface {
	Reader
	// List returns message ids matching a Gmail search, newest first.
	List(ctx context.Context, query, pageToken string) (ids []string, next string, err error)
	// Metadata returns one message's headers and snippet, never its body.
	Metadata(ctx context.Context, id string) (Message, error)
	// Text returns one message's plain-text body. The run reads it only for
	// the person's own recent sent mail, to find their signature.
	Text(ctx context.Context, id string) (string, error)
}

// Message is one email as the run sees it: headers and Gmail's snippet.
type Message struct {
	ID       string
	ThreadID string
	From     Address
	To       []Address
	Cc       []Address
	Subject  string
	Date     time.Time
	Snippet  string
	Labels   []string
	// Headers that mark mail sent by a system rather than typed by a person.
	ListUnsubscribe bool
	ListID          bool
	Precedence      string
	AutoSubmitted   string
}

// Address is one mailbox in a header.
type Address struct {
	Name  string
	Email string
}

func (m Message) hasLabel(label string) bool {
	for _, l := range m.Labels {
		if l == label {
			return true
		}
	}
	return false
}

var (
	// errMailUnavailable is a refusal that retrying cannot clear: the
	// connection was revoked or never authorized this mailbox.
	errMailUnavailable = errors.New("discovery: mailbox unavailable")
	// errMailTransient is a failure a later retry may clear.
	errMailTransient = errors.New("discovery: mailbox temporarily unavailable")
	errMailNotFound  = errors.New("discovery: message not found")
)

// ComposioGmail reads a Gmail mailbox connected through Composio.
type ComposioGmail struct {
	APIKey             string
	BaseURL            string
	ConnectedAccountID string
	HTTP               *http.Client
}

const gmailAPI = "https://gmail.googleapis.com/gmail/v1/users/me"

func (g *ComposioGmail) get(ctx context.Context, endpoint string, query map[string]string, out any) error {
	p := composioProxy{APIKey: g.APIKey, BaseURL: g.BaseURL, ConnectedAccountID: g.ConnectedAccountID, HTTP: g.HTTP}
	return p.get(ctx, gmailAPI+endpoint, query, nil, out)
}

func (g *ComposioGmail) Address(ctx context.Context) (string, error) {
	var out struct {
		EmailAddress string `json:"emailAddress"`
	}
	if err := g.get(ctx, "/profile", nil, &out); err != nil {
		return "", err
	}
	return strings.ToLower(out.EmailAddress), nil
}

func (g *ComposioGmail) List(ctx context.Context, query, pageToken string) ([]string, string, error) {
	params := map[string]string{"q": query, "maxResults": "500"}
	if pageToken != "" {
		params["pageToken"] = pageToken
	}
	var out struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
		NextPageToken string `json:"nextPageToken"`
	}
	if err := g.get(ctx, "/messages", params, &out); err != nil {
		return nil, "", err
	}
	ids := make([]string, 0, len(out.Messages))
	for _, m := range out.Messages {
		ids = append(ids, m.ID)
	}
	return ids, out.NextPageToken, nil
}

// gmailMessage is the subset of Gmail's message resource the run reads.
type gmailMessage struct {
	ID           string    `json:"id"`
	ThreadID     string    `json:"threadId"`
	LabelIDs     []string  `json:"labelIds"`
	Snippet      string    `json:"snippet"`
	InternalDate string    `json:"internalDate"`
	Payload      gmailPart `json:"payload"`
}

type gmailPart struct {
	MimeType string `json:"mimeType"`
	Headers  []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"headers"`
	Body struct {
		Data         string `json:"data"`
		AttachmentID string `json:"attachmentId"`
		Size         int    `json:"size"`
	} `json:"body"`
	Parts []gmailPart `json:"parts"`
}

func (g *ComposioGmail) Metadata(ctx context.Context, id string) (Message, error) {
	// format=metadata with no header filter returns every header, which the
	// automated-mail checks need, and never the body.
	var gm gmailMessage
	if err := g.get(ctx, "/messages/"+id, map[string]string{"format": "metadata"}, &gm); err != nil {
		return Message{}, err
	}
	return parseGmailMessage(gm), nil
}

func (g *ComposioGmail) Text(ctx context.Context, id string) (string, error) {
	var gm gmailMessage
	if err := g.get(ctx, "/messages/"+id, map[string]string{"format": "full"}, &gm); err != nil {
		return "", err
	}
	return plainText(gm.Payload), nil
}

func parseGmailMessage(gm gmailMessage) Message {
	m := Message{ID: gm.ID, ThreadID: gm.ThreadID, Labels: gm.LabelIDs, Snippet: htmlUnescape(gm.Snippet)}
	if ms, err := strconv.ParseInt(gm.InternalDate, 10, 64); err == nil {
		m.Date = time.UnixMilli(ms).UTC()
	}
	for _, h := range gm.Payload.Headers {
		switch strings.ToLower(h.Name) {
		case "from":
			if a := parseAddresses(h.Value); len(a) > 0 {
				m.From = a[0]
			}
		case "to":
			m.To = parseAddresses(h.Value)
		case "cc":
			m.Cc = parseAddresses(h.Value)
		case "subject":
			m.Subject = strings.TrimSpace(decodeHeader(h.Value))
		case "list-unsubscribe":
			m.ListUnsubscribe = true
		case "list-id":
			m.ListID = true
		case "precedence":
			m.Precedence = strings.ToLower(strings.TrimSpace(h.Value))
		case "auto-submitted":
			m.AutoSubmitted = strings.ToLower(strings.TrimSpace(h.Value))
		case "date":
			if m.Date.IsZero() {
				if t, err := mail.ParseDate(h.Value); err == nil {
					m.Date = t.UTC()
				}
			}
		}
	}
	return m
}

var headerDecoder = new(mime.WordDecoder)

func decodeHeader(v string) string {
	if s, err := headerDecoder.DecodeHeader(v); err == nil {
		return s
	}
	return v
}

// parseAddresses reads an address list, keeping what it can when a sender
// writes a header the strict parser rejects.
func parseAddresses(v string) []Address {
	list, err := mail.ParseAddressList(v)
	if err == nil {
		out := make([]Address, 0, len(list))
		for _, a := range list {
			out = append(out, Address{Name: strings.TrimSpace(a.Name), Email: strings.ToLower(a.Address)})
		}
		return out
	}
	var out []Address
	for _, part := range strings.Split(v, ",") {
		if a, err := mail.ParseAddress(strings.TrimSpace(part)); err == nil {
			out = append(out, Address{Name: strings.TrimSpace(a.Name), Email: strings.ToLower(a.Address)})
		} else if strings.Contains(part, "@") {
			e := strings.Trim(strings.TrimSpace(part), "<>\"' ")
			if i := strings.LastIndexByte(e, '<'); i >= 0 {
				e = strings.Trim(e[i:], "<>")
			}
			out = append(out, Address{Email: strings.ToLower(e)})
		}
	}
	return out
}

func plainText(p gmailPart) string {
	if strings.HasPrefix(p.MimeType, "text/plain") && p.Body.Data != "" {
		if b, err := base64.URLEncoding.DecodeString(padBase64(p.Body.Data)); err == nil {
			return string(b)
		}
	}
	for _, c := range p.Parts {
		if t := plainText(c); t != "" {
			return t
		}
	}
	return ""
}

func padBase64(s string) string {
	if m := len(s) % 4; m != 0 {
		s += strings.Repeat("=", 4-m)
	}
	return s
}

var snippetEntities = strings.NewReplacer("&#39;", "'", "&quot;", "\"", "&amp;", "&", "&lt;", "<", "&gt;", ">", "&nbsp;", " ")

func htmlUnescape(s string) string { return snippetEntities.Replace(s) }
