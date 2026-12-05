// Package drive is the Google Drive connector: folders and files.
//
// Objects. folder: look up (with contents), create. file: look up (by id or
// search), create (upload up to 5 MB), update (move or rename). Extra
// operation: share (grant a person or anyone-with-the-link access).
//
// Scope. drive.file (non-sensitive): the connector sees files it created and
// files the person opened with it through the Google Picker. Full drive
// access is restricted and needs a security assessment; it is not requested.
//
// Idempotency. Drive allows duplicate names, so creates are
// lookup_before_create through an appProperties marker
// (shadway_marker=<marker>) that a replay queries before creating. Moves,
// renames and shares set a target state and are natural.
//
// Trigger. file_changed: Drive push notifications on a changes channel
// (renewed by opening a new channel before expiry; channels cannot be
// extended) nudge a changes.list poll from the saved page token, which is
// also the backstop.
package drive

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/rest"
)

// ID is the connector id.
const ID = "google_drive"

const (
	rps        = 5
	folderMime = "application/vnd.google-apps.folder"
	markerKey  = "shadway_marker"
	fileFields = "id,name,mimeType,parents,size,version,modifiedTime,webViewLink,trashed,appProperties"
)

// Connector is the Drive adapter.
type Connector struct {
	o google.Options
	m connectors.Manifest
}

var (
	_ connectors.Connector  = (*Connector)(nil)
	_ connectors.Poller     = (*Connector)(nil)
	_ connectors.Subscriber = (*Connector)(nil)
	_ connectors.Tester     = (*Connector)(nil)
)

// New returns the adapter.
func New(o google.Options) *Connector { return &Connector{o: o, m: manifest()} }

// Manifest implements connectors.Connector.
func (c *Connector) Manifest() connectors.Manifest { return c.m }

func fld(key, label string, typ connectors.FieldType, role string, ops ...string) connectors.Field {
	return connectors.Field{Key: key, Label: label, Type: typ, Role: role, Operations: ops}
}

func ro(key, label string, typ connectors.FieldType) connectors.Field {
	return connectors.Field{Key: key, Label: label, Type: typ, Role: connectors.RoleNone, ReadOnly: true}
}

