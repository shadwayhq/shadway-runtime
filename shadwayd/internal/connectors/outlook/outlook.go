// Package outlook is the Outlook connector: mail and calendar in Microsoft
// 365 through Microsoft Graph, as nodes in actions and automations.
//
// Relationship to the mailbox capability. The mailbox capability
// (providers/mailbox, connected through the auth broker today) is how an
// agent sends and replies from a connected inbox during a job, with inbound
// replies waking the job. This connector is separate: it gives a recipe
// deterministic mail and calendar nodes (look up messages, send one, mark
// or categorize one, read and write events, check free/busy) and triggers
// for automations. The two share nothing at runtime; a workspace may connect
// the same account to both. Sends from either are judged by the gateway the
// same way, because each send is an effect proposal with the recipient role.
//
// Objects. message: look up (a folder, a search, or one message by id, with
// its text and its attachments' names), send (create: new, or a reply to a
// message, with attachments), update (read state and categories).
// attachment: look up a message's files with their content. event: look up,
// create, update. Extra operation: free_busy.
//
// Idempotency.
//   - Sending is lookup_before_create: the draft carries a single-value
//     extended property holding the marker, and a replay searches every
//     folder for it; a sent message is adopted, an unsent draft is sent.
//   - Creating an event uses Graph's transactionId (external_id), which
//     Graph dedupes.
//   - Updates set target values and are natural.
//
// Triggers. new_message (the inbox) and event_changed (the calendar), each a
// Graph change notification that nudges a delta query; the delta query is
// also the backstop.
package outlook

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/msgraph"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/rest"
)

// ID is the connector id.
const ID = "microsoft_outlook"

// markerProperty is the MAPI named property that carries a send's marker. The
// GUID is Shadway's own property-set namespace.
const markerProperty = "String {3f8b1c2e-7d4a-4f6b-9e21-5c0a8d7e6b41} Name ShadwayIdempotencyMarker"

// Connector is the Outlook adapter.
type Connector struct {
	o msgraph.Options
	m connectors.Manifest
}

var (
	_ connectors.Connector  = (*Connector)(nil)
	_ connectors.Poller     = (*Connector)(nil)
	_ connectors.Subscriber = (*Connector)(nil)
	_ connectors.Tester     = (*Connector)(nil)
)

// New returns the adapter.
func New(o msgraph.Options) *Connector { return &Connector{o: o, m: manifest(o)} }

// Manifest implements connectors.Connector.
func (c *Connector) Manifest() connectors.Manifest { return c.m }

func fld(key, label string, typ connectors.FieldType, role string, ops ...string) connectors.Field {
	return connectors.Field{Key: key, Label: label, Type: typ, Role: role, Operations: ops}
}

func ro(key, label string, typ connectors.FieldType, role string) connectors.Field {
	return connectors.Field{Key: key, Label: label, Type: typ, Role: role, ReadOnly: true}
}

