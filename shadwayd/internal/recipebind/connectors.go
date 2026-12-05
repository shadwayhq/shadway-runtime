package recipebind

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connections"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Connectors adapts the connector framework's registry to the recipe
// runtime's view of it. Requests pass through unchanged; what differs is the
// connection (the framework's authenticated client rides as the recipe
// connection's handle), errors (mapped onto the same closed codes), and the
// shape of results (a look-up's list is always "records", a Verify read is
// "applied" plus the fields that read back different).
func Connectors(reg connectors.Registry) recipe.Registry {
	if reg == nil {
		return nil
	}
	return registry{reg: reg}
}

type registry struct{ reg connectors.Registry }

func (r registry) Get(id string) (recipe.Connector, bool) {
	c, ok := r.reg.Get(id)
	if !ok {
		return nil, false
	}
	return connector{c: c}, true
}

func (r registry) List() []recipe.Manifest {
	ms := r.reg.List()
	out := make([]recipe.Manifest, 0, len(ms))
	for _, m := range ms {
		out = append(out, manifestOf(m))
	}
	return out
}

// Facts reads what the registry's manifests say about a connector
// operation: what it does, how a repeat of it stays safe, and which of its
// parameters are locations or reach people.
func Facts(reg connectors.Registry) recipe.ConnectorFacts {
	if reg == nil {
		return nil
	}
	return func(connectorID, object, op, operation string) (recipe.OperationFacts, bool) {
		c, ok := reg.Get(connectorID)
		if !ok {
			return recipe.OperationFacts{}, false
		}
		m := c.Manifest()
		effect, ok := m.EffectOf(object, op, operation)
		if !ok {
			return recipe.OperationFacts{}, false
		}
		out := recipe.OperationFacts{
			Effect: recipe.EffectType(effect), Strategy: recipe.IdemStoreClaimed,
			Location: map[string]bool{}, Recipients: map[string]bool{},
		}
		if op == connectors.OpCall {
			for _, o := range m.Operations {
				if o.Name == operation && o.Idempotent {
					out.Strategy = recipe.IdemNatural
				}
			}
		} else if o, ok := m.Object(object); ok && o.Idempotency.Strategy != "" {
			out.Strategy = recipe.Idempotency(o.Idempotency.Strategy)
		}
		if o, ok := m.Object(object); ok && op != connectors.OpCall {
			out.Returns = make(map[string]recipe.FieldType, len(o.Fields))
			for _, f := range o.Fields {
				out.Returns[f.Key] = fieldType(f.Type)
			}
			out.Open = o.Dynamic
		}
		out.Takes, out.Files = map[string]recipe.FieldType{}, map[string]bool{}
		for _, f := range m.FieldsOf(object, op, operation) {
			if f.Files {
				out.Files[f.Key] = true
			}
			if f.ContentSwitch && op == connectors.OpLookup {
				out.ContentSwitch = f.Key
			}
			switch {
			case f.ReadOnly:
			case f.Type == connectors.TypeList && !f.Files:
				// The app reads one value as a list of one ("to" an address).
				out.Takes[f.Key] = recipe.TypeAny
			default:
				out.Takes[f.Key] = fieldType(f.Type)
			}
			if f.Location {
				out.Location[f.Key] = true
			}
			if f.Role == connectors.RoleRecipient {
				out.Recipients[f.Key] = true
			}
			switch {
			case f.EventStart:
				out.EventStart = f.Key
			case f.EventZone:
				out.EventZone = f.Key
			case f.Calendar:
				out.Calendar = f.Key
			}
		}
		return out, true
	}
}

func manifestOf(m connectors.Manifest) recipe.Manifest {
	return recipe.Manifest{ID: m.ID, Name: m.Name, Domain: m.Domain, Status: string(m.Status)}
}

type connector struct{ c connectors.Connector }

func (a connector) Manifest() recipe.Manifest { return manifestOf(a.c.Manifest()) }

