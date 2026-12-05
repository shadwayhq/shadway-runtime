package handlers

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connections"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/cursor"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func (s *Server) connectionActor(ctx context.Context) (connections.Actor, error) {
	p, err := principal(ctx)
	if err != nil {
		return connections.Actor{}, err
	}
	if s.connections == nil {
		return connections.Actor{}, apierror.New(apierror.CodeCapabilityUnavailable, "Connections are unavailable on this deployment.")
	}
	return connections.Actor{OrgID: p.OrgID, Mode: p.Mode, UserID: p.HumanUserID, APIKeyID: p.APIKeyID}, nil
}

func (s *Server) ListConnectors(ctx context.Context, _ gen.ListConnectorsRequestObject) (gen.ListConnectorsResponseObject, error) {
	actor, err := s.connectionActor(ctx)
	if err != nil {
		return nil, err
	}
	entries, err := s.connections.Catalog(ctx, actor.OrgID)
	if err != nil {
		return nil, connectionError(err)
	}
	data := make([]gen.Connector, 0, len(entries))
	for _, e := range entries {
		data = append(data, connectorView(e))
	}
	return gen.ListConnectors200JSONResponse{Data: data}, nil
}

func (s *Server) GetConnector(ctx context.Context, req gen.GetConnectorRequestObject) (gen.GetConnectorResponseObject, error) {
	actor, err := s.connectionActor(ctx)
	if err != nil {
		return nil, err
	}
	entry, err := s.connections.CatalogEntry(ctx, actor.OrgID, req.ConnectorId)
	if err != nil {
		return nil, connectionError(err)
	}
	return gen.GetConnector200JSONResponse(connectorView(entry)), nil
}

func (s *Server) RequestConnector(ctx context.Context, req gen.RequestConnectorRequestObject) (gen.RequestConnectorResponseObject, error) {
	actor, err := s.connectionActor(ctx)
	if err != nil {
		return nil, err
	}
	use := ""
	if req.Body != nil {
		use = derefStr(req.Body.IntendedUse)
	}
	rec, err := s.connections.RequestApp(ctx, actor, req.ConnectorId, use)
	if err != nil {
		return nil, connectionError(err)
	}
	return gen.RequestConnector200JSONResponse{
		Id: rec.ID, Connector: rec.ConnectorID, IntendedUse: rec.IntendedUse, CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt,
	}, nil
}

func (s *Server) ListConnections(ctx context.Context, req gen.ListConnectionsRequestObject) (gen.ListConnectionsResponseObject, error) {
	actor, err := s.connectionActor(ctx)
	if err != nil {
		return nil, err
	}
	var afterID string
	var afterAt *time.Time
	if after := derefStr(req.Params.After); after != "" {
		at, id, err := cursor.Decode(after)
		if err != nil {
			return nil, apierror.New(apierror.CodeInvalidParameter, "The pagination cursor is not valid.").WithParam("after")
		}
		afterAt, afterID = &at, id
	}
	limit := resolveLimit(req.Params.Limit)
	rows, err := s.connections.List(ctx, actor, derefStr(req.Params.Connector), afterAt, afterID, limit+1)
	if err != nil {
		return nil, connectionError(err)
	}
	more := len(rows) > limit
	var next *string
	if more {
		rows = rows[:limit]
		last := rows[len(rows)-1]
		value := cursor.Encode(last.CreatedAt, last.ID)
		next = &value
	}
	paused, err := s.connections.Paused(ctx, actor)
	if err != nil {
		return nil, connectionError(err)
	}
	data := make([]gen.Connection, 0, len(rows))
	for _, r := range rows {
		view := connectionView(r)
		view.PausedOperations = nilSlice(paused[r.ConnectorID])
		data = append(data, view)
	}
	return gen.ListConnections200JSONResponse{Data: data, HasMore: more, NextCursor: next}, nil
}

