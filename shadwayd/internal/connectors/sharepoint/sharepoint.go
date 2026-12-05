// Package sharepoint is the SharePoint and OneDrive connector: folders and
// files in document libraries and personal drives, through Microsoft Graph.
//
// Objects. folder: look up (with its contents), create. file: look up (by
// id, by path, or by search), create (upload up to 4 MB), update (move or
// rename). Extra operation: share_link creates a sharing link.
//
// Scopes. Site (optional) → drive → folder.
//
// Idempotency.
//   - Creating a folder is natural: Graph refuses a duplicate name, and the
//     existing folder is returned.
//   - Uploading is lookup_before_create by path: a file uploaded with
//     if_exists=fail is found by its folder and name, and an interrupted
//     upload is adopted only when the file there has the uploaded size.
//     With if_exists=replace the upload is natural.
//   - Moving or renaming is natural (the target state is re-read).
//   - A sharing link is natural: Graph returns the existing link of the same
//     type and scope.
//
// Every write still claims its idempotency key first, so a replay sends
// nothing.
//
// Trigger. file_changed fires for each new version of a file in a drive
// (optionally one folder): a Graph change notification on the drive root
// nudges a delta query, which is also the backstop.
package sharepoint

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/msgraph"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/rest"
)

// ID is the connector id.
const ID = "microsoft_sharepoint"

// Connector is the SharePoint and OneDrive adapter.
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

func f(key, label string, typ connectors.FieldType, role string, ops ...string) connectors.Field {
	return connectors.Field{Key: key, Label: label, Type: typ, Role: role, Operations: ops}
}