func manifest(o msgraph.Options) connectors.Manifest {
	lookup, create, update := connectors.OpLookup, connectors.OpCreate, connectors.OpUpdate
	return connectors.Manifest{
		ID: ID, Name: "Outlook", Domain: msgraph.Domain, Family: msgraph.Family, Status: connectors.StatusAvailable,
		Description: "Read and send mail and manage calendar events in Microsoft 365.",
		Auth: msgraph.Auth(o, []connectors.OAuthScope{
			{Name: "Mail.ReadWrite", Purpose: "Read your mail and mark or categorize messages."},
			{Name: "Mail.Send", Purpose: "Send mail as you."},
			{Name: "Calendars.ReadWrite", Purpose: "Read and change your calendar events."},
		}, false, "outlook"),
		Scopes: []connectors.ScopeLevel{
			{Key: "folder", Label: "Mail folder", Optional: true},
			{Key: "calendar", Label: "Calendar", Optional: true},
		},
		Metadata: connectors.MetadataSource{Kind: connectors.MetadataEndpoint, Description: "Mail folders and calendars are listed live; message and event fields are fixed."},
		Objects: []connectors.Object{
			{
				Name: "message", Label: "Email", Operations: []string{lookup, create, update},
				Fields: []connectors.Field{
					connectors.Location(fld("folder", "Folder", connectors.TypeString, connectors.RoleNone, lookup)),
					fld("query", "Search", connectors.TypeString, connectors.RoleFreeText, lookup),
					fld("unread_only", "Unread only", connectors.TypeBoolean, connectors.RoleNone, lookup),
					fld("limit", "Limit", connectors.TypeInteger, connectors.RoleNone, lookup),
					fld("to", "To", connectors.TypeList, connectors.RoleRecipient, create),
					fld("cc", "Cc", connectors.TypeList, connectors.RoleRecipient, create),
					fld("subject", "Subject", connectors.TypeString, connectors.RoleFreeText, create),
					fld("body", "Body", connectors.TypeString, connectors.RoleFreeText, create),
					fld("body_type", "Body format", connectors.TypeString, connectors.RoleNone, create),
					// A reply answers this message in its conversation, to its
					// sender unless to says otherwise.
					connectors.Location(fld("reply_to", "Reply to message", connectors.TypeString, connectors.RoleRecord, create)),
					// Each attachment is a record with filename, mime_type and
					// content_base64: an attachment look-up's records forward as
					// they are.
					connectors.Describe(connectors.FileList(fld("attachments", "Attachments", connectors.TypeList, connectors.RoleNone, create)),
						"Files to attach: the records of an attachment look-up, or of a file look-up made with its content."),
					connectors.Location(fld("message_id", "Message", connectors.TypeString, connectors.RoleRecord, lookup, update)),
					fld("is_read", "Read", connectors.TypeBoolean, connectors.RoleNone, update),
					fld("categories", "Categories", connectors.TypeList, connectors.RoleNone, update),
					ro("internet_message_id", "Internet message ID", connectors.TypeString, connectors.RoleRecord),
					ro("conversation_id", "Conversation", connectors.TypeString, connectors.RoleRecord),
					ro("from", "From", connectors.TypeEmail, connectors.RoleRecipient),
					ro("received_at", "Received", connectors.TypeDateTime, connectors.RoleNone),
					ro("preview", "Preview", connectors.TypeString, connectors.RoleFreeText),
					ro("body_text", "Text", connectors.TypeString, connectors.RoleFreeText),
					ro("attachment_names", "Attachment names", connectors.TypeList, connectors.RoleNone),
					ro("attachment_count", "Attachments", connectors.TypeInteger, connectors.RoleNone),
					ro("web_link", "Link", connectors.TypeURL, connectors.RoleNone),
					ro("messages", "Messages", connectors.TypeList, connectors.RoleNone),
					ro("count", "Count", connectors.TypeInteger, connectors.RoleNone),
				},
				Idempotency: connectors.Idempotency{Strategy: connectors.IdempotencyLookupBeforeCreate, Marker: "single-value extended property " + markerProperty,
					Notes: "The draft carries the marker; a replay searches all folders for it, adopts a sent message and sends an unsent draft. Updates are natural."},
				Effects: map[string]connectors.EffectType{connectors.OpCreate: connectors.EffectSend, connectors.OpUpdate: connectors.EffectModify},
				Verify: map[string]connectors.VerifyTemplate{
					create: {Operation: lookup, By: "internet_message_id", Compare: []string{"subject", "to"}, Notes: "Finds the sent message by its marker."},
					update: {Operation: lookup, By: "message_id", Compare: []string{"is_read", "categories"}},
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
				Name: "event", Label: "Calendar event", Operations: []string{lookup, create, update},
				Fields: []connectors.Field{
					connectors.CalendarField(fld("calendar_id", "Calendar", connectors.TypeString, connectors.RoleNone, lookup, create)),
					connectors.Location(fld("event_id", "Event", connectors.TypeString, connectors.RoleRecord, lookup, update)),
					connectors.EventStart(fld("start", "Start", connectors.TypeDateTime, connectors.RoleRecord)),
					fld("end", "End", connectors.TypeDateTime, connectors.RoleRecord),
					connectors.EventZone(fld("time_zone", "Time zone", connectors.TypeString, connectors.RoleNone, create, update)),
					fld("subject", "Title", connectors.TypeString, connectors.RoleFreeText),
					fld("location", "Location", connectors.TypeString, connectors.RoleFreeText, create, update),
					fld("body", "Description", connectors.TypeString, connectors.RoleFreeText, create, update),
					fld("attendees", "Attendees", connectors.TypeList, connectors.RoleRecipient, create, update),
					ro("id", "ID", connectors.TypeString, connectors.RoleRecord),
					ro("web_link", "Link", connectors.TypeURL, connectors.RoleNone),
					ro("events", "Events", connectors.TypeList, connectors.RoleNone),
					ro("count", "Count", connectors.TypeInteger, connectors.RoleNone),
				},
				Idempotency: connectors.Idempotency{Strategy: connectors.IdempotencyExternalID, Marker: "transactionId",
					Notes: "A new event carries a transactionId derived from the idempotency key; Graph does not create a second event with the same one. Updates are natural."},
				Effects: map[string]connectors.EffectType{connectors.OpCreate: connectors.EffectCreate, connectors.OpUpdate: connectors.EffectModify},
				Verify: map[string]connectors.VerifyTemplate{
					create: {Operation: lookup, By: "id", Compare: []string{"subject", "start", "end"}},
					update: {Operation: lookup, By: "id", Compare: []string{"subject", "start", "end"}},
				},
			},
		},
		Operations: []connectors.Operation{{
			Name: "free_busy", Label: "Check free/busy", Method: http.MethodPost, Path: "/me/calendar/getSchedule", Idempotent: true, Effect: connectors.EffectRead,
			Description: "Returns busy intervals for people between two times.",
			Fields: []connectors.Field{
				fld("schedules", "People", connectors.TypeList, connectors.RoleRecipient),
				fld("start", "From", connectors.TypeDateTime, connectors.RoleNone),
				fld("end", "Until", connectors.TypeDateTime, connectors.RoleNone),
			},
		}},
		Triggers: []connectors.Trigger{
			{
				Key: "new_message", Label: "New email in the inbox", Object: "message", Kind: connectors.TriggerWebhook,
				Description: "Fires once for each message that arrives in the inbox.",
				Webhook: &connectors.WebhookSpec{
					Subscribe:    "Graph change notification on me/mailFolders('inbox')/messages (changeType created).",
					Verification: "Validation token handshake at subscribe; clientState on every notification.",
					// Outlook message subscriptions last at most 10,080 minutes.
					MaxLifetimeMinutes: 10000, RenewBeforeMinutes: 1440,
				},
				Poll: connectors.PollSpec{Cursor: "inbox delta link", PageSize: 100, IntervalSeconds: 600},
			},
			{
				Key: "event_changed", Label: "Calendar event added or changed", Object: "event", Kind: connectors.TriggerWebhook,
				Description: "Fires for each new or changed event in the next year.",
				Webhook: &connectors.WebhookSpec{
					Subscribe:          "Graph change notification on me/events (changeType created,updated).",
					Verification:       "Validation token handshake at subscribe; clientState on every notification.",
					MaxLifetimeMinutes: 10000, RenewBeforeMinutes: 1440,
				},
				Poll: connectors.PollSpec{Cursor: "calendar view delta link", PageSize: 100, IntervalSeconds: 900},
			},
		},
		Limits: msgraph.Limits(),
		Errors: msgraph.ErrorRules(),
		Tools: []connectors.Tool{
			{Name: "outlook.search", Object: "message", Operation: connectors.OpLookup, Description: "Search the mailbox for emails."},
			{Name: "outlook.send", Object: "message", Operation: connectors.OpCreate, Description: "Send an email."},
			{Name: "outlook.update_message", Object: "message", Operation: connectors.OpUpdate, Description: "Mark an email read or change its categories."},
			{Name: "outlook.find_events", Object: "event", Operation: connectors.OpLookup, Description: "Find calendar events in a time range."},
			{Name: "outlook.create_event", Object: "event", Operation: connectors.OpCreate, Description: "Create a calendar event and invite its attendees."},
			{Name: "outlook.update_event", Object: "event", Operation: connectors.OpUpdate, Description: "Change a calendar event."},
			{Name: "outlook.free_busy", Operation: connectors.OpCall, Call: "free_busy", Description: "Check when people are free or busy."},
		},
		Templates: []connectors.Template{
			{ID: "send_status_email", Name: "Email a status update", Kind: connectors.TemplateAction,
				Description: "Sends a short email from your Outlook account.",
				Graph:       json.RawMessage(`{"version":1,"nodes":[{"id":"send","type":"connector","connector":"microsoft_outlook","object":"message","operation":"create","params":{"to":"{{input.to}}","subject":"{{input.subject}}","body":"{{input.body}}"}},{"id":"verify","type":"verify","of":"send"}],"edges":[{"from":"send","to":"verify"}]}`)},
			{ID: "po_email_intake", Name: "Handle purchase orders by email", Kind: connectors.TemplateAutomation,
				Description: "When an email with a purchase order arrives, file it and log it in a tracker.",
				Graph:       json.RawMessage(`{"version":1,"trigger":{"connector":"microsoft_outlook","trigger":"new_message"},"nodes":[{"id":"check","type":"if","condition":"{{trigger.subject}} contains 'PO'"},{"id":"file","type":"connector","connector":"microsoft_sharepoint","object":"file","operation":"create"},{"id":"row","type":"connector","connector":"microsoft_excel","object":"row","operation":"create"}],"edges":[{"from":"check","to":"file"},{"from":"file","to":"row"}]}`)},
		},
		Notes: "Separate from the mailbox capability (agent send/reply with inbound wake); see the package documentation. " +
			"A send is asynchronous in Exchange: for a few seconds after a crash mid-send the message may still look like a draft, and a replay then " +
			"sends the draft, which Exchange refuses if it is already on its way.",
	}
}

func (c *Connector) client(conn connectors.Connection) *rest.Client { return msgraph.Client(c.o, conn) }

type address struct {
	Email struct {
		Address string `json:"address"`
		Name    string `json:"name,omitempty"`
	} `json:"emailAddress"`
}

func addresses(list []string) []address {
	out := make([]address, 0, len(list))
	for _, a := range list {
		var ad address
		ad.Email.Address = a
		out = append(out, ad)
	}
	return out
}

func plain(list []address) []any {
	out := make([]any, 0, len(list))
	for _, a := range list {
		out = append(out, a.Email.Address)
	}
	return out
}

type messageWire struct {
	ID               string    `json:"id"`
	InternetID       string    `json:"internetMessageId"`
	ConversationID   string    `json:"conversationId"`
	Subject          string    `json:"subject"`
	IsDraft          bool      `json:"isDraft"`
	IsRead           bool      `json:"isRead"`
	Preview          string    `json:"bodyPreview"`
	Body             *bodyWire `json:"body"`
	To               []address `json:"toRecipients"`
	Cc               []address `json:"ccRecipients"`
	From             address   `json:"from"`
	Categories       []string  `json:"categories"`
	HasAttachments   bool      `json:"hasAttachments"`
	ReceivedDateTime string    `json:"receivedDateTime"`
	WebLink          string    `json:"webLink"`
	Removed          *struct{} `json:"@removed"`
}

type bodyWire struct {
	ContentType string `json:"contentType"`
	Content     string `json:"content"`
}

// text is the message's body as plain text.
func (m messageWire) text() string {
	if m.Body == nil {
		return m.Preview
	}
	if strings.EqualFold(m.Body.ContentType, "html") {
		return connectors.HTMLText(m.Body.Content)
	}
	return m.Body.Content
}

// summary is a message as a look-up returns it. names are its files'
// names; their content is the attachment object's.
func (m messageWire) summary(names []string) map[string]any {
	cats := make([]any, 0, len(m.Categories))
	for _, cat := range m.Categories {
		cats = append(cats, cat)
	}
	files := make([]any, 0, len(names))
	for _, n := range names {
		files = append(files, n)
	}
	return map[string]any{
		"message_id": m.ID, "internet_message_id": m.InternetID, "conversation_id": m.ConversationID,
		"subject": m.Subject, "from": m.From.Email.Address, "to": plain(m.To), "cc": plain(m.Cc),
		"preview": m.Preview, "body_text": connectors.BodyText(m.text()), "is_read": m.IsRead, "categories": cats,
		"attachment_names": files, "attachment_count": len(files),
		"received_at": m.ReceivedDateTime, "web_link": m.WebLink,
	}
}

const messageSelect = "id,internetMessageId,conversationId,subject,isDraft,isRead,bodyPreview,body,toRecipients,ccRecipients,from,categories,hasAttachments,receivedDateTime,webLink"

// Metadata implements connectors.Connector.
func (c *Connector) Metadata(ctx context.Context, conn connectors.Connection, scope connectors.Scope) (connectors.Catalog, error) {
	cl := c.client(conn)
	switch scope.Level {
	case "folder":
		var out struct {
			Value []struct {
				ID   string `json:"id"`
				Name string `json:"displayName"`
			} `json:"value"`
		}
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/me/mailFolders"}, &out); err != nil {
			return connectors.Catalog{}, err
		}
		cat := connectors.Catalog{Level: "folder"}
		for _, f := range out.Value {
			cat.Options = append(cat.Options, connectors.Option{ID: f.ID, Label: f.Name})
		}
		return cat, nil
	case "calendar":
		var out struct {
			Value []struct {
				ID    string `json:"id"`
				Name  string `json:"name"`
				Owner struct {
					Address string `json:"address"`
				} `json:"owner"`
			} `json:"value"`
		}
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/me/calendars"}, &out); err != nil {
			return connectors.Catalog{}, err
		}
		cat := connectors.Catalog{Level: "calendar"}
		for _, cal := range out.Value {
			cat.Options = append(cat.Options, connectors.Option{ID: cal.ID, Label: cal.Name, Detail: cal.Owner.Address})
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
		return c.lookupMessages(ctx, cl, req.Params)
	case "message.create":
		return c.send(ctx, cl, conn, req)
	case "message.update":
		return c.updateMessage(ctx, cl, conn, req)
	case "attachment.lookup":
		return c.readAttachments(ctx, cl, req.Params)
	case "event.lookup":
		return c.lookupEvents(ctx, cl, req.Params)
	case "event.create":
		return c.createEvent(ctx, cl, conn, req)
	case "event.update":
		return c.updateEvent(ctx, cl, conn, req)
	case "event.call":
		if connectors.Str(req.Params, "operation") == "free_busy" {
			return c.freeBusy(ctx, cl, req.Params)
		}
	}
	return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Outlook cannot %s a %s.", req.Operation, req.Object)
}