func manifest() connectors.Manifest {
	lookup, create, update := connectors.OpLookup, connectors.OpCreate, connectors.OpUpdate
	return connectors.Manifest{
		ID: ID, Name: "Google Drive", Domain: google.Domain, Family: google.Family, Status: connectors.StatusAvailable,
		Description: "Find, upload, move and share files and create folders in Google Drive.",
		Auth: google.Auth([]connectors.OAuthScope{
			{Name: "https://www.googleapis.com/auth/drive.file", Purpose: "Create files and folders, and use the files you open with Shadway."},
		}, "googledrive"),
		Scopes:   []connectors.ScopeLevel{{Key: "folder", Label: "Folder", Optional: true}},
		Metadata: connectors.MetadataSource{Kind: connectors.MetadataEndpoint, Description: "Folders are listed live; file and folder fields are fixed."},
		Objects: []connectors.Object{
			{
				Name: "folder", Label: "Folder", Operations: []string{lookup, create},
				Fields: []connectors.Field{
					connectors.Location(fld("folder_id", "Folder", connectors.TypeString, connectors.RoleRecord, lookup)),
					connectors.Location(fld("parent_id", "Parent folder", connectors.TypeString, connectors.RoleRecord, create)),
					fld("name", "Name", connectors.TypeString, connectors.RoleRecord, create),
					ro("id", "ID", connectors.TypeString), ro("web_url", "Link", connectors.TypeURL),
					ro("items", "Contents", connectors.TypeList), ro("count", "Count", connectors.TypeInteger),
				},
				Idempotency: connectors.Idempotency{Strategy: connectors.IdempotencyLookupBeforeCreate, Marker: "appProperties." + markerKey,
					Notes: "Drive allows duplicate names, so a new folder carries a marker in appProperties and a replay finds it before creating."},
				Effects: map[string]connectors.EffectType{connectors.OpCreate: connectors.EffectCreate},
				Verify:  map[string]connectors.VerifyTemplate{create: {Operation: lookup, By: "id", Compare: []string{"name"}}},
			},
			{
				Name: "file", Label: "File", Operations: []string{lookup, create, update},
				Fields: []connectors.Field{
					connectors.Location(fld("file_id", "File", connectors.TypeString, connectors.RoleRecord, lookup, update)),
					fld("query", "Search by name", connectors.TypeString, connectors.RoleFreeText, lookup),
					// With content, each file found carries its bytes, so it can be
					// attached to an email or copied elsewhere.
					// A look-up with content returns it as content_base64.
					connectors.Describe(connectors.ContentSwitch(fld("with_content", "With content", connectors.TypeBoolean, connectors.RoleNone, lookup)),
						"Set to true to read each file's content (content_base64), as attaching or copying a file needs."),
					connectors.Location(fld("parent_id", "Folder", connectors.TypeString, connectors.RoleRecord, create, lookup)),
					fld("name", "File name", connectors.TypeString, connectors.RoleRecord, create, lookup),
					fld("mime_type", "Type", connectors.TypeString, connectors.RoleNone, create),
					ro("filename", "File name with extension", connectors.TypeString),
					fld("content_text", "Text content", connectors.TypeString, connectors.RoleFreeText, create),
					fld("content_base64", "File content (base64)", connectors.TypeFile, connectors.RoleNone, create),
					connectors.Location(fld("destination_folder_id", "Move to folder", connectors.TypeString, connectors.RoleRecord, update)),
					fld("new_name", "New name", connectors.TypeString, connectors.RoleRecord, update),
					ro("id", "ID", connectors.TypeString), ro("web_url", "Link", connectors.TypeURL),
					ro("size", "Size", connectors.TypeInteger), ro("files", "Files", connectors.TypeList),
					ro("count", "Count", connectors.TypeInteger),
				},
				Idempotency: connectors.Idempotency{Strategy: connectors.IdempotencyLookupBeforeCreate, Marker: "appProperties." + markerKey,
					Notes: "A new file carries a marker in appProperties and a replay finds it before uploading again. Moves and renames are natural."},
				Effects: map[string]connectors.EffectType{connectors.OpCreate: connectors.EffectCreate, connectors.OpUpdate: connectors.EffectModify},
				Verify: map[string]connectors.VerifyTemplate{
					create: {Operation: lookup, By: "id", Compare: []string{"name", "size"}},
					update: {Operation: lookup, By: "id", Compare: []string{"parent_id", "name"}},
				},
			},
		},
		Operations: []connectors.Operation{{
			Name: "share", Label: "Share a file or folder", Method: http.MethodPost, Path: "/drive/v3/files/{file_id}/permissions", Idempotent: true, Effect: connectors.EffectChangeAccess,
			Description: "Gives one person (or anyone with the link) reader, commenter or writer access; an existing grant is reused.",
			Fields: []connectors.Field{
				connectors.Location(fld("file_id", "File or folder", connectors.TypeString, connectors.RoleRecord)),
				fld("email", "Person", connectors.TypeEmail, connectors.RoleRecipient),
				fld("anyone", "Anyone with the link", connectors.TypeBoolean, connectors.RoleRecipient),
				fld("role", "Access", connectors.TypeString, connectors.RoleNone),
				fld("notify", "Send an email", connectors.TypeBoolean, connectors.RoleNone),
			},
		}},
		Triggers: []connectors.Trigger{{
			Key: "file_changed", Label: "File added or changed", Object: "file", Kind: connectors.TriggerWebhook,
			Description: "Fires once for each new version of a file Shadway can see (optionally in one folder). Params: folder_id.",
			Webhook: &connectors.WebhookSpec{
				Subscribe:    "Drive changes.watch channel (web_hook) with a per-channel token.",
				Verification: "X-Goog-Channel-Token must equal the channel's token; X-Goog-Channel-ID must match.",
				// Changes channels last at most one week.
				MaxLifetimeMinutes: 10080, RenewBeforeMinutes: 1440,
			},
			Poll: connectors.PollSpec{Cursor: "changes page token", PageSize: 100, IntervalSeconds: 600},
		}},
		Limits: google.Limits(rps),
		Errors: google.ErrorRules(),
		Tools: []connectors.Tool{
			{Name: "drive.find_folder", Object: "folder", Operation: connectors.OpLookup, Description: "List what is in a folder."},
			{Name: "drive.create_folder", Object: "folder", Operation: connectors.OpCreate, Description: "Create a folder."},
			{Name: "drive.find_file", Object: "file", Operation: connectors.OpLookup, Description: "Find files by name, folder or search."},
			{Name: "drive.upload", Object: "file", Operation: connectors.OpCreate, Description: "Upload a file to a folder."},
			{Name: "drive.move", Object: "file", Operation: connectors.OpUpdate, Description: "Move or rename a file."},
			{Name: "drive.share", Object: "file", Operation: connectors.OpCall, Call: "share", Description: "Share a file or folder with someone."},
		},
		Templates: []connectors.Template{
			{ID: "save_to_drive", Name: "Save a document to a folder", Kind: connectors.TemplateAction,
				Description: "Uploads a document to a Drive folder and returns its link.",
				Graph:       json.RawMessage(`{"version":1,"nodes":[{"id":"upload","type":"connector","connector":"google_drive","object":"file","operation":"create","params":{"name":"{{input.file_name}}","content_base64":"{{input.file}}"}},{"id":"verify","type":"verify","of":"upload"}],"edges":[{"from":"upload","to":"verify"}]}`)},
			{ID: "new_drive_file", Name: "React to new files in a folder", Kind: connectors.TemplateAutomation,
				Description: "When a file lands in a Drive folder, start a job with its name and link.",
				Graph:       json.RawMessage(`{"version":1,"trigger":{"connector":"google_drive","trigger":"file_changed"},"nodes":[{"id":"agent","type":"agent","instructions":"Review the new file and route it."}],"edges":[]}`)},
		},
		Notes: "With drive.file, files people add to a folder by hand are visible only after they are opened with Shadway (the Picker). " +
			"Files over 5 MB need resumable uploads and are refused for now; through the auth broker, uploads carry text content only.",
	}
}