func manifest(o msgraph.Options) connectors.Manifest {
	lookup, create, update := connectors.OpLookup, connectors.OpCreate, connectors.OpUpdate
	out := func(key, label string, typ connectors.FieldType) connectors.Field {
		fl := f(key, label, typ, connectors.RoleNone)
		fl.ReadOnly = true
		return fl
	}
	drive := connectors.Field{Key: "drive_id", Location: true, Label: "Drive", Type: connectors.TypeString, Role: connectors.RoleNone, Required: true}
	return connectors.Manifest{
		ID: ID, Name: "SharePoint & OneDrive", Domain: msgraph.Domain, Family: msgraph.Family, Status: connectors.StatusAvailable,
		Description: "Find, upload, move and share files and folders in SharePoint document libraries and OneDrive.",
		Auth: msgraph.Auth(o, []connectors.OAuthScope{
			{Name: "Files.ReadWrite.All", Purpose: "Read, upload, move and share files you can access."},
			{Name: "Sites.Read.All", Purpose: "List your organization's SharePoint sites and libraries."},
		}, true, "one_drive"),
		Scopes: []connectors.ScopeLevel{
			{Key: "site", Label: "SharePoint site", Optional: true, Description: "Leave empty for your own OneDrive."},
			{Key: "drive", Label: "Document library", Parent: "site"},
			{Key: "folder", Label: "Folder", Parent: "drive", Optional: true},
		},
		Metadata: connectors.MetadataSource{Kind: connectors.MetadataEndpoint, Description: "Sites, libraries and folders are listed live; file and folder fields are fixed."},
		Objects: []connectors.Object{
			{
				Name: "folder", Label: "Folder", Operations: []string{lookup, create},
				Fields: []connectors.Field{
					drive,
					connectors.Location(f("folder_id", "Folder", connectors.TypeString, connectors.RoleRecord, lookup)),
					connectors.Location(f("path", "Path", connectors.TypeString, connectors.RoleRecord, lookup)),
					connectors.Location(f("parent_id", "Parent folder", connectors.TypeString, connectors.RoleRecord, create)),
					f("name", "Name", connectors.TypeString, connectors.RoleRecord, create),
					out("id", "ID", connectors.TypeString), out("web_url", "Link", connectors.TypeURL),
					out("items", "Contents", connectors.TypeList), out("count", "Count", connectors.TypeInteger),
				},
				Idempotency: connectors.Idempotency{Strategy: connectors.IdempotencyNatural,
					Notes: "Graph refuses a second folder with the same name in the same parent; the existing folder is returned."},
				Effects: map[string]connectors.EffectType{connectors.OpCreate: connectors.EffectCreate},
				Verify:  map[string]connectors.VerifyTemplate{create: {Operation: lookup, By: "id", Compare: []string{"name"}}},
			},
			{
				Name: "file", Label: "File", Operations: []string{lookup, create, update},
				Fields: []connectors.Field{
					drive,
					connectors.Location(f("item_id", "File", connectors.TypeString, connectors.RoleRecord, lookup, update)),
					connectors.Location(f("path", "Path", connectors.TypeString, connectors.RoleRecord, lookup)),
					f("query", "Search", connectors.TypeString, connectors.RoleFreeText, lookup),
					// A look-up with content returns each file's bytes as
					// content_base64, so it can be attached or copied.
					connectors.Describe(connectors.ContentSwitch(f("with_content", "With content", connectors.TypeBoolean, connectors.RoleNone, lookup)),
						"Set to true to read each file's content (content_base64), as attaching or copying a file needs."),
					connectors.Location(f("parent_id", "Folder", connectors.TypeString, connectors.RoleRecord, create, lookup)),
					f("name", "File name", connectors.TypeString, connectors.RoleRecord, create, lookup),
					f("content_text", "Text content", connectors.TypeString, connectors.RoleFreeText, create),
					f("content_base64", "File content (base64)", connectors.TypeFile, connectors.RoleNone, create),
					f("if_exists", "If the name is taken", connectors.TypeString, connectors.RoleNone, create),
					connectors.Location(f("destination_folder_id", "Move to folder", connectors.TypeString, connectors.RoleRecord, update)),
					f("new_name", "New name", connectors.TypeString, connectors.RoleRecord, update),
					out("id", "ID", connectors.TypeString),
					out("web_url", "Link", connectors.TypeURL), out("size", "Size", connectors.TypeInteger),
					out("files", "Files", connectors.TypeList),
					out("count", "Count", connectors.TypeInteger),
				},
				Idempotency: connectors.Idempotency{Strategy: connectors.IdempotencyLookupBeforeCreate, Marker: "folder + file name",
					Notes: "An upload that must not overwrite (if_exists=fail, the default) is found by folder and name; an interrupted upload is adopted only when the file found has the uploaded size. " +
						"Replace uploads, moves and renames set a target state and are natural."},
				Effects: map[string]connectors.EffectType{connectors.OpCreate: connectors.EffectCreate, connectors.OpUpdate: connectors.EffectModify},
				Verify: map[string]connectors.VerifyTemplate{
					create: {Operation: lookup, By: "id", Compare: []string{"name", "size"}},
					update: {Operation: lookup, By: "id", Compare: []string{"parent_id", "name"}},
				},
			},
		},
		Operations: []connectors.Operation{{
			Name: "share_link", Label: "Create a sharing link", Method: http.MethodPost, Path: "/drives/{drive_id}/items/{item_id}/createLink", Idempotent: true, Effect: connectors.EffectChangeAccess,
			Description: "Returns a view or edit link; an existing link of the same type and scope is reused.",
			Fields: []connectors.Field{
				drive, connectors.Location(f("item_id", "File or folder", connectors.TypeString, connectors.RoleRecord)),
				f("link_type", "Link type", connectors.TypeString, connectors.RoleNone),
				f("link_scope", "Who can use it", connectors.TypeString, connectors.RoleRecipient),
			},
		}},
		Triggers: []connectors.Trigger{{
			Key: "file_changed", Label: "File added or changed", Object: "file", Kind: connectors.TriggerWebhook,
			Description: "Fires once for each new version of a file. Params: drive_id, and optionally folder_id.",
			Webhook: &connectors.WebhookSpec{
				Subscribe:          "Graph change notification on the drive root (changeType updated).",
				Verification:       "Validation token handshake at subscribe; clientState on every notification.",
				MaxLifetimeMinutes: 41760, RenewBeforeMinutes: 2880,
			},
			Poll: connectors.PollSpec{Cursor: "drive delta link", PageSize: 100, IntervalSeconds: 900},
		}},
		Limits: msgraph.Limits(),
		Errors: msgraph.ErrorRules(),
		Tools: []connectors.Tool{
			{Name: "sharepoint.find_folder", Object: "folder", Operation: connectors.OpLookup, Description: "List what is in a folder."},
			{Name: "sharepoint.create_folder", Object: "folder", Operation: connectors.OpCreate, Description: "Create a folder."},
			{Name: "sharepoint.find_file", Object: "file", Operation: connectors.OpLookup, Description: "Find files by name, path or search."},
			{Name: "sharepoint.upload", Object: "file", Operation: connectors.OpCreate, Description: "Upload a file to a folder."},
			{Name: "sharepoint.move", Object: "file", Operation: connectors.OpUpdate, Description: "Move or rename a file."},
			{Name: "sharepoint.share_link", Object: "file", Operation: connectors.OpCall, Call: "share_link", Description: "Create a sharing link for a file or folder."},
		},
		Templates: []connectors.Template{
			{ID: "file_attachment", Name: "File a document in a folder", Kind: connectors.TemplateAction,
				Description: "Uploads a document into a SharePoint folder and returns its link.",
				Graph:       json.RawMessage(`{"version":1,"nodes":[{"id":"upload","type":"connector","connector":"microsoft_sharepoint","object":"file","operation":"create","params":{"name":"{{input.file_name}}","content_base64":"{{input.file}}"}},{"id":"verify","type":"verify","of":"upload"}],"edges":[{"from":"upload","to":"verify"}]}`)},
			{ID: "new_file_notice", Name: "React to new files in a folder", Kind: connectors.TemplateAutomation,
				Description: "When a file lands in a folder, start a job with its name and link.",
				Graph:       json.RawMessage(`{"version":1,"trigger":{"connector":"microsoft_sharepoint","trigger":"file_changed"},"nodes":[{"id":"agent","type":"agent","instructions":"Review the new file and route it."}],"edges":[]}`)},
		},
		Notes: "Uploads over 4 MB need Graph upload sessions and are refused for now. Through the auth broker, uploads carry text content only.",
	}
}

