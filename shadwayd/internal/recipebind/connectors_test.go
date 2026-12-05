package recipebind

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestAdapterShapesResults(t *testing.T) {
	out := records(normalize(map[string]any{"files": []map[string]any{{"id": "f1"}}, "count": 1}))
	list, _ := out["records"].([]any)
	if len(list) != 1 || out["count"] != 1.0 {
		t.Fatalf("records = %+v", out)
	}
	one := records(map[string]any{"id": "evt_1", "summary": "Review"})
	if list, _ := one["records"].([]any); len(list) != 1 {
		t.Fatalf("single record = %+v", one)
	}
	if got := recipe.CodeOf(codeErr(connectors.Errorf(connectors.CodeRejected, "No access."))); got != recipe.CodeRejected {
		t.Fatalf("code = %s, want rejected", got)
	}
}

type stubOpener struct{ opened []string }

func (s *stubOpener) Open(_ context.Context, orgID, mode, id string) (connectors.Connection, error) {
	s.opened = append(s.opened, id)
	return connectors.Connection{ID: id, OrgID: orgID, Mode: mode, ConnectorID: "google_sheets"}, nil
}

type stubLister []storage.Connection

func (s stubLister) ListConnections(context.Context, string, string, string, *time.Time, string, int32) ([]storage.Connection, error) {
	return s, nil
}

func TestConnectionsResolvesTheWorkspaceConnection(t *testing.T) {
	req := ConnectionRequest{OrgID: "org_1", Mode: "live", ConnectorID: "google_sheets"}
	cases := []struct {
		name     string
		conns    stubLister
		pinned   string
		wantID   string
		wantCode recipe.Code
	}{
		{"none connected", nil, "", "", recipe.CodeNotConfigured},
		{"one connected", stubLister{{ID: "con_a", Status: "active"}, {ID: "con_old", Status: "revoked"}}, "", "con_a", ""},
		{"two connected and no pin", stubLister{{ID: "con_a", Status: "active"}, {ID: "con_b", Status: "active"}}, "", "", recipe.CodeBadInput},
		{"pinned", stubLister{{ID: "con_a", Status: "active"}, {ID: "con_b", Status: "active"}}, "con_b", "con_b", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opener := &stubOpener{}
			r := req
			r.Connection = tc.pinned
			conn, err := Connections(opener, tc.conns).Open(context.Background(), r)
			if tc.wantCode != "" {
				if recipe.CodeOf(err) != tc.wantCode || len(opener.opened) != 0 {
					t.Fatalf("err = %v, opened = %v; want %s and nothing opened", err, opener.opened, tc.wantCode)
				}
				return
			}
			if err != nil || conn.ID != tc.wantID {
				t.Fatalf("conn = %+v, %v; want %s", conn, err, tc.wantID)
			}
			if _, ok := conn.Handle.(connectors.Connection); !ok {
				t.Fatal("the opened framework connection must ride as the handle")
			}
		})
	}
}

func TestFactsReadTheManifest(t *testing.T) {
	m := connectors.Manifest{
		ID: "google_drive",
		Objects: []connectors.Object{{Name: "file", Operations: []string{connectors.OpLookup, connectors.OpCreate},
			Effects:     map[string]connectors.EffectType{connectors.OpCreate: connectors.EffectCreate},
			Idempotency: connectors.Idempotency{Strategy: connectors.IdempotencyLookupBeforeCreate}}},
		Operations: []connectors.Operation{{Name: "share", Idempotent: true, Effect: connectors.EffectChangeAccess, Fields: []connectors.Field{
			connectors.Location(connectors.Field{Key: "file_id"}), {Key: "email", Role: connectors.RoleRecipient},
		}}},
	}
	facts := Facts(stubRegistry{m: m})
	cases := []struct {
		object, op, operation string
		effect                recipe.EffectType
		strategy              recipe.Idempotency
		ok                    bool
	}{
		{"file", connectors.OpLookup, "", recipe.EffectTypeRead, recipe.IdemLookupBeforeCreate, true},
		{"file", connectors.OpCreate, "", recipe.EffectTypeCreate, recipe.IdemLookupBeforeCreate, true},
		{"file", connectors.OpDelete, "", "", "", false},
		{"", connectors.OpCall, "share", recipe.EffectTypeChangeAccess, recipe.IdemNatural, true},
		{"", connectors.OpCall, "unshare", "", "", false},
	}
	for _, tc := range cases {
		f, ok := facts("google_drive", tc.object, tc.op, tc.operation)
		if ok != tc.ok || (ok && (f.Effect != tc.effect || f.Strategy != tc.strategy)) {
			t.Errorf("%s %s %s = %+v, %v; want %s, %s, %v", tc.object, tc.op, tc.operation, f, ok, tc.effect, tc.strategy, tc.ok)
		}
	}
	share, _ := facts("google_drive", "", connectors.OpCall, "share")
	if !share.Location["file_id"] || !share.Recipients["email"] || share.Location["email"] {
		t.Errorf("share fields = %+v", share)
	}
	if _, ok := facts("unknown_app", "file", connectors.OpCreate, ""); ok {
		t.Error("an unknown app has no facts")
	}
}

type stubRegistry struct{ m connectors.Manifest }

func (r stubRegistry) Get(id string) (connectors.Connector, bool) {
	if id != r.m.ID {
		return nil, false
	}
	return stubConnector{m: r.m}, true
}

func (r stubRegistry) List() []connectors.Manifest { return []connectors.Manifest{r.m} }

type stubConnector struct {
	connectors.Connector
	m connectors.Manifest
}

func (c stubConnector) Manifest() connectors.Manifest { return c.m }