func (c *Connector) client(conn connectors.Connection) *rest.Client {
	return google.Client(c.o, conn, google.DriveHost, rps)
}

type fileWire struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	MimeType string            `json:"mimeType"`
	Parents  []string          `json:"parents"`
	Size     json.Number       `json:"size"`
	Version  string            `json:"version"`
	Modified string            `json:"modifiedTime"`
	Link     string            `json:"webViewLink"`
	Trashed  bool              `json:"trashed"`
	Props    map[string]string `json:"appProperties"`
}

func (f fileWire) parent() string {
	if len(f.Parents) == 0 {
		return ""
	}
	return f.Parents[0]
}

func (f fileWire) out() map[string]any {
	size, _ := f.Size.Int64()
	return map[string]any{"id": f.ID, "name": f.Name, "web_url": f.Link, "size": size, "parent_id": f.parent(), "mime_type": f.MimeType}
}

func (c *Connector) get(ctx context.Context, cl *rest.Client, id string) (fileWire, error) {
	var f fileWire
	q := url.Values{"fields": {fileFields}, "supportsAllDrives": {"true"}}
	_, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/drive/v3/files/" + google.Seg(id), Query: q}, &f)
	return f, err
}

func (c *Connector) list(ctx context.Context, cl *rest.Client, q string) ([]fileWire, bool, error) {
	return rest.Collect(ctx, 500, func(ctx context.Context, next string) (rest.Page[fileWire], error) {
		params := url.Values{"q": {q}, "pageSize": {"100"}, "fields": {"nextPageToken,files(" + fileFields + ")"},
			"supportsAllDrives": {"true"}, "includeItemsFromAllDrives": {"true"}}
		if next != "" {
			params.Set("pageToken", next)
		}
		var out struct {
			Files []fileWire `json:"files"`
			Next  string     `json:"nextPageToken"`
		}
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/drive/v3/files", Query: params}, &out); err != nil {
			return rest.Page[fileWire]{}, err
		}
		return rest.Page[fileWire]{Items: out.Files, Next: out.Next}, nil
	})
}

