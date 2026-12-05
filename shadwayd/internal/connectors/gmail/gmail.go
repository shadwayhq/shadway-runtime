// Package gmail is the Gmail connector: search, send and label mail as
// recipe nodes, and a new-message trigger.
//
// Relationship to the mailbox capability. The mailbox capability
// (providers/mailbox) is how an agent sends and replies from a connected
// inbox during a job, with inbound replies waking the job; it connects
// through the auth broker. This connector gives recipes deterministic mail
// nodes and an automation trigger instead. They do not share state; a
// workspace may connect the same account to both, and every send from either
// is an effect the gateway judges with the recipient role.
//
// Objects. message: look up (Gmail search, or one message by id, with its
// text and its attachments' names), send (create: new, or a reply in a
// thread, with attachments), update (add and remove labels). attachment: look
// up a message's attachments with their content, so an action can file or
// forward them. label: look up, create.
//
// Idempotency. A send carries a Message-ID derived from the idempotency
// key; a replay searches for it (rfc822msgid:) before sending again
// (lookup_before_create). Labeling sets a target state and is natural.
// Creating a label is natural: a name that exists returns that label.
//
// Trigger. new_message polls the mailbox history from the last history id.
// Gmail push needs a Cloud Pub/Sub topic per deployment; until one is
// provisioned the poll is the whole mechanism.
package gmail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"mime"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/rest"
)

// ID is the connector id.
const ID = "google_gmail"

const (
	rps  = 5
	base = "/gmail/v1/users/me"
	// messageIDDomain is the right-hand side of Message-IDs Shadway mints.
	messageIDDomain = "mail.shadway.com"
	maxLookup       = 25
)

// Connector is the Gmail adapter.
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

func fld(key, label string, typ connectors.FieldType, role string, ops ...string) connectors.Field {
	return connectors.Field{Key: key, Label: label, Type: typ, Role: role, Operations: ops}
}

func ro(key, label string, typ connectors.FieldType, role string) connectors.Field {
	return connectors.Field{Key: key, Label: label, Type: typ, Role: role, ReadOnly: true}
}