func (a connector) Metadata(ctx context.Context, conn recipe.Connection, scope recipe.Scope) (recipe.Catalog, error) {
	cn, err := opened(conn)
	if err != nil {
		return recipe.Catalog{}, err
	}
	cat, err := a.c.Metadata(ctx, cn, connectors.Scope{Selected: scope})
	if err != nil {
		return recipe.Catalog{}, codeErr(err)
	}
	out := recipe.Catalog{Objects: make([]recipe.Object, 0, len(cat.Objects))}
	for _, o := range cat.Objects {
		obj := recipe.Object{Name: o.Name, Fields: make([]recipe.Field, 0, len(o.Fields))}
		for _, f := range o.Fields {
			obj.Fields = append(obj.Fields, recipe.Field{
				Name: f.Key, Type: fieldType(f.Type), Required: f.Required, Description: f.Description, Role: recipe.Role(roleOf(f.Role)),
			})
		}
		out.Objects = append(out.Objects, obj)
	}
	return out, nil
}

func (a connector) Do(ctx context.Context, conn recipe.Connection, req recipe.Request) (recipe.Response, error) {
	cn, err := opened(conn)
	if err != nil {
		return recipe.Response{}, err
	}
	resp, err := a.c.Do(ctx, cn, requestOf(req))
	out := recipe.Response{Output: normalize(resp.Output), Indeterminate: resp.Indeterminate}
	if req.Operation == recipe.OpLookup && err == nil {
		out.Output = records(out.Output)
	}
	if err != nil {
		return out, codeErr(err)
	}
	return out, nil
}

func (a connector) Verify(ctx context.Context, conn recipe.Connection, req recipe.Request, prior recipe.Response) (recipe.Observation, error) {
	cn, err := opened(conn)
	if err != nil {
		return recipe.Observation{}, err
	}
	obs, err := a.c.Verify(ctx, cn, requestOf(req), connectors.Response{Output: prior.Output})
	if err != nil {
		return recipe.Observation{}, codeErr(err)
	}
	out := recipe.Observation{Applied: obs.Found, Fields: normalize(obs.Output)}
	if obs.Found && !obs.Matches {
		out.Mismatches = slices.Clone(obs.Mismatches)
		if len(out.Mismatches) == 0 {
			out.Mismatches = []string{"the record"}
		}
	}
	return out, nil
}

func requestOf(r recipe.Request) connectors.Request {
	return connectors.Request{Object: r.Object, Operation: r.Operation, Params: r.Params, IdempotencyKey: r.IdempotencyKey}
}

// opened unwraps the framework connection the resolver opened.
func opened(conn recipe.Connection) (connectors.Connection, error) {
	cn, ok := conn.Handle.(connectors.Connection)
	if !ok {
		return connectors.Connection{}, recipe.Errorf(recipe.CodeNotConfigured, "The connection was not opened for this app.")
	}
	return cn, nil
}

// codeErr maps a framework error onto the recipe runtime's closed set with the
// framework's safe message, never the vendor's text.
func codeErr(err error) error {
	if err == nil {
		return nil
	}
	return &recipe.Error{Code: recipe.Code(connectors.CodeOf(err)), Message: connectors.MessageOf(err), Err: err}
}

// normalize round-trips a result through JSON so formulas see the same types
// a replay reads back from the journal (numbers as float64, lists as []any).
func normalize(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return m
	}
	out := map[string]any{}
	if json.Unmarshal(raw, &out) != nil {
		return m
	}
	return out
}

// records gives every look-up the one shape the runtime reads: the list a
// connector returns under its own noun (files, rows, messages, events)
// becomes "records", and a look-up of one record by id becomes a list of one.
func records(out map[string]any) map[string]any {
	if out == nil {
		return map[string]any{"records": []any{}}
	}
	if _, ok := out["records"]; ok {
		return out
	}
	for _, k := range sortedKeys(out) {
		if list, ok := out[k].([]any); ok {
			out["records"] = list
			return out
		}
	}
	return map[string]any{"records": []any{out}}
}