func (c *Connector) client(conn connectors.Connection) *rest.Client { return msgraph.Client(c.o, conn) }

type itemWire struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	WebURL string `json:"webUrl"`
	Size   int64  `json:"size"`
	CTag   string `json:"cTag"`
	Folder *struct {
		ChildCount int `json:"childCount"`
	} `json:"folder"`
	File    *json.RawMessage `json:"file"`
	Deleted *json.RawMessage `json:"deleted"`
	Parent  struct {
		ID      string `json:"id"`
		DriveID string `json:"driveId"`
	} `json:"parentReference"`
	Modified string `json:"lastModifiedDateTime"`
}

func (w itemWire) summary() map[string]any {
	return map[string]any{"id": w.ID, "name": w.Name, "web_url": w.WebURL, "size": w.Size, "parent_id": w.Parent.ID}
}

func drivePath(drive string) string { return "/drives/" + msgraph.Seg(drive) }

func (c *Connector) item(ctx context.Context, cl *rest.Client, drive, id string) (itemWire, error) {
	var out itemWire
	_, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: drivePath(drive) + "/items/" + msgraph.Seg(id)}, &out)
	return out, err
}

func (c *Connector) child(ctx context.Context, cl *rest.Client, drive, parent, name string) (itemWire, bool, error) {
	var out itemWire
	path := drivePath(drive) + "/items/" + msgraph.Seg(parent) + ":/" + msgraph.Seg(name) + ":"
	_, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: path}, &out)
	if connectors.CodeOf(err) == connectors.CodeNotFound {
		return itemWire{}, false, nil
	}
	return out, err == nil, err
}

func (c *Connector) byPath(ctx context.Context, cl *rest.Client, drive, path string) (itemWire, error) {
	var out itemWire
	p := strings.Trim(path, "/")
	segs := strings.Split(p, "/")
	for i := range segs {
		segs[i] = msgraph.Seg(segs[i])
	}
	_, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: drivePath(drive) + "/root:/" + strings.Join(segs, "/") + ":"}, &out)
	return out, err
}

func (c *Connector) children(ctx context.Context, cl *rest.Client, drive, folder string) ([]itemWire, bool, error) {
	start := drivePath(drive) + "/root/children"
	if folder != "" {
		start = drivePath(drive) + "/items/" + msgraph.Seg(folder) + "/children"
	}
	return rest.Collect(ctx, 1000, func(ctx context.Context, next string) (rest.Page[itemWire], error) {
		link := start
		if next != "" {
			link = next
		}
		var out struct {
			Value []itemWire `json:"value"`
			Next  string     `json:"@odata.nextLink"`
		}
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: link}, &out); err != nil {
			return rest.Page[itemWire]{}, err
		}
		return rest.Page[itemWire]{Items: out.Value, Next: out.Next}, nil
	})
}