func manifest() connectors.Manifest {
	lookup, create, update := connectors.OpLookup, connectors.OpCreate, connectors.OpUpdate
	return connectors.Manifest{
		ID: ID, Name: "Gmail", Domain: google.Domain, Family: google.Family, Status: connectors.StatusAvailable,
		Description: "Search, send and label email in Gmail.",
		Auth: google.Auth([]connectors.OAuthScope{
			{Name: "https://www.googleapis.com/auth/gmail.modify", Purpose: "Read your mail and add or remove labels.", Sensitivity: "restricted"},
			{Name: "https://www.googleapis.com/auth/gmail.send", Purpose: "Send mail as you.", Sensitivity: "sensitive"},
		}, "gmail"),
		Scopes:   []connectors.ScopeLevel{{Key: "label", Label: "Label", Optional: true}},
		Metadata: connectors.MetadataSource{Kind: connectors.MetadataEndpoint, Description: "Labels are listed live; message fields are fixed."},
		Objects: []connectors.Object{
			{
				Name: "message", Label: "Email", Operations: []string{lookup, create, update},
				Fields: []connectors.Field{
					fld("query", "Search", connectors.TypeString, connectors.RoleFreeText, lookup),
					connectors.Location(fld("label", "Label", connectors.TypeString, connectors.RoleNone, lookup)),
					fld("limit", "Limit", connectors.TypeInteger, connectors.RoleNone, lookup),
					fld("to", "To", connectors.TypeList, connectors.RoleRecipient, create),
					fld("cc", "Cc", connectors.TypeList, connectors.RoleRecipient, create),
					fld("subject", "Subject", connectors.TypeString, connectors.RoleFreeText, create),
					fld("body", "Body", connectors.TypeString, connectors.RoleFreeText, create),
					fld("body_type", "Body format", connectors.TypeString, connectors.RoleNone, create),
					// Replying keeps the thread: the reply is sent into it, with
					// the headers mail apps thread by.
					connectors.Location(fld("thread_id", "Thread", connectors.TypeString, connectors.RoleRecord, create)),
					// Each attachment is a record with filename, mime_type and
					// content_base64: an attachment look-up's records forward as
					// they are.
					connectors.Describe(connectors.FileList(fld("attachments", "Attachments", connectors.TypeList, connectors.RoleNone, create)),
						"Files to attach: the records of an attachment look-up, or of a file look-up made with its content."),
					connectors.Location(fld("message_id", "Message", connectors.TypeString, connectors.RoleRecord, lookup, update)),
					fld("add_labels", "Add labels", connectors.TypeList, connectors.RoleNone, update),
					fld("remove_labels", "Remove labels", connectors.TypeList, connectors.RoleNone, update),
					ro("rfc822_message_id", "Message-ID", connectors.TypeString, connectors.RoleRecord),
					ro("from", "From", connectors.TypeEmail, connectors.RoleRecipient),
					ro("date", "Date", connectors.TypeString, connectors.RoleNone),
					ro("snippet", "Preview", connectors.TypeString, connectors.RoleFreeText),
					ro("body_text", "Text", connectors.TypeString, connectors.RoleFreeText),
					ro("attachment_names", "Attachment names", connectors.TypeList, connectors.RoleNone),
					ro("attachment_count", "Attachments", connectors.TypeInteger, connectors.RoleNone),
					ro("labels", "Labels", connectors.TypeList, connectors.RoleNone),
					ro("messages", "Messages", connectors.TypeList, connectors.RoleNone),
					ro("count", "Count", connectors.TypeInteger, connectors.RoleNone),
				},
				Idempotency: connectors.Idempotency{Strategy: connectors.IdempotencyLookupBeforeCreate, Marker: "Message-ID header",
					Notes: "A send carries a Message-ID derived from the idempotency key and a replay searches rfc822msgid: before sending. Label changes are natural."},
				Effects: map[string]connectors.EffectType{connectors.OpCreate: connectors.EffectSend, connectors.OpUpdate: connectors.EffectModify},
				Verify: map[string]connectors.VerifyTemplate{
					create: {Operation: lookup, By: "rfc822_message_id", Compare: []string{"subject"}},
					update: {Operation: lookup, By: "message_id", Compare: []string{"labels"}},
				},
			},
			{
				// Attachments are read, never changed; a send carries new ones.
				Name: "attachment", Label: "Attachment", Operations: []string{lookup},
				Fields: []connectors.Field{
					connectors.Location(fld("message_id", "Message", connectors.TypeString, connectors.RoleRecord, lookup)),
					// As a filter it matches names containing it.
					fld("filename", "File name", connectors.TypeString, connectors.RoleNone, lookup),
					ro("mime_type", "File type", connectors.TypeString, connectors.RoleNone),
					ro("size", "Size in bytes", connectors.TypeInteger, connectors.RoleNone),
					ro("content_base64", "File content (base64)", connectors.TypeFile, connectors.RoleNone),
					ro("attachments", "Attachments", connectors.TypeList, connectors.RoleNone),
					ro("count", "Count", connectors.TypeInteger, connectors.RoleNone),
				},
			},
			{
				Name: "label", Label: "Label", Operations: []string{lookup, create},
				Fields: []connectors.Field{
					fld("name", "Name", connectors.TypeString, connectors.RoleRecord, create),
					ro("id", "ID", connectors.TypeString, connectors.RoleRecord),
					ro("labels", "Labels", connectors.TypeList, connectors.RoleNone),
					ro("count", "Count", connectors.TypeInteger, connectors.RoleNone),
				},
				Idempotency: connectors.Idempotency{Strategy: connectors.IdempotencyNatural, Notes: "Label names are unique; an existing label is returned."},
				Effects:     map[string]connectors.EffectType{connectors.OpCreate: connectors.EffectCreate},
				Verify:      map[string]connectors.VerifyTemplate{create: {Operation: lookup, By: "id", Compare: []string{"name"}}},
			},
		},
		Triggers: []connectors.Trigger{{
			Key: "new_message", Label: "New email in the inbox", Object: "message", Kind: connectors.TriggerPoll,
			Description: "Fires once for each message added to the inbox.",
			Poll:        connectors.PollSpec{Cursor: "mailbox history id", PageSize: 100, IntervalSeconds: 120},
		}},
		Limits: google.Limits(rps),
		Errors: google.ErrorRules(),
		Tools: []connectors.Tool{
			{Name: "gmail.search", Object: "message", Operation: connectors.OpLookup, Description: "Search the mailbox for emails, or read one by message_id, with its text and attachment names."},
			{Name: "gmail.send", Object: "message", Operation: connectors.OpCreate, Description: "Send an email, or reply in a thread with thread_id."},
			{Name: "gmail.label", Object: "message", Operation: connectors.OpUpdate, Description: "Add or remove labels on an email."},
			{Name: "gmail.create_label", Object: "label", Operation: connectors.OpCreate, Description: "Create a label."},
		},
		Templates: []connectors.Template{
			{ID: "gmail_reply_status", Name: "Email a status update", Kind: connectors.TemplateAction,
				Description: "Sends a short email from your Gmail account.",
				Graph:       json.RawMessage(`{"version":1,"nodes":[{"id":"send","type":"connector","connector":"google_gmail","object":"message","operation":"create","params":{"to":"{{input.to}}","subject":"{{input.subject}}","body":"{{input.body}}"}},{"id":"verify","type":"verify","of":"send"}],"edges":[{"from":"send","to":"verify"}]}`)},
			{ID: "label_invoices", Name: "Label invoice emails", Kind: connectors.TemplateAutomation,
				Description: "When an invoice arrives, label it and log it in a sheet.",
				Graph:       json.RawMessage(`{"version":1,"trigger":{"connector":"google_gmail","trigger":"new_message"},"nodes":[{"id":"label","type":"connector","connector":"google_gmail","object":"message","operation":"update","params":{"add_labels":["Invoices"]}},{"id":"row","type":"connector","connector":"google_sheets","object":"row","operation":"create"}],"edges":[{"from":"label","to":"row"}]}`)},
		},
		Notes: "gmail.modify is a restricted scope: public use needs Google verification and a CASA security assessment. " +
			"Separate from the mailbox capability; see the package documentation.",
	}
}