// attachmentWire is one of a message's attachments. Only file attachments
// carry content; attached messages and cloud links are skipped.
type attachmentWire struct {
	Type         string `json:"@odata.type"`
	ID           string `json:"id"`
	Name         string `json:"name"`
	ContentType  string `json:"contentType"`
	Size         int    `json:"size"`
	ContentBytes string `json:"contentBytes"`
}

const fileAttachment = "#microsoft.graph.fileAttachment"

func (c *Connector) attachments(ctx context.Context, cl *rest.Client, messageID string, content bool) ([]attachmentWire, error) {
	q := url.Values{"$select": {"id,name,contentType,size"}}
	if content {
		q = nil
	}
	var out struct {
		Value []attachmentWire `json:"value"`
	}
	if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/me/messages/" + msgraph.Seg(messageID) + "/attachments", Query: q}, &out); err != nil {
		return nil, err
	}
	files := out.Value[:0]
	for _, a := range out.Value {
		if a.Type == "" || a.Type == fileAttachment {
			files = append(files, a)
		}
	}
	return files, nil
}

// summarize reads the names of a message's files, when it has any.
func (c *Connector) summarize(ctx context.Context, cl *rest.Client, m messageWire) (map[string]any, error) {
	var names []string
	if m.HasAttachments {
		files, err := c.attachments(ctx, cl, m.ID, false)
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			names = append(names, f.Name)
		}
	}
	return m.summary(names), nil
}