func (c *Connector) byMarker(ctx context.Context, cl *rest.Client, marker string) (fileWire, bool, error) {
	files, _, err := c.list(ctx, cl, "appProperties has { key='"+markerKey+"' and value='"+google.QuoteQuery(marker)+"' } and trashed = false")
	if err != nil || len(files) == 0 {
		return fileWire{}, false, err
	}
	return files[0], true, nil
}

// Metadata implements connectors.Connector.
func (c *Connector) Metadata(ctx context.Context, conn connectors.Connection, scope connectors.Scope) (connectors.Catalog, error) {
	cl := c.client(conn)
	switch scope.Level {
	case "folder":
		parent := scope.Selected["folder"]
		if parent == "" {
			parent = "root"
		}
		q := "mimeType = '" + folderMime + "' and '" + google.QuoteQuery(parent) + "' in parents and trashed = false"
		if scope.Query != "" {
			q = "mimeType = '" + folderMime + "' and name contains '" + google.QuoteQuery(scope.Query) + "' and trashed = false"
		}
		files, truncated, err := c.list(ctx, cl, q)
		if err != nil {
			return connectors.Catalog{}, err
		}
		cat := connectors.Catalog{Level: "folder", Truncated: truncated}
		for _, f := range files {
			cat.Options = append(cat.Options, connectors.Option{ID: f.ID, Label: f.Name, Detail: f.Link})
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
	case "folder.lookup":
		return c.lookupFolder(ctx, cl, req.Params)
	case "folder.create":
		return c.create(ctx, cl, conn, req, true)
	case "file.lookup":
		return c.lookupFile(ctx, cl, req.Params)
	case "file.create":
		return c.create(ctx, cl, conn, req, false)
	case "file.update":
		return c.move(ctx, cl, conn, req)
	case "file.call", "folder.call":
		if connectors.Str(req.Params, "operation") == "share" {
			return c.share(ctx, cl, conn, req)
		}
	}
	return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Google Drive cannot %s a %s.", req.Operation, req.Object)
}

func (c *Connector) lookupFolder(ctx context.Context, cl *rest.Client, params map[string]any) (connectors.Response, error) {
	id := connectors.Str(params, "folder_id")
	if id == "" {
		id = "root"
	}
	folder, err := c.get(ctx, cl, id)
	if err != nil {
		return connectors.Response{}, err
	}
	if folder.MimeType != folderMime {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "That item is a file, not a folder.")
	}
	files, _, err := c.list(ctx, cl, "'"+google.QuoteQuery(folder.ID)+"' in parents and trashed = false")
	if err != nil {
		return connectors.Response{}, err
	}
	items := make([]any, 0, len(files))
	for _, f := range files {
		o := f.out()
		o["folder"] = f.MimeType == folderMime
		items = append(items, o)
	}
	return connectors.Response{Output: map[string]any{"id": folder.ID, "web_url": folder.Link, "items": items, "count": len(items)}}, nil
}