func fieldType(t connectors.FieldType) recipe.FieldType {
	switch t {
	case connectors.TypeString, connectors.TypeEmail, connectors.TypeURL, connectors.TypeFile:
		return recipe.TypeText
	case connectors.TypeNumber, connectors.TypeInteger:
		return recipe.TypeNumber
	case connectors.TypeBoolean:
		return recipe.TypeBoolean
	case connectors.TypeDate, connectors.TypeDateTime:
		return recipe.TypeDate
	case connectors.TypeList:
		return recipe.TypeList
	case connectors.TypeObject:
		return recipe.TypeRecord
	}
	return recipe.TypeAny
}

func roleOf(r string) string {
	if r == connectors.RoleNone {
		return ""
	}
	return r
}

// ConnectionOpener opens a connection by id for the executing path.
type ConnectionOpener interface {
	Open(ctx context.Context, orgID, mode, id string) (connectors.Connection, error)
}

// ConnectionLister lists a workspace's connections to one app.
type ConnectionLister interface {
	ListConnections(ctx context.Context, orgID, mode, connectorID string, afterCreated *time.Time, afterID string, limit int32) ([]storage.Connection, error)
}

// Connections resolves a step's connection: the one it pinned, or else the
// workspace's connection to that app. Apps are connected once per workspace,
// so a step normally pins nothing. With more than one active connection to
// the same app and no pin, the step stops rather than guess which account to
// change.
func Connections(opener ConnectionOpener, lister ConnectionLister) ConnectionResolver {
	if opener == nil || lister == nil {
		return nil
	}
	return resolver{opener: opener, lister: lister}
}

type resolver struct {
	opener ConnectionOpener
	lister ConnectionLister
}

func (r resolver) Open(ctx context.Context, req ConnectionRequest) (recipe.Connection, error) {
	id := req.Connection
	if id == "" {
		conns, err := r.lister.ListConnections(ctx, req.OrgID, req.Mode, req.ConnectorID, nil, "", 50)
		if err != nil {
			return recipe.Connection{}, recipe.Errorf(recipe.CodeUnavailable, "The workspace's connections could not be read.")
		}
		var active []storage.Connection
		for _, c := range conns {
			if c.Status == "active" || c.Status == "needs_attention" {
				active = append(active, c)
			}
		}
		switch len(active) {
		case 0:
			return recipe.Connection{}, recipe.Errorf(recipe.CodeNotConfigured, "%s isn't connected to this workspace.", req.ConnectorID)
		case 1:
			id = active[0].ID
			if active[0].Status == "needs_attention" {
				return recipe.Connection{}, recipe.Errorf(recipe.CodeNeedsReconnect, "%s needs reconnecting.", req.ConnectorID)
			}
		default:
			return recipe.Connection{}, recipe.Errorf(recipe.CodeBadInput, "This workspace has %d %s connections, and the step doesn't say which one to use.", len(active), req.ConnectorID)
		}
	}
	cn, err := r.opener.Open(ctx, req.OrgID, req.Mode, id)
	if errors.Is(err, connections.ErrNeedsReconnect) {
		return recipe.Connection{}, recipe.Errorf(recipe.CodeNeedsReconnect, "%s needs reconnecting.", req.ConnectorID)
	}
	if err != nil {
		var cerr *connectors.Error
		if errors.As(err, &cerr) {
			return recipe.Connection{}, codeErr(err)
		}
		return recipe.Connection{}, recipe.Errorf(recipe.CodeUnavailable, "The connection could not be opened.")
	}
	return recipe.Connection{ID: cn.ID, OrgID: cn.OrgID, Mode: cn.Mode, ConnectorID: cn.ConnectorID, Handle: cn}, nil
}