// readAttachments reads a message's attached files with their content,
// optionally only those whose name contains filename.
func (c *Connector) readAttachments(ctx context.Context, cl *rest.Client, params map[string]any) (connectors.Response, error) {
	id, err := connectors.Need(params, "message_id", "The message")
	if err != nil {
		return connectors.Response{}, err
	}
	files, err := c.attachments(ctx, cl, id, true)
	if err != nil {
		return connectors.Response{}, err
	}
	want := strings.ToLower(connectors.Str(params, "filename"))
	list := make([]any, 0, len(files))
	total := 0
	for _, f := range files {
		if want != "" && !strings.Contains(strings.ToLower(f.Name), want) {
			continue
		}
		raw, err := connectors.DecodeBase64(f.ContentBytes)
		if err != nil {
			return connectors.Response{}, connectors.Errorf(connectors.CodeUnavailable, "Outlook returned %q in a form that could not be read.", f.Name)
		}
		if total += len(raw); total > connectors.MaxAttachmentBytes {
			return connectors.Response{}, connectors.Errorf(connectors.CodeRejected,
				"The attachments come to more than %d MB, more than Shadway reads at once. Read them one at a time by file name.", connectors.MaxAttachmentBytes>>20)
		}
		mimeType := f.ContentType
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		list = append(list, map[string]any{
			"message_id": id, "filename": f.Name, "mime_type": mimeType, "size": len(raw),
			"content_base64": base64.StdEncoding.EncodeToString(raw),
		})
	}
	return connectors.Response{Output: map[string]any{"attachments": list, "count": len(list)}}, nil
}

func (c *Connector) lookupMessages(ctx context.Context, cl *rest.Client, params map[string]any) (connectors.Response, error) {
	if id := connectors.Str(params, "message_id"); id != "" {
		var m messageWire
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/me/messages/" + msgraph.Seg(id), Query: url.Values{"$select": {messageSelect}}}, &m); err != nil {
			return connectors.Response{}, err
		}
		one, err := c.summarize(ctx, cl, m)
		if err != nil {
			return connectors.Response{}, err
		}
		// One message is still a list of one: a message's own lists must
		// not be read as the records.
		return connectors.Response{Output: map[string]any{"messages": []any{one}, "count": 1}}, nil
	}
	folder := connectors.Str(params, "folder")
	if folder == "" {
		folder = "inbox"
	}
	limit, ok, err := connectors.Int(params, "limit")
	if err != nil {
		return connectors.Response{}, err
	}
	if !ok || limit == 0 || limit > 100 {
		limit = 25
	}
	q := url.Values{"$top": {strconv.Itoa(limit)}, "$select": {messageSelect}}
	if search := connectors.Str(params, "query"); search != "" {
		// Graph orders search results by relevance and refuses $orderby
		// beside $search.
		q.Set("$search", `"`+strings.ReplaceAll(search, `"`, "")+`"`)
	} else {
		q.Set("$orderby", "receivedDateTime desc")
	}
	if unread, _ := connectors.Bool(params, "unread_only"); unread {
		q.Set("$filter", "isRead eq false")
	}
	var out struct {
		Value []messageWire `json:"value"`
	}
	if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/me/mailFolders/" + msgraph.Seg(folder) + "/messages", Query: q}, &out); err != nil {
		return connectors.Response{}, err
	}
	list := make([]any, 0, len(out.Value))
	for _, m := range out.Value[:min(limit, len(out.Value))] {
		one, err := c.summarize(ctx, cl, m)
		if err != nil {
			return connectors.Response{}, err
		}
		list = append(list, one)
	}
	return connectors.Response{Output: map[string]any{"messages": list, "count": len(list)}}, nil
}