func (c *Connector) lookupFile(ctx context.Context, cl *rest.Client, params map[string]any) (connectors.Response, error) {
	withContent, _ := connectors.Bool(params, "with_content")
	if id := connectors.Str(params, "file_id"); id != "" {
		f, err := c.get(ctx, cl, id)
		if err != nil {
			return connectors.Response{}, err
		}
		out := fileOut(f)
		if withContent {
			if err := c.readContent(ctx, cl, f, out, new(int)); err != nil {
				return connectors.Response{}, err
			}
		}
		return connectors.Response{Output: map[string]any{"files": []any{out}, "count": 1}}, nil
	}
	var clauses []string
	if q := connectors.Str(params, "query"); q != "" {
		clauses = append(clauses, "name contains '"+google.QuoteQuery(q)+"'")
	}
	if n := connectors.Str(params, "name"); n != "" {
		clauses = append(clauses, "name = '"+google.QuoteQuery(n)+"'")
	}
	if p := connectors.Str(params, "parent_id"); p != "" {
		clauses = append(clauses, "'"+google.QuoteQuery(p)+"' in parents")
	}
	if len(clauses) == 0 {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Give a file id, a name, a search or a folder.")
	}
	clauses = append(clauses, "mimeType != '"+folderMime+"'", "trashed = false")
	files, _, err := c.list(ctx, cl, strings.Join(clauses, " and "))
	if err != nil {
		return connectors.Response{}, err
	}
	if withContent && len(files) > maxContentFiles {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput,
			"%d files match; Shadway reads the content of at most %d at once. Narrow the search.", len(files), maxContentFiles)
	}
	list := make([]any, 0, len(files))
	total := 0
	for _, f := range files {
		out := f.out()
		if withContent {
			if err := c.readContent(ctx, cl, f, out, &total); err != nil {
				return connectors.Response{}, err
			}
		}
		list = append(list, out)
	}
	return connectors.Response{Output: map[string]any{"files": list, "count": len(list)}}, nil
}

// maxContentFiles bounds how many files one look-up reads the content of.
const maxContentFiles = 10

// googleDocPrefix marks Google's own documents, which have no bytes to
// download, only exports.
const googleDocPrefix = "application/vnd.google-apps."

// readContent adds a file's content to its record: the bytes of an uploaded
// file, or a Google document exported as PDF, named for what it now is.
// total counts the bytes read so far across one look-up.
func (c *Connector) readContent(ctx context.Context, cl *rest.Client, f fileWire, out map[string]any, total *int) error {
	call := rest.Call{Method: http.MethodGet, Path: "/drive/v3/files/" + google.Seg(f.ID), Query: url.Values{"alt": {"media"}, "supportsAllDrives": {"true"}}}
	mimeType, name := f.MimeType, f.Name
	if strings.HasPrefix(f.MimeType, googleDocPrefix) {
		if f.MimeType == folderMime {
			return connectors.Errorf(connectors.CodeBadInput, "%q is a folder, not a file.", f.Name)
		}
		call = rest.Call{Method: http.MethodGet, Path: "/drive/v3/files/" + google.Seg(f.ID) + "/export", Query: url.Values{"mimeType": {"application/pdf"}}}
		mimeType, name = "application/pdf", strings.TrimSuffix(f.Name, ".pdf")+".pdf"
	}
	resp, err := cl.Do(ctx, call, nil)
	if err != nil {
		return err
	}
	if *total += len(resp.Body); *total > connectors.MaxAttachmentBytes {
		return connectors.Errorf(connectors.CodeRejected, "The files come to more than %d MB, more than Shadway reads at once.", connectors.MaxAttachmentBytes>>20)
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	out["filename"], out["mime_type"] = name, mimeType
	out["content_base64"] = base64.StdEncoding.EncodeToString(resp.Body)
	return nil
}

// fileOut is the declared output of a single file.
func fileOut(f fileWire) map[string]any {
	size, _ := f.Size.Int64()
	return map[string]any{"id": f.ID, "name": f.Name, "web_url": f.Link, "size": size, "parent_id": f.parent()}
}

func folderOut(f fileWire) map[string]any {
	return map[string]any{"id": f.ID, "web_url": f.Link}
}

func content(params map[string]any) ([]byte, error) {
	if b64 := connectors.Str(params, "content_base64"); b64 != "" {
		raw, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, connectors.Errorf(connectors.CodeBadInput, "The file content is not valid base64.")
		}
		return raw, nil
	}
	if text, ok := params["content_text"].(string); ok {
		return []byte(text), nil
	}
	return nil, connectors.Errorf(connectors.CodeBadInput, "Give the file's content as text or base64.")
}

