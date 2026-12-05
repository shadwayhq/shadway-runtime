package handlers

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type auditStore struct {
	rows []storage.AuditEvent
	got  storage.AuditEventFilter
}

func (s *auditStore) ListAuditEvents(_ context.Context, f storage.AuditEventFilter) ([]storage.AuditEvent, error) {
	s.got = f
	return s.rows[:min(len(s.rows), int(f.Limit))], nil
}

func strp(s string) *string { return &s }

func TestListAuditEventsAuthorization(t *testing.T) {
	cases := []struct {
		name      string
		principal reqctx.Principal
		wantErr   bool
	}{
		{name: "api key", principal: apiKey},
		{name: "billing admin session", principal: billingAdmin},
		{name: "member session", principal: member, wantErr: true},
		{name: "no user or key", principal: reqctx.Principal{OrgID: "org", Mode: "live", BillingAdmin: true}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := NewServer(Deps{AuditEvents: service.NewAuditEvents(&auditStore{})})
			_, err := server.ListAuditEvents(reqctx.WithPrincipal(context.Background(), tc.principal), gen.ListAuditEventsRequestObject{})
			if !tc.wantErr {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if code := apiCode(t, err); code != apierror.CodeAuthorityLimitExceeded {
				t.Fatalf("code = %s, want authority_limit_exceeded", code)
			}
		})
	}
}

func TestListAuditEventsPage(t *testing.T) {
	at := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	store := &auditStore{rows: []storage.AuditEvent{
		{ID: "aud_2", Action: "api_key.created", TargetType: "api_key", TargetID: strp("ak_new"), ActorType: "api_key",
			APIKeyID: strp("ak_1"), APIKeyName: strp("CI"), IP: strp("203.0.113.9"), RequestID: "req_2", CreatedAt: at},
		{ID: "aud_1", Action: "model_policy.updated", TargetType: "model_policy", ActorType: "user",
			ActorUserID: strp("user_2abc"), RequestID: "req_1", CreatedAt: at.Add(-time.Minute)},
	}}
	server := NewServer(Deps{AuditEvents: service.NewAuditEvents(store)})
	limit := 1
	actions := []string{"api_key.", "model_policy.updated"}
	resp, err := server.ListAuditEvents(reqctx.WithPrincipal(context.Background(), billingAdmin), gen.ListAuditEventsRequestObject{
		Params: gen.ListAuditEventsParams{Limit: &limit, Action: &actions, Actor: strp("ak_1")},
	})
	if err != nil {
		t.Fatal(err)
	}

	// The caller's org and mode scope the query; prefixes and exact names are split.
	if store.got.OrgID != "org" || store.got.Mode != "live" || store.got.Actor != "ak_1" || store.got.Limit != 2 {
		t.Errorf("filter = %+v", store.got)
	}
	if !slices.Equal(store.got.ActionPrefixes, []string{"api_key."}) || !slices.Equal(store.got.Actions, []string{"model_policy.updated"}) {
		t.Errorf("actions = %v prefixes = %v", store.got.Actions, store.got.ActionPrefixes)
	}

	list := resp.(gen.ListAuditEvents200JSONResponse).Body
	if len(list.Data) != 1 || !list.HasMore || list.NextCursor == nil {
		t.Fatalf("page = %+v", list)
	}
	e := list.Data[0]
	if e.Id != "aud_2" || e.Object != gen.AuditEventObjectAuditEvent || e.Action != "api_key.created" || e.OccurredAt != at {
		t.Errorf("event = %+v", e)
	}
	if e.Target.Type != "api_key" || *e.Target.Id != "ak_new" {
		t.Errorf("target = %+v", e.Target)
	}
	if e.Actor.Type != gen.AuditEventActorTypeApiKey || *e.Actor.ApiKeyId != "ak_1" || *e.Actor.ApiKeyName != "CI" || e.Actor.UserId != nil {
		t.Errorf("actor = %+v", e.Actor)
	}

	// The cursor resumes after the last row returned.
	store.rows = store.rows[1:]
	_, err = server.ListAuditEvents(reqctx.WithPrincipal(context.Background(), billingAdmin), gen.ListAuditEventsRequestObject{
		Params: gen.ListAuditEventsParams{After: list.NextCursor},
	})
	if err != nil {
		t.Fatal(err)
	}
	if store.got.AfterID == nil || *store.got.AfterID != "aud_2" || !store.got.AfterCreated.Equal(at) {
		t.Errorf("cursor bounds = %v %v", store.got.AfterCreated, store.got.AfterID)
	}
}

func TestListAuditEventsRejectsForeignCursor(t *testing.T) {
	server := NewServer(Deps{AuditEvents: service.NewAuditEvents(&auditStore{})})
	_, err := server.ListAuditEvents(reqctx.WithPrincipal(context.Background(), apiKey), gen.ListAuditEventsRequestObject{
		Params: gen.ListAuditEventsParams{After: strp("not-a-cursor")},
	})
	if code := apiCode(t, err); code != apierror.CodeInvalidParameter {
		t.Fatalf("code = %s, want invalid_parameter", code)
	}
}