func (c *Connector) findByMarker(ctx context.Context, cl *rest.Client, marker string) (messageWire, bool, error) {
	filter := "singleValueExtendedProperties/Any(ep: ep/id eq '" + msgraph.Quote(markerProperty) + "' and ep/value eq '" + msgraph.Quote(marker) + "')"
	var out struct {
		Value []messageWire `json:"value"`
	}
	q := url.Values{"$filter": {filter}, "$select": {messageSelect}}
	if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/me/messages", Query: q}, &out); err != nil {
		return messageWire{}, false, err
	}
	for _, m := range out.Value {
		if !m.IsDraft {
			return m, true, nil
		}
	}
	for _, m := range out.Value {
		return m, true, nil
	}
	return messageWire{}, false, nil
}

func sentOut(m messageWire) map[string]any {
	return map[string]any{"internet_message_id": m.InternetID, "subject": m.Subject, "to": plain(m.To)}
}

func (c *Connector) send(ctx context.Context, cl *rest.Client, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	to := connectors.List(req.Params, "to")
	replyTo := connectors.Str(req.Params, "reply_to")
	if len(to) == 0 && replyTo == "" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Give at least one recipient.")
	}
	files, err := connectors.MailFiles(req.Params, "attachments")
	if err != nil {
		return connectors.Response{}, err
	}
	subject := connectors.Str(req.Params, "subject")
	bodyType := connectors.Str(req.Params, "body_type")
	if bodyType == "" {
		bodyType = "text"
	}
	if bodyType != "text" && bodyType != "html" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "body_type must be text or html.")
	}
	if req.IdempotencyKey == "" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "An idempotency key is required for a change.")
	}
	marker := connectors.Marker(conn, req.IdempotencyKey)
	probe := func(ctx context.Context) (map[string]any, bool, error) {
		m, ok, err := c.findByMarker(ctx, cl, marker)
		if err != nil || !ok || m.IsDraft {
			// An unsent draft is not the effect; dispatch sends it.
			return nil, false, err
		}
		return sentOut(m), true, nil
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		draft, ok, err := c.findByMarker(ctx, cl, marker)
		if err != nil {
			return nil, err
		}
		if !ok {
			msg := map[string]any{
				"body":                          map[string]any{"contentType": bodyType, "content": connectors.Str(req.Params, "body")},
				"singleValueExtendedProperties": []any{map[string]any{"id": markerProperty, "value": marker}},
			}
			if len(to) > 0 {
				msg["toRecipients"] = addresses(to)
			}
			if cc := connectors.List(req.Params, "cc"); len(cc) > 0 {
				msg["ccRecipients"] = addresses(cc)
			}
			call := rest.Call{Method: http.MethodPost, Path: "/me/messages", JSON: msg, Safe: true}
			if replyTo != "" {
				// A reply draft joins the conversation, addressed to the
				// sender and titled "RE:" theirs unless told otherwise.
				if subject != "" {
					msg["subject"] = subject
				}
				call.Path, call.JSON = "/me/messages/"+msgraph.Seg(replyTo)+"/createReply", map[string]any{"message": msg}
			} else {
				msg["subject"] = subject
			}
			// Creating a draft is not the effect and is safe to repeat: the
			// marker search above finds it on a replay.
			if _, err := cl.Do(ctx, call, &draft); err != nil {
				return nil, err
			}
		}
		if !draft.IsDraft {
			return sentOut(draft), nil
		}
		if err := c.attach(ctx, cl, draft.ID, files); err != nil {
			return nil, err
		}
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: "/me/messages/" + msgraph.Seg(draft.ID) + "/send"}, nil); err != nil {
			return nil, err
		}
		return sentOut(draft), nil
	})
}

// inlineAttachmentBytes is the largest file Graph takes in one request;
// larger ones go through an upload session.
const inlineAttachmentBytes = 3 << 20

// uploadChunk is one upload-session request: under Graph's 4 MB cap, and a
// multiple of the 320 KiB it asks for.
const uploadChunk = 10 * 320 << 10

// attach adds files to a draft. A file the draft already has, by name, is
// left alone, so a replay after a crash attaches nothing twice.
func (c *Connector) attach(ctx context.Context, cl *rest.Client, draftID string, files []connectors.MailFile) error {
	if len(files) == 0 {
		return nil
	}
	have, err := c.attachments(ctx, cl, draftID, false)
	if err != nil {
		return err
	}
	for _, f := range files {
		if slices.ContainsFunc(have, func(a attachmentWire) bool { return a.Name == f.Name }) {
			continue
		}
		path := "/me/messages/" + msgraph.Seg(draftID) + "/attachments"
		if len(f.Data) <= inlineAttachmentBytes {
			body := map[string]any{"@odata.type": fileAttachment, "name": f.Name, "contentType": f.MimeType, "contentBytes": base64.StdEncoding.EncodeToString(f.Data)}
			if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: path, JSON: body, Safe: true}, nil); err != nil {
				return err
			}
			continue
		}
		var session struct {
			UploadURL string `json:"uploadUrl"`
		}
		item := map[string]any{"AttachmentItem": map[string]any{"attachmentType": "file", "name": f.Name, "size": len(f.Data), "contentType": f.MimeType}}
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: path + "/createUploadSession", JSON: item, Safe: true}, &session); err != nil {
			return err
		}
		if err := c.upload(ctx, session.UploadURL, f.Data); err != nil {
			return err
		}
	}
	return nil
}