// Metadata implements connectors.Connector.
func (c *Connector) Metadata(ctx context.Context, conn connectors.Connection, scope connectors.Scope) (connectors.Catalog, error) {
	return msgraph.Browse(ctx, c.client(conn), scope, "file", "", func(ctx context.Context, cl *rest.Client, sel map[string]string) (connectors.Catalog, error) {
		switch scope.Level {
		case "folder":
			if sel["drive"] == "" {
				return connectors.Catalog{}, connectors.Errorf(connectors.CodeBadInput, "Pick a document library first.")
			}
			items, truncated, err := c.children(ctx, cl, sel["drive"], sel["folder"])
			if err != nil {
				return connectors.Catalog{}, err
			}
			cat := connectors.Catalog{Level: "folder", Truncated: truncated}
			for _, it := range items {
				if it.Folder != nil {
					cat.Options = append(cat.Options, connectors.Option{ID: it.ID, Label: it.Name, Detail: it.WebURL})
				}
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
	})
}

// Do implements connectors.Connector.
func (c *Connector) Do(ctx context.Context, conn connectors.Connection, req connectors.Request) (connectors.Response, error) {
	drive, err := connectors.Need(req.Params, "drive_id", "The drive")
	if err != nil {
		return connectors.Response{}, err
	}
	cl := c.client(conn)
	switch req.Object + "." + req.Operation {
	case "folder.lookup":
		return c.lookupFolder(ctx, cl, drive, req.Params)
	case "folder.create":
		return c.createFolder(ctx, cl, conn, drive, req)
	case "file.lookup":
		return c.lookupFile(ctx, cl, drive, req.Params)
	case "file.create":
		return c.upload(ctx, cl, conn, drive, req)
	case "file.update":
		return c.move(ctx, cl, conn, drive, req)
	case "file.call", "folder.call":
		if connectors.Str(req.Params, "operation") == "share_link" {
			return c.shareLink(ctx, cl, conn, drive, req)
		}
	}
	return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "SharePoint cannot %s a %s.", req.Operation, req.Object)
}

func (c *Connector) lookupFolder(ctx context.Context, cl *rest.Client, drive string, params map[string]any) (connectors.Response, error) {
	var folder itemWire
	var err error
	switch {
	case connectors.Str(params, "folder_id") != "":
		folder, err = c.item(ctx, cl, drive, connectors.Str(params, "folder_id"))
	case connectors.Str(params, "path") != "":
		folder, err = c.byPath(ctx, cl, drive, connectors.Str(params, "path"))
	default:
		_, err = cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: drivePath(drive) + "/root"}, &folder)
	}
	if err != nil {
		return connectors.Response{}, err
	}
	if folder.Folder == nil {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "That item is a file, not a folder.")
	}
	items, _, err := c.children(ctx, cl, drive, folder.ID)
	if err != nil {
		return connectors.Response{}, err
	}
	list := make([]any, 0, len(items))
	for _, it := range items {
		s := it.summary()
		s["folder"] = it.Folder != nil
		list = append(list, s)
	}
	return connectors.Response{Output: map[string]any{"id": folder.ID, "web_url": folder.WebURL, "items": list, "count": len(list)}}, nil
}

func (c *Connector) createFolder(ctx context.Context, cl *rest.Client, conn connectors.Connection, drive string, req connectors.Request) (connectors.Response, error) {
	name, err := connectors.Need(req.Params, "name", "The folder name")
	if err != nil {
		return connectors.Response{}, err
	}
	parent := connectors.Str(req.Params, "parent_id")
	if parent == "" {
		var root itemWire
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: drivePath(drive) + "/root"}, &root); err != nil {
			return connectors.Response{}, err
		}
		parent = root.ID
	}
	existing := func(ctx context.Context) (map[string]any, bool, error) {
		it, ok, err := c.child(ctx, cl, drive, parent, name)
		if err != nil || !ok {
			return nil, false, err
		}
		if it.Folder == nil {
			return nil, false, connectors.Errorf(connectors.CodeRejected, "A file named %q is already there.", name)
		}
		return folderOut(it), true, nil
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, existing, func(ctx context.Context) (map[string]any, error) {
		var out itemWire
		body := map[string]any{"name": name, "folder": map[string]any{}, "@microsoft.graph.conflictBehavior": "fail"}
		resp, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: drivePath(drive) + "/items/" + msgraph.Seg(parent) + "/children", JSON: body, Accept: []int{http.StatusConflict}}, &out)
		if err != nil {
			return nil, err
		}
		if resp.Status == http.StatusConflict {
			found, ok, err := existing(ctx)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, connectors.Errorf(connectors.CodeRejected, "An item named %q is already there.", name)
			}
			return found, nil
		}
		return folderOut(out), nil
	})
}