func (c *Connector) create(ctx context.Context, cl *rest.Client, conn connectors.Connection, req connectors.Request, folder bool) (connectors.Response, error) {
	name, err := connectors.Need(req.Params, "name", "The name")
	if err != nil {
		return connectors.Response{}, err
	}
	var body []byte
	mimeType := connectors.Str(req.Params, "mime_type")
	if folder {
		mimeType = folderMime
	} else {
		if body, err = content(req.Params); err != nil {
			return connectors.Response{}, err
		}
		if len(body) > google.MaxUpload {
			return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Files over 5 MB are not supported yet.")
		}
		if mimeType == "" {
			mimeType = http.DetectContentType(body)
		}
	}
	if req.IdempotencyKey == "" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "An idempotency key is required for a change.")
	}
	marker := connectors.Marker(conn, req.IdempotencyKey)
	meta := map[string]any{"name": name, "mimeType": mimeType, "appProperties": map[string]string{markerKey: marker}}
	if p := connectors.Str(req.Params, "parent_id"); p != "" {
		meta["parents"] = []string{p}
	}
	out := fileOut
	if folder {
		out = folderOut
	}
	probe := func(ctx context.Context) (map[string]any, bool, error) {
		f, ok, err := c.byMarker(ctx, cl, marker)
		if err != nil || !ok {
			return nil, false, err
		}
		return out(f), true, nil
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		var f fileWire
		q := url.Values{"fields": {fileFields}, "supportsAllDrives": {"true"}}
		if folder {
			if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: "/drive/v3/files", Query: q, JSON: meta}, &f); err != nil {
				return nil, err
			}
			return out(f), nil
		}
		payload, contentType, err := multipartBody(meta, mimeType, body)
		if err != nil {
			return nil, err
		}
		q.Set("uploadType", "multipart")
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: "/upload/drive/v3/files", Query: q, Body: payload, ContentType: contentType}, &f); err != nil {
			return nil, err
		}
		return out(f), nil
	})
}

// multipartBody builds a multipart/related upload: metadata JSON, then bytes.
func multipartBody(meta map[string]any, mimeType string, content []byte) ([]byte, string, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, "", connectors.Wrap(connectors.CodeBadInput, err, "The file details could not be encoded.")
	}
	part, err := w.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/json; charset=UTF-8"}})
	if err != nil {
		return nil, "", connectors.Wrap(connectors.CodeBadInput, err, "The upload could not be built.")
	}
	_, _ = part.Write(metaJSON)
	part, err = w.CreatePart(textproto.MIMEHeader{"Content-Type": {mimeType}})
	if err != nil {
		return nil, "", connectors.Wrap(connectors.CodeBadInput, err, "The upload could not be built.")
	}
	_, _ = part.Write(content)
	if err := w.Close(); err != nil {
		return nil, "", connectors.Wrap(connectors.CodeBadInput, err, "The upload could not be built.")
	}
	return buf.Bytes(), "multipart/related; boundary=" + w.Boundary(), nil
}

func (c *Connector) move(ctx context.Context, cl *rest.Client, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	id, err := connectors.Need(req.Params, "file_id", "The file")
	if err != nil {
		return connectors.Response{}, err
	}
	dest, newName := connectors.Str(req.Params, "destination_folder_id"), connectors.Str(req.Params, "new_name")
	if dest == "" && newName == "" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Give a folder to move to, a new name, or both.")
	}
	probe := func(ctx context.Context) (map[string]any, bool, error) {
		f, err := c.get(ctx, cl, id)
		if err != nil {
			return nil, false, err
		}
		if (dest == "" || f.parent() == dest) && (newName == "" || f.Name == newName) {
			return fileOut(f), true, nil
		}
		return nil, false, nil
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		current, err := c.get(ctx, cl, id)
		if err != nil {
			return nil, err
		}
		q := url.Values{"fields": {fileFields}, "supportsAllDrives": {"true"}}
		if dest != "" && current.parent() != dest {
			q.Set("addParents", dest)
			if len(current.Parents) > 0 {
				q.Set("removeParents", strings.Join(current.Parents, ","))
			}
		}
		body := map[string]any{}
		if newName != "" {
			body["name"] = newName
		}
		var f fileWire
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPatch, Path: "/drive/v3/files/" + google.Seg(id), Query: q, JSON: body}, &f); err != nil {
			return nil, err
		}
		return fileOut(f), nil
	})
}