// upload sends a file to an upload session in chunks. The session URL is
// signed for this upload alone and must be sent without the account's
// token, so it goes through a plain client rather than the Graph one.
func (c *Connector) upload(ctx context.Context, uploadURL string, data []byte) error {
	hc := c.o.UploadClient
	if hc == nil {
		hc = &http.Client{Timeout: 2 * time.Minute}
	}
	for start := 0; start < len(data); start += uploadChunk {
		end := min(start+uploadChunk, len(data))
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, bytes.NewReader(data[start:end]))
		if err != nil {
			return connectors.Wrap(connectors.CodeUnavailable, err, "The attachment upload could not start.")
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, len(data)))
		resp, err := hc.Do(req)
		if err != nil {
			return connectors.Wrap(connectors.CodeUnavailable, err, "Outlook did not take the attachment upload.")
		}
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 {
			return connectors.Errorf(connectors.CodeUnavailable, "Outlook refused the attachment upload (%d).", resp.StatusCode)
		}
	}
	return nil
}

func (c *Connector) updateMessage(ctx context.Context, cl *rest.Client, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	id, err := connectors.Need(req.Params, "message_id", "The message")
	if err != nil {
		return connectors.Response{}, err
	}
	body := map[string]any{}
	if v, ok := connectors.Bool(req.Params, "is_read"); ok {
		body["isRead"] = v
	}
	if _, ok := req.Params["categories"]; ok {
		body["categories"] = connectors.List(req.Params, "categories")
	}
	if len(body) == 0 {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Say what to change: is_read or categories.")
	}
	out := func(m messageWire) map[string]any {
		s := m.summary(nil)
		return map[string]any{"message_id": m.ID, "is_read": s["is_read"], "categories": s["categories"], "internet_message_id": m.InternetID}
	}
	probe := func(ctx context.Context) (map[string]any, bool, error) {
		var m messageWire
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/me/messages/" + msgraph.Seg(id)}, &m); err != nil {
			return nil, false, err
		}
		if messageMatches(m, req.Params) {
			return out(m), true, nil
		}
		return nil, false, nil
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		var m messageWire
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPatch, Path: "/me/messages/" + msgraph.Seg(id), JSON: body}, &m); err != nil {
			return nil, err
		}
		return out(m), nil
	})
}

func messageMatches(m messageWire, params map[string]any) bool {
	if v, ok := connectors.Bool(params, "is_read"); ok && m.IsRead != v {
		return false
	}
	if _, ok := params["categories"]; ok {
		want := connectors.List(params, "categories")
		got := append([]string(nil), m.Categories...)
		sort.Strings(want)
		sort.Strings(got)
		if strings.Join(want, "\x00") != strings.Join(got, "\x00") {
			return false
		}
	}
	return true
}

type eventWire struct {
	ID    string `json:"id"`
	Title string `json:"subject"`
	Start struct {
		DateTime string `json:"dateTime"`
		TimeZone string `json:"timeZone"`
	} `json:"start"`
	End struct {
		DateTime string `json:"dateTime"`
		TimeZone string `json:"timeZone"`
	} `json:"end"`
	Attendees []address `json:"attendees"`
	WebLink   string    `json:"webLink"`
	Removed   *struct{} `json:"@removed"`
}

func (e eventWire) out() map[string]any {
	return map[string]any{"id": e.ID, "subject": e.Title, "start": e.Start.DateTime, "end": e.End.DateTime, "attendees": plain(e.Attendees), "web_link": e.WebLink}
}

func (c *Connector) lookupEvents(ctx context.Context, cl *rest.Client, params map[string]any) (connectors.Response, error) {
	if id := connectors.Str(params, "event_id"); id != "" {
		var e eventWire
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/me/events/" + msgraph.Seg(id)}, &e); err != nil {
			return connectors.Response{}, err
		}
		return connectors.Response{Output: e.out()}, nil
	}
	start, err := connectors.Need(params, "start", "The start of the time range")
	if err != nil {
		return connectors.Response{}, err
	}
	end, err := connectors.Need(params, "end", "The end of the time range")
	if err != nil {
		return connectors.Response{}, err
	}
	calendar := connectors.Str(params, "calendar_id")
	path := "/me/calendarView"
	if calendar != "" {
		path = "/me/calendars/" + msgraph.Seg(calendar) + "/calendarView"
	}
	var out struct {
		Value []eventWire `json:"value"`
	}
	q := url.Values{"startDateTime": {start}, "endDateTime": {end}, "$top": {"100"}}
	if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: path, Query: q}, &out); err != nil {
		return connectors.Response{}, err
	}
	list := make([]any, 0, len(out.Value))
	for _, e := range out.Value {
		list = append(list, e.out())
	}
	return connectors.Response{Output: map[string]any{"events": list, "count": len(list)}}, nil
}

func eventBody(params map[string]any) map[string]any {
	tz := connectors.Str(params, "time_zone")
	if tz == "" {
		tz = "UTC"
	}
	body := map[string]any{}
	if v := connectors.Str(params, "subject"); v != "" {
		body["subject"] = v
	}
	if v := connectors.Str(params, "start"); v != "" {
		body["start"] = map[string]any{"dateTime": v, "timeZone": tz}
	}
	if v := connectors.Str(params, "end"); v != "" {
		body["end"] = map[string]any{"dateTime": v, "timeZone": tz}
	}
	if v := connectors.Str(params, "location"); v != "" {
		body["location"] = map[string]any{"displayName": v}
	}
	if v := connectors.Str(params, "body"); v != "" {
		body["body"] = map[string]any{"contentType": "text", "content": v}
	}
	if _, ok := params["attendees"]; ok {
		var list []any
		for _, a := range addresses(connectors.List(params, "attendees")) {
			list = append(list, map[string]any{"emailAddress": a.Email, "type": "required"})
		}
		body["attendees"] = list
	}
	return body
}