func folderOut(it itemWire) map[string]any {
	return map[string]any{"id": it.ID, "web_url": it.WebURL}
}

func (c *Connector) lookupFile(ctx context.Context, cl *rest.Client, drive string, params map[string]any) (connectors.Response, error) {
	withContent, _ := connectors.Bool(params, "with_content")
	one := func(it itemWire, err error) (connectors.Response, error) {
		if err != nil {
			return connectors.Response{}, err
		}
		out := it.summary()
		if withContent {
			if err := c.readContent(ctx, cl, drive, it, out, new(int)); err != nil {
				return connectors.Response{}, err
			}
		}
		return connectors.Response{Output: map[string]any{"files": []any{out}, "count": 1}}, nil
	}
	switch {
	case connectors.Str(params, "item_id") != "":
		return one(c.item(ctx, cl, drive, connectors.Str(params, "item_id")))
	case connectors.Str(params, "path") != "":
		return one(c.byPath(ctx, cl, drive, connectors.Str(params, "path")))
	}
	q, err := connectors.Need(params, "query", "A file id, path or search")
	if err != nil {
		return connectors.Response{}, err
	}
	var out struct {
		Value []itemWire `json:"value"`
	}
	if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: drivePath(drive) + "/root/search(q='" + msgraph.Quote(q) + "')"}, &out); err != nil {
		return connectors.Response{}, err
	}
	files := make([]any, 0, len(out.Value))
	total := 0
	for _, it := range out.Value {
		if it.File == nil {
			continue
		}
		if withContent && len(files) == maxContentFiles {
			return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput,
				"More than %d files match; Shadway reads the content of at most %d at once. Narrow the search.", maxContentFiles, maxContentFiles)
		}
		row := it.summary()
		if withContent {
			if err := c.readContent(ctx, cl, drive, it, row, &total); err != nil {
				return connectors.Response{}, err
			}
		}
		files = append(files, row)
	}
	return connectors.Response{Output: map[string]any{"files": files, "count": len(files)}}, nil
}

// maxContentFiles bounds how many files one look-up reads the content of.
const maxContentFiles = 10

// readContent adds a file's bytes to its record. total counts the bytes
// read so far across one look-up.
func (c *Connector) readContent(ctx context.Context, cl *rest.Client, drive string, it itemWire, out map[string]any, total *int) error {
	if it.File == nil {
		return connectors.Errorf(connectors.CodeBadInput, "%q is a folder, not a file.", it.Name)
	}
	resp, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: drivePath(drive) + "/items/" + msgraph.Seg(it.ID) + "/content"}, nil)
	if err != nil {
		return err
	}
	if *total += len(resp.Body); *total > connectors.MaxAttachmentBytes {
		return connectors.Errorf(connectors.CodeRejected, "The files come to more than %d MB, more than Shadway reads at once.", connectors.MaxAttachmentBytes>>20)
	}
	mimeType := mime.TypeByExtension(path.Ext(it.Name))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	out["filename"], out["mime_type"] = it.Name, mimeType
	out["content_base64"] = base64.StdEncoding.EncodeToString(resp.Body)
	return nil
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