type permissionWire struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Role  string `json:"role"`
	Email string `json:"emailAddress"`
}

func (c *Connector) share(ctx context.Context, cl *rest.Client, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	id, err := connectors.Need(req.Params, "file_id", "The file or folder")
	if err != nil {
		return connectors.Response{}, err
	}
	role := connectors.Str(req.Params, "role")
	if role == "" {
		role = "reader"
	}
	if role != "reader" && role != "commenter" && role != "writer" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "role must be reader, commenter or writer.")
	}
	perm := permissionWire{Role: role}
	if anyone, _ := connectors.Bool(req.Params, "anyone"); anyone {
		perm.Type = "anyone"
	} else {
		email, err := connectors.Need(req.Params, "email", "The person's email address")
		if err != nil {
			return connectors.Response{}, err
		}
		perm.Type, perm.Email = "user", strings.ToLower(email)
	}
	out := func(p permissionWire) map[string]any {
		return map[string]any{"id": id, "permission_id": p.ID, "role": p.Role, "email": p.Email}
	}
	probe := func(ctx context.Context) (map[string]any, bool, error) {
		var list struct {
			Permissions []permissionWire `json:"permissions"`
		}
		q := url.Values{"fields": {"permissions(id,type,role,emailAddress)"}, "supportsAllDrives": {"true"}}
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/drive/v3/files/" + google.Seg(id) + "/permissions", Query: q}, &list); err != nil {
			return nil, false, err
		}
		for _, p := range list.Permissions {
			if p.Type == perm.Type && p.Role == perm.Role && strings.EqualFold(p.Email, perm.Email) {
				return out(p), true, nil
			}
		}
		return nil, false, nil
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		// A share is a target state: an existing grant is reused, not doubled.
		if existing, ok, err := probe(ctx); err != nil || ok {
			return existing, err
		}
		notify, _ := connectors.Bool(req.Params, "notify")
		q := url.Values{"sendNotificationEmail": {boolText(notify && perm.Type == "user")}, "supportsAllDrives": {"true"}}
		body := map[string]any{"type": perm.Type, "role": perm.Role}
		if perm.Email != "" {
			body["emailAddress"] = perm.Email
		}
		var p permissionWire
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: "/drive/v3/files/" + google.Seg(id) + "/permissions", Query: q, JSON: body}, &p); err != nil {
			return nil, err
		}
		if p.Role == "" {
			p.Role, p.Email = perm.Role, perm.Email
		}
		return out(p), nil
	})
}