func (c *Connector) createEvent(ctx context.Context, cl *rest.Client, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	for _, k := range []string{"subject", "start", "end"} {
		if _, err := connectors.Need(req.Params, k, "The event's "+k); err != nil {
			return connectors.Response{}, err
		}
	}
	if req.IdempotencyKey == "" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "An idempotency key is required for a change.")
	}
	path := "/me/events"
	if cal := connectors.Str(req.Params, "calendar_id"); cal != "" {
		path = "/me/calendars/" + msgraph.Seg(cal) + "/events"
	}
	body := eventBody(req.Params)
	body["transactionId"] = connectors.Marker(conn, req.IdempotencyKey)
	create := func(ctx context.Context) (map[string]any, error) {
		var e eventWire
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: path, JSON: body}, &e); err != nil {
			return nil, err
		}
		return e.out(), nil
	}
	// Graph dedupes on transactionId, so re-sending is how an interrupted
	// create is recovered: it returns the existing event.
	probe := func(ctx context.Context) (map[string]any, bool, error) {
		out, err := create(ctx)
		return out, err == nil, err
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, create)
}

func (c *Connector) updateEvent(ctx context.Context, cl *rest.Client, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	id, err := connectors.Need(req.Params, "event_id", "The event")
	if err != nil {
		return connectors.Response{}, err
	}
	body := eventBody(req.Params)
	if len(body) == 0 {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Say what to change.")
	}
	probe := func(ctx context.Context) (map[string]any, bool, error) {
		var e eventWire
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/me/events/" + msgraph.Seg(id)}, &e); err != nil {
			return nil, false, err
		}
		if len(eventMismatches(e, req.Params)) == 0 {
			return e.out(), true, nil
		}
		return nil, false, nil
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		var e eventWire
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPatch, Path: "/me/events/" + msgraph.Seg(id), JSON: body}, &e); err != nil {
			return nil, err
		}
		return e.out(), nil
	})
}

func eventMismatches(e eventWire, params map[string]any) []string {
	var out []string
	if v := connectors.Str(params, "subject"); v != "" && e.Title != v {
		out = append(out, "subject")
	}
	if v := connectors.Str(params, "start"); v != "" && !sameTime(e.Start.DateTime, v) {
		out = append(out, "start")
	}
	if v := connectors.Str(params, "end"); v != "" && !sameTime(e.End.DateTime, v) {
		out = append(out, "end")
	}
	return out
}

// sameTime compares Graph's local date-times, which come back with
// fractional seconds ("2026-09-02T09:00:00.0000000").
func sameTime(got, want string) bool {
	trim := func(s string) string {
		s = strings.TrimSuffix(s, "Z")
		if i := strings.IndexByte(s, '.'); i > 0 {
			s = s[:i]
		}
		return s
	}
	return trim(got) == trim(want)
}

func (c *Connector) freeBusy(ctx context.Context, cl *rest.Client, params map[string]any) (connectors.Response, error) {
	who := connectors.List(params, "schedules")
	if len(who) == 0 {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Give at least one person.")
	}
	start, err := connectors.Need(params, "start", "The start")
	if err != nil {
		return connectors.Response{}, err
	}
	end, err := connectors.Need(params, "end", "The end")
	if err != nil {
		return connectors.Response{}, err
	}
	body := map[string]any{
		"schedules": who, "startTime": map[string]any{"dateTime": start, "timeZone": "UTC"},
		"endTime": map[string]any{"dateTime": end, "timeZone": "UTC"}, "availabilityViewInterval": 30,
	}
	var out struct {
		Value []struct {
			ScheduleID string `json:"scheduleId"`
			Items      []struct {
				Status string `json:"status"`
				Start  struct {
					DateTime string `json:"dateTime"`
				} `json:"start"`
				End struct {
					DateTime string `json:"dateTime"`
				} `json:"end"`
			} `json:"scheduleItems"`
		} `json:"value"`
	}
	if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: "/me/calendar/getSchedule", JSON: body, Safe: true}, &out); err != nil {
		return connectors.Response{}, err
	}
	people := make([]any, 0, len(out.Value))
	for _, v := range out.Value {
		busy := make([]any, 0, len(v.Items))
		for _, it := range v.Items {
			busy = append(busy, map[string]any{"status": it.Status, "start": it.Start.DateTime, "end": it.End.DateTime})
		}
		people = append(people, map[string]any{"person": v.ScheduleID, "busy": busy})
	}
	return connectors.Response{Output: map[string]any{"schedules": people}}, nil
}

// Verify implements connectors.Connector.
func (c *Connector) Verify(ctx context.Context, conn connectors.Connection, req connectors.Request, prior connectors.Response) (connectors.Observation, error) {
	cl := c.client(conn)
	switch req.Object + "." + req.Operation {
	case "message.create":
		m, ok, err := c.findByMarker(ctx, cl, connectors.Marker(conn, req.IdempotencyKey))
		if err != nil || !ok || m.IsDraft {
			return connectors.Observation{}, err
		}
		// A reply with no subject was sent under its conversation's.
		var mismatches []string
		if want := connectors.Str(req.Params, "subject"); want != "" && m.Subject != want {
			mismatches = append(mismatches, "subject")
		}
		return connectors.Observation{Found: true, Matches: len(mismatches) == 0, Mismatches: mismatches, Output: sentOut(m)}, nil
	case "message.update":
		var m messageWire
		_, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/me/messages/" + msgraph.Seg(connectors.Str(req.Params, "message_id"))}, &m)
		if connectors.CodeOf(err) == connectors.CodeNotFound {
			return connectors.Observation{}, nil
		}
		if err != nil {
			return connectors.Observation{}, err
		}
		ok := messageMatches(m, req.Params)
		obs := connectors.Observation{Found: true, Matches: ok, Output: map[string]any{"message_id": m.ID}}
		if !ok {
			obs.Mismatches = []string{"is_read", "categories"}
		}
		return obs, nil
	case "event.create", "event.update":
		id := connectors.Str(prior.Output, "id")
		if id == "" {
			id = connectors.Str(req.Params, "event_id")
		}
		var e eventWire
		_, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/me/events/" + msgraph.Seg(id)}, &e)
		if connectors.CodeOf(err) == connectors.CodeNotFound {
			return connectors.Observation{}, nil
		}
		if err != nil {
			return connectors.Observation{}, err
		}
		mm := eventMismatches(e, req.Params)
		return connectors.Observation{Found: true, Matches: len(mm) == 0, Mismatches: mm, Output: e.out()}, nil
	}
	return connectors.Observation{}, connectors.Errorf(connectors.CodeBadInput, "Outlook cannot verify a %s %s.", req.Object, req.Operation)
}