func (c *Connector) client(conn connectors.Connection) *rest.Client {
	return google.Client(c.o, conn, google.GmailHost, rps)
}

type header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// part is one MIME part of a message, as Gmail's full format nests them.
type part struct {
	MimeType string   `json:"mimeType"`
	Filename string   `json:"filename"`
	Headers  []header `json:"headers"`
	Body     struct {
		Size         int    `json:"size"`
		Data         string `json:"data"`
		AttachmentID string `json:"attachmentId"`
	} `json:"body"`
	Parts []part `json:"parts"`
}

type messageWire struct {
	ID       string   `json:"id"`
	ThreadID string   `json:"threadId"`
	Labels   []string `json:"labelIds"`
	Snippet  string   `json:"snippet"`
	Payload  part     `json:"payload"`
}

// attachmentPart is an attached file found in a message's parts. Gmail
// gives small files inline and large ones by an attachment id that changes
// each time the message is read, so a file is found by its part, never by a
// stored id.
type attachmentPart struct {
	filename, mimeType string
	size               int
	data, id           string
}

// contents walks a message's parts for its text and its attachments. Plain
// text is preferred; an HTML-only message is reduced to its text.
func (m messageWire) contents() (text string, files []attachmentPart) {
	var plain, html string
	var walk func(p part)
	walk = func(p part) {
		if p.Filename != "" && (p.Body.AttachmentID != "" || p.Body.Data != "") {
			files = append(files, attachmentPart{filename: p.Filename, mimeType: p.MimeType, size: p.Body.Size, data: p.Body.Data, id: p.Body.AttachmentID})
			return
		}
		switch {
		case p.MimeType == "text/plain" && plain == "" && p.Body.Data != "":
			plain = string(decodeData(p.Body.Data))
		case p.MimeType == "text/html" && html == "" && p.Body.Data != "":
			html = connectors.HTMLText(string(decodeData(p.Body.Data)))
		}
		for _, c := range p.Parts {
			walk(c)
		}
	}
	walk(m.Payload)
	if plain == "" {
		plain = html
	}
	return strings.TrimSpace(plain), files
}

// decodeData reads Gmail's base64url data, padded or not.
func decodeData(s string) []byte {
	if raw, err := base64.URLEncoding.DecodeString(s); err == nil {
		return raw
	}
	raw, _ := base64.RawURLEncoding.DecodeString(s)
	return raw
}

func (m messageWire) header(name string) string {
	for _, h := range m.Payload.Headers {
		if strings.EqualFold(h.Name, name) {
			return h.Value
		}
	}
	return ""
}

func labelsAny(labels []string) []any {
	out := make([]any, 0, len(labels))
	for _, l := range labels {
		out = append(out, l)
	}
	return out
}