func boolText(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// Verify implements connectors.Connector.
func (c *Connector) Verify(ctx context.Context, conn connectors.Connection, req connectors.Request, prior connectors.Response) (connectors.Observation, error) {
	id := connectors.Str(prior.Output, "id")
	if id == "" {
		return connectors.Observation{}, connectors.Errorf(connectors.CodeBadInput, "The earlier result has no file id to verify.")
	}
	f, err := c.get(ctx, c.client(conn), id)
	if connectors.CodeOf(err) == connectors.CodeNotFound {
		return connectors.Observation{}, nil
	}
	if err != nil {
		return connectors.Observation{}, err
	}
	if f.Trashed {
		return connectors.Observation{}, nil
	}
	var mismatches []string
	switch req.Operation {
	case connectors.OpCreate:
		if f.Name != connectors.Str(req.Params, "name") {
			mismatches = append(mismatches, "name")
		}
		if req.Object == "file" {
			if body, err := content(req.Params); err == nil {
				if size, _ := f.Size.Int64(); size != int64(len(body)) {
					mismatches = append(mismatches, "size")
				}
			}
		}
	case connectors.OpUpdate:
		if d := connectors.Str(req.Params, "destination_folder_id"); d != "" && f.parent() != d {
			mismatches = append(mismatches, "parent_id")
		}
		if n := connectors.Str(req.Params, "new_name"); n != "" && f.Name != n {
			mismatches = append(mismatches, "name")
		}
	}
	return connectors.Observation{Found: true, Matches: len(mismatches) == 0, Mismatches: mismatches, Output: fileOut(f)}, nil
}

// Poll implements connectors.Poller for file_changed from a changes page
// token.
func (c *Connector) Poll(ctx context.Context, conn connectors.Connection, w connectors.Watch, cursor string) (connectors.PollResult, error) {
	cl := c.client(conn)
	if cursor == "" {
		token, err := google.StartPageToken(ctx, cl)
		return connectors.PollResult{Cursor: token}, err
	}
	var out struct {
		Changes []struct {
			FileID  string   `json:"fileId"`
			Removed bool     `json:"removed"`
			File    fileWire `json:"file"`
		} `json:"changes"`
		Next     string `json:"nextPageToken"`
		NewStart string `json:"newStartPageToken"`
	}
	q := url.Values{"pageToken": {cursor}, "pageSize": {"100"}, "supportsAllDrives": {"true"}, "includeItemsFromAllDrives": {"true"},
		"fields": {"nextPageToken,newStartPageToken,changes(fileId,removed,file(" + fileFields + "))"}}
	_, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: "/drive/v3/changes", Query: q}, &out)
	if connectors.CodeOf(err) == connectors.CodeNotFound || connectors.CodeOf(err) == connectors.CodeBadInput {
		// An expired page token: take a new baseline.
		token, err := google.StartPageToken(ctx, cl)
		return connectors.PollResult{Cursor: token}, err
	}
	if err != nil {
		return connectors.PollResult{}, err
	}
	res := connectors.PollResult{Cursor: out.NewStart}
	if out.Next != "" {
		res.Cursor, res.More = out.Next, true
	}
	for _, ch := range out.Changes {
		f := ch.File
		if ch.Removed || f.Trashed || f.MimeType == folderMime || f.ID == "" {
			continue
		}
		if folder := w.Params["folder_id"]; folder != "" && f.parent() != folder {
			continue
		}
		res.Events = append(res.Events, connectors.TriggerEvent{
			Trigger: w.Trigger, ItemID: f.ID, Key: "file:" + f.ID + ":" + f.Version, Data: fileOut(f),
		})
	}
	return res, nil
}

// Subscribe implements connectors.Subscriber with a changes channel.
func (c *Connector) Subscribe(ctx context.Context, conn connectors.Connection, w connectors.Watch, target connectors.WebhookTarget) (connectors.Subscription, error) {
	return google.WatchChanges(ctx, c.client(conn), w.Trigger, target)
}

// Renew implements connectors.Subscriber. Drive channels cannot be extended,
// so renewal opens a new channel and stops the old one. The new channel keeps
// the watch's delivery address and token, which the old subscription does
// not carry; the connections service re-subscribes when renewal reports
// not_found, so Renew asks for exactly that.
func (c *Connector) Renew(ctx context.Context, conn connectors.Connection, sub connectors.Subscription, _ time.Time) (connectors.Subscription, error) {
	if err := google.StopChannel(ctx, c.client(conn), sub); err != nil {
		return connectors.Subscription{}, err
	}
	return connectors.Subscription{}, connectors.Errorf(connectors.CodeNotFound, "Drive channels are renewed by opening a new one.")
}

// Unsubscribe implements connectors.Subscriber.
func (c *Connector) Unsubscribe(ctx context.Context, conn connectors.Connection, sub connectors.Subscription) error {
	return google.StopChannel(ctx, c.client(conn), sub)
}

// Accept implements connectors.Subscriber.
func (c *Connector) Accept(sub connectors.Subscription, secret string, d connectors.Delivery) (connectors.Acceptance, error) {
	return google.AcceptChannel(sub, secret, d)
}

// Test implements connectors.Tester.
func (c *Connector) Test(ctx context.Context, conn connectors.Connection) (connectors.TestResult, error) {
	return google.Test(ctx, c.client(conn), "/drive/v3/about?fields=user", "Can't reach your Google Drive. Grant access to your files.")
}