// Poll implements connectors.Poller. new_message follows the inbox delta and
// fires for messages received after the watch began; event_changed follows
// a calendar-view delta over the next year and fires per event version.
func (c *Connector) Poll(ctx context.Context, conn connectors.Connection, w connectors.Watch, cursor string) (connectors.PollResult, error) {
	cl := c.client(conn)
	switch w.Trigger {
	case "new_message":
		return c.pollMessages(ctx, cl, w, cursor)
	case "event_changed":
		now := conn.Clock().UTC()
		start := "/me/calendarView/delta?" + url.Values{
			"startDateTime": {now.Add(-24 * time.Hour).Format(time.RFC3339)}, "endDateTime": {now.Add(365 * 24 * time.Hour).Format(time.RFC3339)},
		}.Encode()
		items, next, more, err := msgraph.DeltaPoll(ctx, cl, start, cursor)
		if err != nil {
			return connectors.PollResult{}, err
		}
		res := connectors.PollResult{Cursor: next, More: more}
		for _, raw := range items {
			var e eventWire
			if json.Unmarshal(raw, &e) != nil || e.ID == "" || e.Removed != nil {
				continue
			}
			version := connectors.Digest(e.Title + "|" + e.Start.DateTime + "|" + e.End.DateTime)
			res.Events = append(res.Events, connectors.TriggerEvent{Trigger: w.Trigger, ItemID: e.ID, Key: "evt:" + e.ID + ":" + version, Data: e.out()})
		}
		return res, nil
	}
	return connectors.PollResult{}, connectors.Errorf(connectors.CodeBadInput, "Outlook has no trigger %q.", w.Trigger)
}

// Message cursors carry the newest receive time seen at the baseline, so a
// change to an older message (marked read, moved) never fires as new.
func (c *Connector) pollMessages(ctx context.Context, cl *rest.Client, w connectors.Watch, cursor string) (connectors.PollResult, error) {
	const start = "/me/mailFolders/inbox/messages/delta"
	since, delta, _ := strings.Cut(cursor, "|")
	if cursor == "" {
		var out struct {
			Value []messageWire `json:"value"`
		}
		q := url.Values{"$top": {"1"}, "$orderby": {"receivedDateTime desc"}, "$select": {"receivedDateTime"}}
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/me/mailFolders/inbox/messages", Query: q}, &out); err != nil {
			return connectors.PollResult{}, err
		}
		for _, m := range out.Value {
			if m.ReceivedDateTime > since {
				since = m.ReceivedDateTime
			}
		}
		if since == "" {
			since = "0"
		}
	}
	items, next, more, err := msgraph.DeltaPoll(ctx, cl, start, delta)
	if err != nil {
		return connectors.PollResult{}, err
	}
	res := connectors.PollResult{Cursor: since + "|" + next, More: more}
	if cursor == "" {
		// The baseline's own delta walk reports nothing.
		return res, nil
	}
	for _, raw := range items {
		var m messageWire
		if json.Unmarshal(raw, &m) != nil || m.ID == "" || m.Removed != nil || m.ReceivedDateTime <= since {
			continue
		}
		key := m.InternetID
		if key == "" {
			key = m.ID
		}
		res.Events = append(res.Events, connectors.TriggerEvent{Trigger: w.Trigger, ItemID: m.ID, Key: "msg:" + key, Data: m.summary(nil)})
	}
	return res, nil
}

// Subscribe implements connectors.Subscriber.
func (c *Connector) Subscribe(ctx context.Context, conn connectors.Connection, w connectors.Watch, target connectors.WebhookTarget) (connectors.Subscription, error) {
	switch w.Trigger {
	case "new_message":
		return msgraph.Subscribe(ctx, c.client(conn), w.Trigger, "me/mailFolders('inbox')/messages", "created", target)
	case "event_changed":
		return msgraph.Subscribe(ctx, c.client(conn), w.Trigger, "me/events", "created,updated", target)
	}
	return connectors.Subscription{}, connectors.Errorf(connectors.CodeBadInput, "Outlook has no trigger %q.", w.Trigger)
}

// Renew implements connectors.Subscriber.
func (c *Connector) Renew(ctx context.Context, conn connectors.Connection, sub connectors.Subscription, until time.Time) (connectors.Subscription, error) {
	return msgraph.Renew(ctx, c.client(conn), sub, until)
}

// Unsubscribe implements connectors.Subscriber.
func (c *Connector) Unsubscribe(ctx context.Context, conn connectors.Connection, sub connectors.Subscription) error {
	return msgraph.Unsubscribe(ctx, c.client(conn), sub)
}

// Accept implements connectors.Subscriber.
func (c *Connector) Accept(sub connectors.Subscription, secret string, d connectors.Delivery) (connectors.Acceptance, error) {
	return msgraph.Accept(sub, secret, d)
}

// Test implements connectors.Tester.
func (c *Connector) Test(ctx context.Context, conn connectors.Connection) (connectors.TestResult, error) {
	return msgraph.Test(ctx, c.client(conn), "/me/mailFolders/inbox", "Can't read your inbox. Grant Mail.ReadWrite.")
}
