package author

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// App is a connected app as the model sees it: what it can do and the
// parameters each operation takes.
type App struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Objects    []AppObject `json:"objects,omitempty"`
	Operations []AppCall   `json:"operations,omitempty"`
}

// AppObject is one object and the operations it offers, each with what it
// does.
type AppObject struct {
	Name    string            `json:"name"`
	Does    map[string]string `json:"does"`
	Fields  []AppField        `json:"fields"`
	Dynamic bool              `json:"columns_from_the_account,omitempty"`
}

// AppCall is an extra operation a call_api step names.
type AppCall struct {
	Name   string     `json:"name"`
	Does   string     `json:"does"`
	Fields []AppField `json:"fields"`
}

// AppField is one parameter. Location marks where a record lives or which
// record is targeted; a fixed location is how the action works, a fixed
// value anywhere else is part of what it promises.
type AppField struct {
	Key        string   `json:"key"`
	Type       string   `json:"type"`
	Required   bool     `json:"required,omitempty"`
	Location   bool     `json:"location,omitempty"`
	Returned   bool     `json:"returned,omitempty"`
	Operations []string `json:"operations,omitempty"`
	// Files is a list of file records (filename, mime_type,
	// content_base64): pass an attachment or file look-up's records.
	Files bool `json:"list_of_files,omitempty"`
	// About is what the field means, when the app says.
	About string `json:"about,omitempty"`
}

// AppsFrom describes the registry's apps that the workspace has connected.
func AppsFrom(reg connectors.Registry, store *storage.Store) func(ctx context.Context, orgID, mode string) ([]App, error) {
	return func(ctx context.Context, orgID, mode string) ([]App, error) {
		conns, err := store.ListConnections(ctx, orgID, mode, "", nil, "", 200)
		if err != nil {
			return nil, err
		}
		var out []App
		for _, c := range conns {
			if c.Status != "active" || slices.ContainsFunc(out, func(a App) bool { return a.ID == c.ConnectorID }) {
				continue
			}
			conn, ok := reg.Get(c.ConnectorID)
			if !ok {
				continue
			}
			out = append(out, describe(conn.Manifest()))
		}
		return out, nil
	}
}

func describe(m connectors.Manifest) App {
	app := App{ID: m.ID, Name: m.Name}
	for _, o := range m.Objects {
		obj := AppObject{Name: o.Name, Does: map[string]string{}, Dynamic: o.Dynamic}
		for _, op := range o.Operations {
			e, _ := m.EffectOf(o.Name, op, "")
			obj.Does[op] = string(e)
		}
		for _, f := range o.Fields {
			obj.Fields = append(obj.Fields, AppField{
				Key: f.Key, Type: string(f.Type), Required: f.Required, Location: f.Location,
				Returned: f.ReadOnly, Operations: f.Operations, Files: f.Files, About: f.Description,
			})
		}
		app.Objects = append(app.Objects, obj)
	}
	for _, op := range m.Operations {
		call := AppCall{Name: op.Name, Does: string(op.Effect)}
		for _, f := range op.Fields {
			call.Fields = append(call.Fields, AppField{Key: f.Key, Type: string(f.Type), Required: f.Required, Location: f.Location})
		}
		app.Operations = append(app.Operations, call)
	}
	return app
}

// existing is a published action the model may reuse with a use_action step.
type existing struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// input is everything one request's prompt carries.
type input struct {
	task, why   string
	name        string
	title       string
	description string
	revision    int32
	current     json.RawMessage
	apps        []App
	actions     []existing
}

func (a *Author) input(ctx context.Context, req Request) (input, error) {
	in := input{task: strings.TrimSpace(req.Task), why: strings.TrimSpace(req.Why)}
	if in.task == "" {
		return input{}, fmt.Errorf("author: say what the action should do")
	}
	apps, err := a.d.Apps(ctx, req.OrgID, req.Mode)
	if err != nil {
		return input{}, err
	}
	in.apps = apps
	cands, err := a.d.Store.ActionCandidates(ctx, req.OrgID, req.Mode, "", 0)
	if err != nil {
		return input{}, err
	}
	for _, c := range cands[:min(len(cands), 50)] {
		in.actions = append(in.actions, existing{Name: c.Name, Description: c.Revision.Description})
	}
	if req.CapabilityID != "" {
		c, err := a.d.Store.GetCapability(ctx, req.CapabilityID, req.OrgID, req.Mode)
		if err != nil {
			return input{}, err
		}
		rev, err := a.d.Store.GetCapabilityRevision(ctx, c.ID, req.OrgID, req.Mode, c.CurrentRevision)
		if err != nil {
			return input{}, err
		}
		in.name, in.revision, in.current, in.description = c.Name, c.CurrentRevision, rev.Graph, rev.Description
		in.title = rev.Title
	}
	return in, nil
}

// prompt is the request as the model reads it.
func (in input) prompt() string {
	var b strings.Builder
	if in.current == nil {
		fmt.Fprintf(&b, "Make an action for this task: %s\n", in.task)
		if in.why != "" {
			fmt.Fprintf(&b, "The job needs it because: %s\n", in.why)
		}
	} else {
		fmt.Fprintf(&b, "Change the action %q. What should be different: %s\n", in.name, in.task)
		if in.title != "" {
			fmt.Fprintf(&b, "\nIts title now: %s", in.title)
		}
		fmt.Fprintf(&b, "\nIts description now: %s\nIts graph now:\n%s\n", in.description, in.current)
	}
	apps, _ := json.Marshal(in.apps)
	fmt.Fprintf(&b, "\nConnected apps:\n%s\n", apps)
	if len(in.actions) > 0 {
		actions, _ := json.Marshal(in.actions)
		fmt.Fprintf(&b, "\nActions the workspace already has (use one with a use_action step rather than repeating it):\n%s\n", actions)
	}
	return b.String()
}