// summary is a message as a look-up returns it: who, what, its text and
// the names of its files. The files' content is the attachment object's.
func (m messageWire) summary() map[string]any {
	text, files := m.contents()
	text = connectors.BodyText(text)
	names := make([]any, 0, len(files))
	for _, f := range files {
		names = append(names, f.filename)
	}
	return map[string]any{
		"message_id": m.ID, "thread_id": m.ThreadID, "from": m.header("From"), "to": m.header("To"), "cc": m.header("Cc"),
		"subject": m.header("Subject"), "date": m.header("Date"), "snippet": m.Snippet, "body_text": text,
		"attachment_names": names, "attachment_count": len(files),
		"labels": labelsAny(m.Labels), "rfc822_message_id": m.header("Message-ID"),
	}
}

// get reads a message's headers, or with full its whole content.
func (c *Connector) get(ctx context.Context, cl *rest.Client, id string, full bool) (messageWire, error) {
	var m messageWire
	q := url.Values{"format": {"metadata"}, "metadataHeaders": {"From", "To", "Cc", "Subject", "Date", "Message-ID", "References"}}
	if full {
		q = url.Values{"format": {"full"}}
	}
	_, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: base + "/messages/" + google.Seg(id), Query: q}, &m)
	return m, err
}

func (c *Connector) search(ctx context.Context, cl *rest.Client, q url.Values) ([]string, error) {
	var out struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: base + "/messages", Query: q}, &out); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out.Messages))
	for _, m := range out.Messages {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

type labelWire struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"`
}

func (c *Connector) labels(ctx context.Context, cl *rest.Client) ([]labelWire, error) {
	var out struct {
		Labels []labelWire `json:"labels"`
	}
	_, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: base + "/labels"}, &out)
	return out.Labels, err
}

// Metadata implements connectors.Connector.
func (c *Connector) Metadata(ctx context.Context, conn connectors.Connection, scope connectors.Scope) (connectors.Catalog, error) {
	switch scope.Level {
	case "label":
		labels, err := c.labels(ctx, c.client(conn))
		if err != nil {
			return connectors.Catalog{}, err
		}
		cat := connectors.Catalog{Level: "label"}
		for _, l := range labels {
			cat.Options = append(cat.Options, connectors.Option{ID: l.ID, Label: l.Name, Detail: l.Type})
		}
		return cat, nil
	case "":
		var cat connectors.Catalog
		for _, o := range c.m.Objects {
			cat.Objects = append(cat.Objects, connectors.ObjectMeta{Name: o.Name, Label: o.Label, Fields: o.Fields})
		}
		return cat, nil
	}
	return connectors.Catalog{}, connectors.Errorf(connectors.CodeBadInput, "Unknown scope level %q.", scope.Level)
}

// Do implements connectors.Connector.
func (c *Connector) Do(ctx context.Context, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	cl := c.client(conn)
	switch req.Object + "." + req.Operation {
	case "message.lookup":
		return c.lookup(ctx, cl, req.Params)
	case "message.create":
		return c.send(ctx, cl, conn, req)
	case "message.update":
		return c.relabel(ctx, cl, conn, req)
	case "attachment.lookup":
		return c.readAttachments(ctx, cl, req.Params)
	case "label.lookup":
		labels, err := c.labels(ctx, cl)
		if err != nil {
			return connectors.Response{}, err
		}
		list := make([]any, 0, len(labels))
		for _, l := range labels {
			list = append(list, map[string]any{"id": l.ID, "name": l.Name, "type": l.Type})
		}
		return connectors.Response{Output: map[string]any{"labels": list, "count": len(list)}}, nil
	case "label.create":
		return c.createLabel(ctx, cl, conn, req)
	}
	return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Gmail cannot %s a %s.", req.Operation, req.Object)
}

func (c *Connector) lookup(ctx context.Context, cl *rest.Client, params map[string]any) (connectors.Response, error) {
	if id := connectors.Str(params, "message_id"); id != "" {
		m, err := c.get(ctx, cl, id, true)
		if err != nil {
			return connectors.Response{}, err
		}
		// One message is still a list of one: a message's own lists
		// (labels, attachment names) must not be read as the records.
		return connectors.Response{Output: map[string]any{"messages": []any{m.summary()}, "count": 1}}, nil
	}
	limit, ok, err := connectors.Int(params, "limit")
	if err != nil {
		return connectors.Response{}, err
	}
	if !ok || limit == 0 || limit > maxLookup {
		limit = maxLookup
	}
	q := url.Values{"maxResults": {strconv.Itoa(limit)}}
	if s := connectors.Str(params, "query"); s != "" {
		q.Set("q", s)
	}
	if l := connectors.Str(params, "label"); l != "" {
		q.Set("labelIds", l)
	}
	ids, err := c.search(ctx, cl, q)
	if err != nil {
		return connectors.Response{}, err
	}
	list := make([]any, 0, len(ids))
	for _, id := range ids[:min(limit, len(ids))] {
		m, err := c.get(ctx, cl, id, true)
		if err != nil {
			return connectors.Response{}, err
		}
		list = append(list, m.summary())
	}
	return connectors.Response{Output: map[string]any{"messages": list, "count": len(list)}}, nil
}