func (c *Connector) upload(ctx context.Context, cl *rest.Client, conn connectors.Connection, drive string, req connectors.Request) (connectors.Response, error) {
	name, err := connectors.Need(req.Params, "name", "The file name")
	if err != nil {
		return connectors.Response{}, err
	}
	if strings.ContainsAny(name, `/\:*?"<>|`) {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "The file name has characters SharePoint does not allow.")
	}
	body, err := content(req.Params)
	if err != nil {
		return connectors.Response{}, err
	}
	if len(body) > msgraph.MaxSimpleUpload {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Files over 4 MB are not supported yet.")
	}
	conflict := connectors.Str(req.Params, "if_exists")
	switch conflict {
	case "":
		conflict = "fail"
	case "fail", "replace", "rename":
	default:
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "if_exists must be fail, replace or rename.")
	}
	parent := connectors.Str(req.Params, "parent_id")
	if parent == "" {
		var root itemWire
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: drivePath(drive) + "/root"}, &root); err != nil {
			return connectors.Response{}, err
		}
		parent = root.ID
	}
	var probe connectors.Probe
	if conflict != "rename" {
		probe = func(ctx context.Context) (map[string]any, bool, error) {
			it, ok, err := c.child(ctx, cl, drive, parent, name)
			if err != nil || !ok {
				return nil, false, err
			}
			if it.Size != int64(len(body)) {
				return nil, false, connectors.Errorf(connectors.CodeUnknownOutcome, "A file with this name exists but is not the one uploaded.")
			}
			return fileOut(it), true, nil
		}
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		path := drivePath(drive) + "/items/" + msgraph.Seg(parent) + ":/" + msgraph.Seg(name) + ":/content"
		var out itemWire
		_, err := cl.Do(ctx, rest.Call{Method: http.MethodPut, Path: path, Body: body, ContentType: "application/octet-stream",
			Query: url.Values{"@microsoft.graph.conflictBehavior": {conflict}}, Unsafe: conflict != "replace"}, &out)
		if err != nil {
			return nil, err
		}
		return fileOut(out), nil
	})
}

func fileOut(it itemWire) map[string]any {
	return map[string]any{"id": it.ID, "name": it.Name, "web_url": it.WebURL, "size": it.Size, "parent_id": it.Parent.ID}
}

func (c *Connector) move(ctx context.Context, cl *rest.Client, conn connectors.Connection, drive string, req connectors.Request) (connectors.Response, error) {
	id, err := connectors.Need(req.Params, "item_id", "The file")
	if err != nil {
		return connectors.Response{}, err
	}
	dest, newName := connectors.Str(req.Params, "destination_folder_id"), connectors.Str(req.Params, "new_name")
	if dest == "" && newName == "" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "Give a folder to move to, a new name, or both.")
	}
	probe := func(ctx context.Context) (map[string]any, bool, error) {
		it, err := c.item(ctx, cl, drive, id)
		if err != nil {
			return nil, false, err
		}
		if (dest == "" || it.Parent.ID == dest) && (newName == "" || it.Name == newName) {
			return fileOut(it), true, nil
		}
		return nil, false, nil
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		body := map[string]any{}
		if dest != "" {
			body["parentReference"] = map[string]any{"id": dest}
		}
		if newName != "" {
			body["name"] = newName
		}
		var out itemWire
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPatch, Path: drivePath(drive) + "/items/" + msgraph.Seg(id), JSON: body}, &out); err != nil {
			return nil, err
		}
		return fileOut(out), nil
	})
}

type permissionWire struct {
	ID   string `json:"id"`
	Link struct {
		Type   string `json:"type"`
		Scope  string `json:"scope"`
		WebURL string `json:"webUrl"`
	} `json:"link"`
}

func (c *Connector) shareLink(ctx context.Context, cl *rest.Client, conn connectors.Connection, drive string, req connectors.Request) (connectors.Response, error) {
	id, err := connectors.Need(req.Params, "item_id", "The file or folder")
	if err != nil {
		return connectors.Response{}, err
	}
	linkType, scope := connectors.Str(req.Params, "link_type"), connectors.Str(req.Params, "link_scope")
	if linkType == "" {
		linkType = "view"
	}
	if scope == "" {
		scope = "organization"
	}
	if linkType != "view" && linkType != "edit" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "link_type must be view or edit.")
	}
	if scope != "organization" && scope != "anonymous" && scope != "users" {
		return connectors.Response{}, connectors.Errorf(connectors.CodeBadInput, "link_scope must be organization, anonymous or users.")
	}
	linkOut := func(p permissionWire) map[string]any {
		return map[string]any{"id": id, "web_url": p.Link.WebURL, "link_type": p.Link.Type, "link_scope": p.Link.Scope}
	}
	probe := func(ctx context.Context) (map[string]any, bool, error) {
		var out struct {
			Value []permissionWire `json:"value"`
		}
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodGet, Path: drivePath(drive) + "/items/" + msgraph.Seg(id) + "/permissions"}, &out); err != nil {
			return nil, false, err
		}
		for _, p := range out.Value {
			if p.Link.Type == linkType && p.Link.Scope == scope {
				return linkOut(p), true, nil
			}
		}
		return nil, false, nil
	}
	return connectors.Once(ctx, c.o.Effects, conn, req, probe, func(ctx context.Context) (map[string]any, error) {
		var p permissionWire
		body := map[string]any{"type": linkType, "scope": scope}
		if _, err := cl.Do(ctx, rest.Call{Method: http.MethodPost, Path: drivePath(drive) + "/items/" + msgraph.Seg(id) + "/createLink", JSON: body}, &p); err != nil {
			return nil, err
		}
		return linkOut(p), nil
	})
}