func (s *Server) CreateConnection(ctx context.Context, req gen.CreateConnectionRequestObject) (gen.CreateConnectionResponseObject, error) {
	actor, err := s.connectionActor(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil || req.Body.Connector == "" {
		return nil, apierror.New(apierror.CodeMissingParameter, "Name the app to connect.").WithParam("connector")
	}
	params := connections.BeginParams{ConnectorID: req.Body.Connector, DisplayName: derefStr(req.Body.DisplayName)}
	if req.Body.AdminConsent != nil {
		params.AdminConsent = *req.Body.AdminConsent
	}
	if req.Body.Fields != nil {
		params.Fields = *req.Body.Fields
	}
	conn, next, err := s.connections.Begin(ctx, actor, params)
	if err != nil {
		return nil, connectionError(err)
	}
	out := gen.CreateConnection200JSONResponse{NextStep: gen.ConnectionNextStep{Type: gen.ConnectionNextStepType(next.Kind)}}
	if conn.ID != "" {
		view := connectionView(conn)
		out.Connection = &view
	}
	if next.URL != "" {
		out.NextStep.Url = &next.URL
	}
	if next.Kind == "form" {
		form := formView(next.Form)
		out.NextStep.Form = &form
	}
	return out, nil
}

// CompleteConnectionAuthorization is served on the outer mux without an API
// key (see app.BuildAPI); this strict method answers identically if a request
// ever reaches it through the generated router.
func (s *Server) CompleteConnectionAuthorization(ctx context.Context, req gen.CompleteConnectionAuthorizationRequestObject) (gen.CompleteConnectionAuthorizationResponseObject, error) {
	if s.connections == nil {
		return nil, apierror.New(apierror.CodeCapabilityUnavailable, "Connections are unavailable on this deployment.")
	}
	q := url.Values{"state": {req.Params.State}}
	for key, value := range map[string]*string{
		"code": req.Params.Code, "error": req.Params.Error, "admin_consent": req.Params.AdminConsent,
		"status": req.Params.Status, "connected_account_id": req.Params.ConnectedAccountId,
	} {
		if value != nil {
			q.Set(key, *value)
		}
	}
	result := s.connections.Callback(ctx, q)
	if result.Next == "" {
		return nil, apierror.New(apierror.CodeInvalidState, "The sign-in could not be completed. Close this window and try again.")
	}
	return gen.CompleteConnectionAuthorization302Response{Headers: gen.CompleteConnectionAuthorization302ResponseHeaders{Location: &result.Next}}, nil
}

func (s *Server) GetConnection(ctx context.Context, req gen.GetConnectionRequestObject) (gen.GetConnectionResponseObject, error) {
	actor, err := s.connectionActor(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := s.connections.Get(ctx, actor, req.ConnectionId)
	if err != nil {
		return nil, connectionError(err)
	}
	view := connectionView(conn)
	paused, err := s.connections.Paused(ctx, actor)
	if err != nil {
		return nil, connectionError(err)
	}
	view.PausedOperations = nilSlice(paused[conn.ConnectorID])
	return gen.GetConnection200JSONResponse(view), nil
}

func (s *Server) DeleteConnection(ctx context.Context, req gen.DeleteConnectionRequestObject) (gen.DeleteConnectionResponseObject, error) {
	actor, err := s.connectionActor(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.connections.Delete(ctx, actor, req.ConnectionId); err != nil {
		return nil, connectionError(err)
	}
	return gen.DeleteConnection204Response{}, nil
}

func (s *Server) TestConnection(ctx context.Context, req gen.TestConnectionRequestObject) (gen.TestConnectionResponseObject, error) {
	actor, err := s.connectionActor(ctx)
	if err != nil {
		return nil, err
	}
	result, err := s.connections.Test(ctx, actor, req.ConnectionId)
	if err != nil {
		return nil, connectionError(err)
	}
	out := gen.TestConnection200JSONResponse{Ok: result.OK, Message: result.Message, Missing: []gen.ConnectorPermission{}}
	if result.Account != "" {
		out.Account = &result.Account
	}
	for _, m := range result.Missing {
		out.Missing = append(out.Missing, gen.ConnectorPermission{Scope: m.Scope, Purpose: m.Purpose})
	}
	return out, nil
}

func (s *Server) GetConnectionCatalog(ctx context.Context, req gen.GetConnectionCatalogRequestObject) (gen.GetConnectionCatalogResponseObject, error) {
	actor, err := s.connectionActor(ctx)
	if err != nil {
		return nil, err
	}
	scope := connectors.Scope{Level: derefStr(req.Params.Level), Query: derefStr(req.Params.Query)}
	if selected := derefSlice(req.Params.Selected); len(selected) > 0 {
		scope.Selected = make(map[string]string, len(selected))
		for _, pair := range selected {
			level, id, ok := strings.Cut(pair, ":")
			if !ok || level == "" || id == "" {
				return nil, apierror.New(apierror.CodeInvalidParameter, "Each selected value is level:id.").WithParam("selected")
			}
			scope.Selected[level] = id
		}
	}
	cat, err := s.connections.Metadata(ctx, actor, req.ConnectionId, scope)
	if err != nil {
		return nil, connectionError(err)
	}
	out := gen.GetConnectionCatalog200JSONResponse{
		Options: []gen.ConnectionCatalogOption{}, Objects: []gen.ConnectionCatalogObject{}, Truncated: cat.Truncated,
	}
	if cat.Level != "" {
		out.Level = &cat.Level
	}
	for _, o := range cat.Options {
		opt := gen.ConnectionCatalogOption{Id: o.ID, Label: o.Label}
		if o.Detail != "" {
			opt.Detail = &o.Detail
		}
		out.Options = append(out.Options, opt)
	}
	for _, o := range cat.Objects {
		out.Objects = append(out.Objects, gen.ConnectionCatalogObject{Name: o.Name, Label: o.Label, Fields: fieldsView(o.Fields)})
	}
	return out, nil
}

func connectionView(c storage.Connection) gen.Connection {
	scopes := c.GrantedScopes
	if scopes == nil {
		scopes = []string{}
	}
	out := gen.Connection{
		Id: c.ID, Connector: c.ConnectorID, DisplayName: c.DisplayName, Status: gen.ConnectionStatus(c.Status),
		Auth: gen.ConnectionAuth(c.AuthKind), Scopes: scopes, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
		LastUsedAt: c.LastUsedAt, LastTestedAt: c.LastTestedAt, LastErrorAt: c.LastErrorAt,
	}
	if c.Brokered {
		out.Auth = gen.ConnectionAuthBroker
	}
	if c.AccountLabel != "" {
		out.Account = &c.AccountLabel
	}
	if c.LastError != "" {
		out.LastError = &c.LastError
	}
	return out
}

func connectorView(e connections.CatalogEntry) gen.Connector {
	m := e.Manifest
	out := gen.Connector{
		Id: m.ID, Name: m.Name, Domain: m.Domain, Description: m.Description, Status: gen.ConnectorStatus(m.Status),
		Availability: gen.ConnectorAvailability{State: gen.ConnectorAvailabilityState(e.Availability.State)},
		Auth: gen.ConnectorAuth{
			Kind: gen.ConnectorAuthKind(m.Auth.Kind), Fields: formView(m.Auth.Fields), Permissions: []gen.ConnectorPermission{},
		},
		ScopeLevels: []gen.ConnectorScopeLevel{}, Objects: []gen.ConnectorObject{}, Triggers: []gen.ConnectorTrigger{},
		Templates: []gen.ConnectorTemplate{}, Requested: e.Requested,
	}
	if m.Auth.Kind == "" {
		out.Auth.Kind = gen.ConnectorAuthKindOauth2
	}
	if m.Family != "" {
		out.Family = &m.Family
	}
	if e.Availability.Reason != "" {
		out.Availability.Reason = &e.Availability.Reason
	}
	if o := m.Auth.OAuth2; o != nil {
		out.Auth.AdminConsent = o.AdminConsent
		for _, sc := range o.Scopes {
			out.Auth.Permissions = append(out.Auth.Permissions, gen.ConnectorPermission{Scope: sc.Name, Purpose: sc.Purpose})
		}
	}
	for _, l := range m.Scopes {
		level := gen.ConnectorScopeLevel{Key: l.Key, Label: l.Label, Optional: l.Optional}
		if l.Parent != "" {
			level.Parent = &l.Parent
		}
		out.ScopeLevels = append(out.ScopeLevels, level)
	}
	for _, o := range m.Objects {
		obj := gen.ConnectorObject{Name: o.Name, Label: o.Label, Dynamic: o.Dynamic, Fields: fieldsView(o.Fields), Operations: []string{}}
		if o.Description != "" {
			obj.Description = &o.Description
		}
		for _, op := range o.Operations {
			obj.Operations = append(obj.Operations, op)
		}
		out.Objects = append(out.Objects, obj)
	}
	for _, t := range m.Triggers {
		trig := gen.ConnectorTrigger{Key: t.Key, Label: t.Label, Kind: gen.ConnectorTriggerKind(t.Kind)}
		if t.Description != "" {
			trig.Description = &t.Description
		}
		out.Triggers = append(out.Triggers, trig)
	}
	for _, t := range m.Templates {
		out.Templates = append(out.Templates, gen.ConnectorTemplate{Id: t.ID, Name: t.Name, Description: t.Description, Kind: gen.ConnectorTemplateKind(t.Kind)})
	}
	return out
}

func fieldsView(fields []connectors.Field) []gen.ConnectorField {
	out := make([]gen.ConnectorField, 0, len(fields))
	for _, f := range fields {
		field := gen.ConnectorField{Key: f.Key, Label: f.Label, Type: string(f.Type), Role: gen.ConnectorFieldRole(f.Role)}
		if f.Role == "" {
			field.Role = gen.ConnectorFieldRoleNone
		}
		if f.Required {
			field.Required = &f.Required
		}
		if f.ReadOnly {
			field.ReadOnly = &f.ReadOnly
		}
		out = append(out, field)
	}
	return out
}

func formView(fields []connectors.AuthField) []gen.ConnectorFormField {
	out := make([]gen.ConnectorFormField, 0, len(fields))
	for _, f := range fields {
		field := gen.ConnectorFormField{Key: f.Key, Label: f.Label, Secret: f.Secret, Required: f.Required}
		if f.Help != "" {
			field.Help = &f.Help
		}
		out = append(out, field)
	}
	return out
}

func connectionError(err error) error {
	switch {
	case errors.Is(err, connections.ErrPermission):
		return apierror.New(apierror.CodeAuthorityLimitExceeded, "A signed-in person is required to connect or disconnect an app.")
	case errors.Is(err, connections.ErrNotFound), errors.Is(err, storage.ErrNotFound):
		return apierror.New(apierror.CodeResourceMissing, "No such app or connection.")
	case errors.Is(err, connections.ErrComingSoon):
		return apierror.New(apierror.CodeCapabilityUnavailable, "This app isn't available yet. You can request it, or use a website, an HTTP call or a file hand-off in the meantime.")
	case errors.Is(err, connections.ErrNotConfigured):
		return apierror.New(apierror.CodeCapabilityUnavailable, strings.TrimPrefix(err.Error(), connections.ErrNotConfigured.Error()+": "))
	case errors.Is(err, connections.ErrInput):
		return apierror.New(apierror.CodeInvalidParameter, strings.TrimPrefix(err.Error(), connections.ErrInput.Error()+": "))
	}
	var cerr *connectors.Error
	if errors.As(err, &cerr) {
		switch cerr.Code {
		case connectors.CodeNotFound:
			return apierror.New(apierror.CodeResourceMissing, cerr.Message)
		case connectors.CodeBadInput:
			return apierror.New(apierror.CodeInvalidParameter, cerr.Message)
		case connectors.CodeRejected:
			return apierror.New(apierror.CodeInvalidState, cerr.Message)
		}
		return apierror.New(apierror.CodeCapabilityProviderUnavailable, cerr.Message)
	}
	return apierror.Internal(err)
}