// readAttachments reads a message's attached files with their content,
// optionally only those whose name contains filename.
func (c *Connector) readAttachments(ctx context.Context, cl *rest.Client, params map[string]any) (connectors.Response, error) {
	id, err := connectors.Need(params, "message_id", "The message")
	if err != nil {
		return connectors.Response{}, err
	}
	m, err := c.get(ctx, cl, id, true)
	if err != nil {
		return connectors.Response{}, err
	}
	want := strings.ToLower(strings.TrimSpace(connectors.Str(params, "filename")))
	_, files := m.contents()
	list := make([]any, 0, len(files))
	total := 0
	for _, f := range files {
		if want != "" && !strings.Contains(strings.ToLower(f.filename), want) {
			continue
		}
		data := f.data
		if data == "" {
			var a struct {
				Data string `json:"data"`
			}
			if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: base + "/messages/" + google.Seg(id) + "/attachments/" + google.Seg(f.id)}, &a); err != nil {
				return connectors.Response{}, err
			}
			data = a.Data
		}
		raw := decodeData(data)
		if total += len(raw); total > connectors.MaxAttachmentBytes {
			return connectors.Response{}, connectors.Errorf(connectors.CodeRejected,
				"The attachments come to more than %d MB, more than Shadway reads at once. Read them one at a time by file name.", connectors.MaxAttachmentBytes>>20)
		}
		mimeType := f.mimeType
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		list = append(list, map[string]any{
			"message_id": m.ID, "filename": f.filename, "mime_type": mimeType, "size": len(raw),
			"content_base64": base64.StdEncoding.EncodeToString(raw),
		})
	}
	return connectors.Response{Output: map[string]any{"attachments": list, "count": len(list)}}, nil
}

func addressList(params map[string]any, key string) (string, error) {
	list := connectors.List(params, key)
	if len(list) == 0 {
		return "", nil
	}
	addrs, err := mail.ParseAddressList(strings.Join(list, ", "))
	if err != nil {
		return "", connectors.Errorf(connectors.CodeBadInput, "The %s addresses are not valid.", key)
	}
	parts := make([]string, 0, len(addrs))
	for _, a := range addrs {
		parts = append(parts, a.String())
	}
	return strings.Join(parts, ", "), nil
}

// draft is a message to send. inReplyTo is the Message-ID it answers,
// empty for a new conversation.
type draft struct {
	to, cc, subject, body, bodyType, messageID, inReplyTo string
	files                                                 []connectors.MailFile
}

// rfc822 builds the message. Header values are validated or encoded, so a
// parameter cannot inject headers. With files it is multipart/mixed, the
// boundary derived from the Message-ID so a replay builds the same bytes.
func rfc822(d draft) []byte {
	var b strings.Builder
	b.WriteString("To: " + d.to + "\r\n")
	if d.cc != "" {
		b.WriteString("Cc: " + d.cc + "\r\n")
	}
	b.WriteString("Subject: " + mime.QEncoding.Encode("utf-8", d.subject) + "\r\n")
	b.WriteString("Message-ID: " + d.messageID + "\r\n")
	if d.inReplyTo != "" {
		b.WriteString("In-Reply-To: " + d.inReplyTo + "\r\n")
		b.WriteString("References: " + d.inReplyTo + "\r\n")
	}
	b.WriteString("MIME-Version: 1.0\r\n")
	text := "Content-Type: text/" + d.bodyType + "; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n" + wrap76([]byte(d.body))
	if len(d.files) == 0 {
		b.WriteString(text)
		return []byte(b.String())
	}
	boundary := "sw-" + strings.TrimPrefix(strings.SplitN(d.messageID, "@", 2)[0], "<")
	b.WriteString("Content-Type: multipart/mixed; boundary=\"" + boundary + "\"\r\n\r\n")
	b.WriteString("--" + boundary + "\r\n" + text)
	for _, f := range d.files {
		b.WriteString("--" + boundary + "\r\n")
		b.WriteString("Content-Type: " + mime.FormatMediaType(f.MimeType, map[string]string{"name": f.Name}) + "\r\n")
		b.WriteString("Content-Disposition: " + mime.FormatMediaType("attachment", map[string]string{"filename": f.Name}) + "\r\n")
		b.WriteString("Content-Transfer-Encoding: base64\r\n\r\n" + wrap76(f.Data))
	}
	b.WriteString("--" + boundary + "--\r\n")
	return []byte(b.String())
}

