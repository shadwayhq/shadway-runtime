package storage

import (
	"context"
	"crypto/sha256"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

func auditIDs(events []AuditEvent) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.ID
	}
	return out
}

func TestAuditEventsListAndCursor(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org := ids.New("org")
	if err := s.CreateOrganization(ctx, org, "Audit Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	// Secret hashes are unique across all orgs, so each run needs a fresh one.
	secretHash := sha256.Sum256([]byte(ids.New("sk")))
	key, err := s.CreateApiKey(ctx, NewApiKey{
		ID: ids.New("ak"), OrgID: org, Name: "CI deploy", Mode: "live",
		SecretHash: secretHash[:], Last4: "abcd", Metadata: []byte(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	byKey := func(action string) NewAuditEvent {
		return NewAuditEvent{
			ID: ids.New("aud"), OrgID: org, Mode: "live", Action: action, OperationID: "op",
			TargetType: "api_key", TargetID: "ak_target", ActorType: "api_key", APIKeyID: key.ID,
			IP: netip.MustParseAddr("203.0.113.9"), UserAgent: "sdk", RequestID: ids.New("req"), Status: 201,
		}
	}
	events := []NewAuditEvent{
		byKey("api_key.created"),
		byKey("api_key.revoked"),
		{
			ID: ids.New("aud"), OrgID: org, Mode: "live", Action: "model_policy.updated", OperationID: "updateModelPolicy",
			TargetType: "model_policy", ActorType: "user", ActorUserID: "user_2abc", RequestID: ids.New("req"), Status: 200,
		},
		{
			ID: ids.New("aud"), OrgID: org, Mode: "test", Action: "mandate.created", OperationID: "createMandate",
			TargetType: "mandate", TargetID: "mnd_1", ActorType: "api_key", APIKeyID: key.ID, RequestID: ids.New("req"), Status: 201,
		},
	}
	for _, e := range events {
		if err := s.InsertAuditEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	// One shared timestamp proves the id tie-break keeps pages disjoint.
	if _, err := s.pool.Exec(ctx, `update audit_events set created_at = '2026-09-23T12:00:00Z' where org_id = $1`, org); err != nil {
		t.Fatal(err)
	}

	all, err := s.ListAuditEvents(ctx, AuditEventFilter{OrgID: org, Mode: "live", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("live events = %v, want 3 (test mode excluded)", auditIDs(all))
	}
	wantOrder := auditIDs(all)
	if !slices.IsSortedFunc(wantOrder, func(a, b string) int { return strings.Compare(b, a) }) {
		t.Errorf("order = %v, want id descending on equal timestamps", wantOrder)
	}

	first, err := s.ListAuditEvents(ctx, AuditEventFilter{OrgID: org, Mode: "live", Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	last := first[len(first)-1]
	rest, err := s.ListAuditEvents(ctx, AuditEventFilter{OrgID: org, Mode: "live", Limit: 2, AfterCreated: &last.CreatedAt, AfterID: &last.ID})
	if err != nil {
		t.Fatal(err)
	}
	if got := append(auditIDs(first), auditIDs(rest)...); !slices.Equal(got, wantOrder) {
		t.Errorf("paged = %v, want %v", got, wantOrder)
	}

	cases := []struct {
		name   string
		filter AuditEventFilter
		want   []string // actions, newest first by id
	}{
		{name: "prefix", filter: AuditEventFilter{ActionPrefixes: []string{"api_key."}}, want: []string{"api_key.created", "api_key.revoked"}},
		{name: "exact", filter: AuditEventFilter{Actions: []string{"model_policy.updated"}}, want: []string{"model_policy.updated"}},
		{name: "exact or prefix", filter: AuditEventFilter{Actions: []string{"model_policy.updated"}, ActionPrefixes: []string{"api_key."}}, want: []string{"api_key.created", "api_key.revoked", "model_policy.updated"}},
		{name: "user actor", filter: AuditEventFilter{Actor: "user_2abc"}, want: []string{"model_policy.updated"}},
		{name: "key actor", filter: AuditEventFilter{Actor: key.ID}, want: []string{"api_key.created", "api_key.revoked"}},
		{name: "test mode", filter: AuditEventFilter{Mode: "test"}, want: []string{"mandate.created"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.filter
			f.OrgID, f.Limit = org, 10
			if f.Mode == "" {
				f.Mode = "live"
			}
			got, err := s.ListAuditEvents(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			actions := make([]string, len(got))
			for i, e := range got {
				actions[i] = e.Action
			}
			slices.Sort(actions)
			if !slices.Equal(actions, tc.want) {
				t.Errorf("actions = %v, want %v", actions, tc.want)
			}
		})
	}

	for _, e := range all {
		if e.ActorType != "api_key" {
			continue
		}
		if e.APIKeyName == nil || *e.APIKeyName != "CI deploy" || e.IP == nil || *e.IP != "203.0.113.9" || *e.TargetID != "ak_target" {
			t.Errorf("key event = %+v", e)
		}
	}
}