// Verify implements connectors.Connector.
func (c *Connector) Verify(ctx context.Context, conn connectors.Connection, req connectors.Request, prior connectors.Response) (connectors.Observation, error) {
	drive, err := connectors.Need(req.Params, "drive_id", "The drive")
	if err != nil {
		return connectors.Observation{}, err
	}
	id := connectors.Str(prior.Output, "id")
	if id == "" {
		return connectors.Observation{}, connectors.Errorf(connectors.CodeBadInput, "The earlier result has no item id to verify.")
	}
	it, err := c.item(ctx, c.client(conn), drive, id)
	if connectors.CodeOf(err) == connectors.CodeNotFound {
		return connectors.Observation{}, nil
	}
	if err != nil {
		return connectors.Observation{}, err
	}
	var mismatches []string
	switch req.Object + "." + req.Operation {
	case "folder.create":
		if it.Name != connectors.Str(req.Params, "name") {
			mismatches = append(mismatches, "name")
		}
	case "file.create":
		if it.Name != connectors.Str(req.Params, "name") && connectors.Str(req.Params, "if_exists") != "rename" {
			mismatches = append(mismatches, "name")
		}
		if body, err := content(req.Params); err == nil && it.Size != int64(len(body)) {
			mismatches = append(mismatches, "size")
		}
	case "file.update":
		if d := connectors.Str(req.Params, "destination_folder_id"); d != "" && it.Parent.ID != d {
			mismatches = append(mismatches, "parent_id")
		}
		if n := connectors.Str(req.Params, "new_name"); n != "" && it.Name != n {
			mismatches = append(mismatches, "name")
		}
	}
	return connectors.Observation{Found: true, Matches: len(mismatches) == 0, Mismatches: mismatches, Output: fileOut(it)}, nil
}

// Poll implements connectors.Poller for file_changed with a drive delta.
func (c *Connector) Poll(ctx context.Context, conn connectors.Connection, w connectors.Watch, cursor string) (connectors.PollResult, error) {
	drive := w.Params["drive_id"]
	if drive == "" {
		return connectors.PollResult{}, connectors.Errorf(connectors.CodeBadInput, "The drive is required.")
	}
	items, next, more, err := msgraph.DeltaPoll(ctx, c.client(conn), drivePath(drive)+"/root/delta?token=latest", cursor)
	if err != nil {
		return connectors.PollResult{}, err
	}
	res := connectors.PollResult{Cursor: next, More: more}
	for _, raw := range items {
		var it itemWire
		if json.Unmarshal(raw, &it) != nil || it.File == nil || it.Deleted != nil {
			continue
		}
		if folder := w.Params["folder_id"]; folder != "" && it.Parent.ID != folder {
			continue
		}
		res.Events = append(res.Events, connectors.TriggerEvent{
			Trigger: w.Trigger, ItemID: it.ID, Key: "item:" + it.ID + ":" + connectors.Digest(it.CTag+it.Modified),
			Data: fileOut(it),
		})
	}
	return res, nil
}

// Subscribe implements connectors.Subscriber on the drive root.
func (c *Connector) Subscribe(ctx context.Context, conn connectors.Connection, w connectors.Watch, target connectors.WebhookTarget) (connectors.Subscription, error) {
	drive := w.Params["drive_id"]
	if drive == "" {
		return connectors.Subscription{}, connectors.Errorf(connectors.CodeBadInput, "The drive is required.")
	}
	return msgraph.Subscribe(ctx, c.client(conn), w.Trigger, drivePath(drive)+"/root", "updated", target)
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
	return msgraph.Test(ctx, c.client(conn), "/me/drive", "Can't open your OneDrive. Grant Files.ReadWrite.All.")
}