// wrap76 is data base64-encoded in lines of 76, as MIME requires.
func wrap76(data []byte) string {
	enc := base64.StdEncoding.EncodeToString(data)
	var b strings.Builder
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\r\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\r\n")
	return b.String()
}

// replyTo reads what a reply in a thread needs: the Message-ID of the
// thread's newest message and its subject.
func (c *Connector) replyTo(ctx context.Context, cl *rest.Client, threadID string) (messageID, subject string, err error) {
	var t struct {
		Messages []messageWire `json:"messages"`
	}
	q := url.Values{"format": {"metadata"}, "metadataHeaders": {"Message-ID", "Subject"}}
	if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: base + "/threads/" + google.Seg(threadID), Query: q}, &t); err != nil {
		return "", "", err
	}
	if len(t.Messages) == 0 {
		return "", "", connectors.Errorf(connectors.CodeNotFound, "The thread has no messages.")
	}
	last := t.Messages[len(t.Messages)-1]
	return last.header("Message-ID"), last.header("Subject"), nil
}

func (c *Connector) send(ctx context.Context, cl *rest.Client, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	to, err := addressList(req.Params, "to")
	if err != nil {
		return connectors.Response{}, err
	}
	if to == "" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Give at least one recipient.")
	}
	cc, err := addressList(req.Params, "cc")
	if err != nil {
		return connectors.Response{}, err
	}
	subject := strings.NewReplacer("\r", " ", "\n", " ").Replace(connectors.Str(req.Params, "subject"))
	bodyType := connectors.Str(req.Params, "body_type")
	if bodyType == "" {
		bodyType = "plain"
	}
	if bodyType == "text" {
		bodyType = "plain"
	}
	if bodyType != "plain" && bodyType != "html" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "body_type must be text or html.")
	}
	if req.IdempotencyKey == "" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "An idempotency key is required for a change.")
	}
	files, err := connectors.MailFiles(req.Params, "attachments")
	if err != nil {
		return connectors.Response{}, err
	}
	// A reply goes into its thread, answering the thread's newest message,
	// under "Re:" its subject when no subject is given.
	threadID := connectors.Str(req.Params, "thread_id")
	var inReplyTo string
	if threadID != "" {
		last, threadSubject, err := c.replyTo(ctx, cl, threadID)
		if err != nil {
			return connectors.Response{}, err
		}
		inReplyTo = last
		if subject == "" {
			subject = threadSubject
			if !strings.HasPrefix(strings.ToLower(subject), "re:") {
				subject = "Re: " + subject
			}
		}
	}
	messageID := "<" + connectors.Marker(conn, req.IdempotencyKey) + "@" + messageIDDomain + ">"
	probe := func(ctx context.Context) (map[string]any, bool, error) {
		ids, err := c.search(ctx, cl, url.Values{"q": {"rfc822msgid:" + messageID}, "includeSpamTrash": {"true"}})
		if err != nil || len(ids) == 0 {
			return nil, false, err
		}
		m, err := c.get(ctx, cl, ids[0], false)
		if err != nil {
			return nil, false, err
		}
		return sentOut(m.ID, m.ThreadID, messageID, subject), true, nil
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		raw := base64.URLEncoding.EncodeToString(rfc822(draft{
			to: to, cc: cc, subject: subject, body: connectors.Str(req.Params, "body"), bodyType: bodyType,
			messageID: messageID, inReplyTo: inReplyTo, files: files,
		}))
		send := map[string]any{"raw": raw}
		if threadID != "" {
			send["threadId"] = threadID
		}
		var out struct {
			ID       string `json:"id"`
			ThreadID string `json:"threadId"`
		}
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: base + "/messages/send", JSON: send}, &out); err != nil {
			return nil, err
		}
		return sentOut(out.ID, out.ThreadID, messageID, subject), nil
	})
}

