package app

import (
	"context"
	"slices"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connections"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/threads"
)

// connectedApps shows threads the apps a workspace has connected, through
// the connections service, which owns the registry and every credential.
type connectedApps struct {
	connections *connections.Service
}

var _ threads.Apps = connectedApps{}

// connectionActive is a connection that can be opened.
const connectionActive = "active"

// maxConnectedApps bounds the connections read to find the connected apps.
const maxConnectedApps = 200

func (a connectedApps) Connectable(ctx context.Context, orgID, mode string) ([]threads.ConnectedApp, error) {
	have, err := a.Connected(ctx, orgID, mode)
	if err != nil {
		return nil, err
	}
	var out []threads.ConnectedApp
	for _, m := range a.connections.Registry().List() {
		if m.Status != connectors.StatusAvailable && m.Status != connectors.StatusBeta {
			continue
		}
		if slices.ContainsFunc(have, func(c threads.ConnectedApp) bool { return c.ID == m.ID }) {
			continue
		}
		out = append(out, threads.ConnectedApp{ID: m.ID, Name: m.Name})
	}
	return out, nil
}

func (a connectedApps) Connected(ctx context.Context, orgID, mode string) ([]threads.ConnectedApp, error) {
	conns, err := a.connections.List(ctx, connections.Actor{OrgID: orgID, Mode: mode}, "", nil, "", maxConnectedApps)
	if err != nil {
		return nil, err
	}
	reg := a.connections.Registry()
	seen := make(map[string]bool, len(conns))
	var out []threads.ConnectedApp
	for _, c := range conns {
		if c.Status != connectionActive || seen[c.ConnectorID] {
			continue
		}
		m, ok := reg.Manifest(c.ConnectorID)
		if !ok || (m.Status != connectors.StatusAvailable && m.Status != connectors.StatusBeta) {
			continue
		}
		seen[c.ConnectorID] = true
		out = append(out, threads.ConnectedApp{ID: m.ID, Name: m.Name})
	}
	return out, nil
}