func sentOut(id, thread, messageID, subject string) map[string]any {
	return map[string]any{"message_id": id, "thread_id": thread, "rfc822_message_id": messageID, "subject": subject}
}

// resolveLabels maps label names to ids; ids pass through.
func (c *Connector) resolveLabels(ctx context.Context, cl *rest.Client, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	labels, err := c.labels(ctx, cl)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		id := ""
		for _, l := range labels {
			if l.ID == n || strings.EqualFold(l.Name, n) {
				id = l.ID
				break
			}
		}
		if id == "" {
			return nil, connectors.Errorf(connectors.CodeBadInput, "There is no label named %q.", n)
		}
		out = append(out, id)
	}
	return out, nil
}

func (c *Connector) relabel(ctx context.Context, cl *rest.Client, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	id, err := connectors.Need(req.Params, "message_id", "The message")
	if err != nil {
		return connectors.Response{}, err
	}
	add, err := c.resolveLabels(ctx, cl, connectors.List(req.Params, "add_labels"))
	if err != nil {
		return connectors.Response{}, err
	}
	remove, err := c.resolveLabels(ctx, cl, connectors.List(req.Params, "remove_labels"))
	if err != nil {
		return connectors.Response{}, err
	}
	if len(add) == 0 && len(remove) == 0 {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Give labels to add or remove.")
	}
	out := func(m messageWire) map[string]any {
		return map[string]any{"message_id": m.ID, "thread_id": m.ThreadID, "labels": labelsAny(m.Labels)}
	}
	probe := func(ctx context.Context) (map[string]any, bool, error) {
		m, err := c.get(ctx, cl, id, false)
		if err != nil {
			return nil, false, err
		}
		if labeled(m.Labels, add, remove) {
			return out(m), true, nil
		}
		return nil, false, nil
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		var m messageWire
		body := map[string]any{"addLabelIds": add, "removeLabelIds": remove}
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: base + "/messages/" + google.Seg(id) + "/modify", JSON: body, Safe: true}, &m); err != nil {
			return nil, err
		}
		return out(m), nil
	})
}

func labeled(have, add, remove []string) bool {
	set := make(map[string]bool, len(have))
	for _, l := range have {
		set[l] = true
	}
	for _, l := range add {
		if !set[l] {
			return false
		}
	}
	for _, l := range remove {
		if set[l] {
			return false
		}
	}
	return true
}

func (c *Connector) createLabel(ctx context.Context, cl *rest.Client, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	name, err := connectors.Need(req.Params, "name", "The label name")
	if err != nil {
		return connectors.Response{}, err
	}
	existing := func(ctx context.Context) (map[string]any, bool, error) {
		labels, err := c.labels(ctx, cl)
		if err != nil {
			return nil, false, err
		}
		for _, l := range labels {
			if strings.EqualFold(l.Name, name) {
				return map[string]any{"id": l.ID, "name": l.Name}, true, nil
			}
		}
		return nil, false, nil
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, existing, func(ctx context.Context) (map[string]any, error) {
		if found, ok, err := existing(ctx); err != nil || ok {
			return found, err
		}
		var l labelWire
		body := map[string]any{"name": name, "labelListVisibility": "labelShow", "messageListVisibility": "show"}
		resp, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: base + "/labels", JSON: body, Accept: []int{http.StatusConflict}}, &l)
		if err != nil {
			return nil, err
		}
		if resp.Status == http.StatusConflict {
			found, ok, err := existing(ctx)
			if err != nil || !ok {
				return nil, connectors.Errorf(connectors.CodeRejected, "A label named %q already exists.", name)
			}
			return found, nil
		}
		return map[string]any{"id": l.ID, "name": l.Name}, nil
	})
}

// Verify implements connectors.Connector.
func (c *Connector) Verify(ctx context.Context, conn connectors.Connection, req connectors.Request, prior connectors.Response) (connectors.Observation, error) {
	cl := c.client(conn)
	switch req.Object + "." + req.Operation {
	case "message.create":
		messageID := connectors.Str(prior.Output, "rfc822_message_id")
		ids, err := c.search(ctx, cl, url.Values{"q": {"rfc822msgid:" + messageID}, "includeSpamTrash": {"true"}})
		if err != nil || len(ids) == 0 {
			return connectors.Observation{}, err
		}
		m, err := c.get(ctx, cl, ids[0], false)
		if err != nil {
			return connectors.Observation{}, err
		}
		// A reply with no subject was sent under "Re:" its thread's; the
		// subject sent is what the send returned.
		subject := connectors.Str(prior.Output, "subject")
		if subject == "" {
			subject = strings.NewReplacer("\r", " ", "\n", " ").Replace(connectors.Str(req.Params, "subject"))
		}
		var mm []string
		if dec, err := new(mime.WordDecoder).DecodeHeader(m.header("Subject")); err != nil || dec != subject {
			mm = append(mm, "subject")
		}
		return connectors.Observation{Found: true, Matches: len(mm) == 0, Mismatches: mm, Output: sentOut(m.ID, m.ThreadID, messageID, subject)}, nil
	case "message.update":
		m, err := c.get(ctx, cl, connectors.Str(req.Params, "message_id"), false)
		if connectors.CodeOf(err) == connectors.CodeNotFound {
			return connectors.Observation{}, nil
		}
		if err != nil {
			return connectors.Observation{}, err
		}
		add, err := c.resolveLabels(ctx, cl, connectors.List(req.Params, "add_labels"))
		if err != nil {
			return connectors.Observation{}, err
		}
		remove, err := c.resolveLabels(ctx, cl, connectors.List(req.Params, "remove_labels"))
		if err != nil {
			return connectors.Observation{}, err
		}
		ok := labeled(m.Labels, add, remove)
		obs := connectors.Observation{Found: true, Matches: ok, Output: map[string]any{"message_id": m.ID, "labels": labelsAny(m.Labels)}}
		if !ok {
			obs.Mismatches = []string{"labels"}
		}
		return obs, nil
	case "label.create":
		labels, err := c.labels(ctx, cl)
		if err != nil {
			return connectors.Observation{}, err
		}
		for _, l := range labels {
			if l.ID == connectors.Str(prior.Output, "id") {
				match := strings.EqualFold(l.Name, connectors.Str(req.Params, "name"))
				obs := connectors.Observation{Found: true, Matches: match, Output: map[string]any{"id": l.ID, "name": l.Name}}
				if !match {
					obs.Mismatches = []string{"name"}
				}
				return obs, nil
			}
		}
		return connectors.Observation{}, nil
	}
	return connectors.Observation{}, connectors.Errorf(connectors.CodeBadInput, "Gmail cannot verify a %s %s.", req.Object, req.Operation)
}

// Poll implements connectors.Poller for new_message from the history id.
func (c *Connector) Poll(ctx context.Context, conn connectors.Connection, w connectors.Watch, cursor string) (connectors.PollResult, error) {
	cl := c.client(conn)
	baseline := func() (connectors.PollResult, error) {
		var p struct {
			HistoryID string `json:"historyId"`
		}
		_, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: base + "/profile"}, &p)
		return connectors.PollResult{Cursor: p.HistoryID}, err
	}
	if cursor == "" {
		return baseline()
	}
	var out struct {
		History []struct {
			Added []struct {
				Message struct {
					ID       string   `json:"id"`
					ThreadID string   `json:"threadId"`
					Labels   []string `json:"labelIds"`
				} `json:"message"`
			} `json:"messagesAdded"`
		} `json:"history"`
		HistoryID string `json:"historyId"`
		Next      string `json:"nextPageToken"`
	}
	q := url.Values{"startHistoryId": {cursor}, "historyTypes": {"messageAdded"}, "labelId": {"INBOX"}, "maxResults": {"100"}}
	_, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: base + "/history", Query: q}, &out)
	if connectors.CodeOf(err) == connectors.CodeNotFound {
		// History older than Gmail keeps: take a new baseline.
		return baseline()
	}
	if err != nil {
		return connectors.PollResult{}, err
	}
	res := connectors.PollResult{Cursor: out.HistoryID}
	for _, h := range out.History {
		for _, a := range h.Added {
			if len(res.Events) == 100 {
				break
			}
			res.Events = append(res.Events, connectors.TriggerEvent{
				Trigger: w.Trigger, ItemID: a.Message.ID, Key: "msg:" + a.Message.ID,
				Data: map[string]any{"message_id": a.Message.ID, "thread_id": a.Message.ThreadID, "labels": labelsAny(a.Message.Labels)},
			})
		}
	}
	return res, nil
}

// Test implements connectors.Tester.
func (c *Connector) Test(ctx context.Context, conn connectors.Connection) (connectors.TestResult, error) {
	return google.Test(ctx, c.client(conn), base+"/profile", "Can't read your Gmail. Grant access to read and label mail.")
}
