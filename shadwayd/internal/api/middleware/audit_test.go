package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type auditSink struct {
	events []storage.NewAuditEvent
	err    error
}

func (s *auditSink) InsertAuditEvent(_ context.Context, e storage.NewAuditEvent) error {
	if s.err != nil {
		return s.err
	}
	s.events = append(s.events, e)
	return nil
}

func respond(status int, body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
}

func auditRequest(method, path string, p *reqctx.Principal) *http.Request {
	r := httptest.NewRequest(method, path, nil)
	r.RemoteAddr = "203.0.113.9:4312"
	r.Header.Set("User-Agent", "shadway-go/1.0")
	ctx := reqctx.WithRequestID(r.Context(), "req_01K2GZJA2B3C4D5E6F7GHJKMNP")
	if p != nil {
		ctx = reqctx.WithPrincipal(ctx, *p)
	}
	return r.WithContext(ctx)
}

func TestAuditRecordsSuccessfulMutation(t *testing.T) {
	keyCaller := reqctx.Principal{OrgID: "org_1", Mode: "live", APIKeyID: "ak_1", ActorID: "act_1"}
	humanCaller := reqctx.Principal{OrgID: "org_1", Mode: "live", HumanUserID: "user_2abc", ActorID: "act_2", CredentialID: "sess_1"}
	cases := []struct {
		name          string
		principal     reqctx.Principal
		method        string
		path          string
		status        int
		body          string
		wantAction    string
		wantTarget    string
		wantTargetID  string
		wantActorType string
	}{
		{
			name: "api key creates an api key", principal: keyCaller, method: "POST", path: "/v1/api_keys",
			status: http.StatusCreated, body: `{"api_key":{"id":"ak_new"},"secret":"sk_live_secret"}`,
			wantAction: "api_key.created", wantTarget: "api_key", wantTargetID: "ak_new", wantActorType: "api_key",
		},
		{
			name: "human revokes a webhook", principal: humanCaller, method: "DELETE", path: "/v1/webhook_endpoints/we_9",
			status: http.StatusNoContent, wantAction: "webhook_endpoint.deleted", wantTarget: "webhook_endpoint",
			wantTargetID: "we_9", wantActorType: "user",
		},
		{
			name: "policy has no id", principal: humanCaller, method: "PUT", path: "/v1/model_policy",
			status: http.StatusOK, body: `{"default_model":null}`, wantAction: "model_policy.updated",
			wantTarget: "model_policy", wantActorType: "user",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := &auditSink{}
			h := Audit(sink, discardLogger())(respond(tc.status, tc.body))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, auditRequest(tc.method, tc.path, &tc.principal))

			if rec.Code != tc.status || rec.Body.String() != tc.body {
				t.Fatalf("response altered: %d %q", rec.Code, rec.Body.String())
			}
			if len(sink.events) != 1 {
				t.Fatalf("recorded %d events, want 1", len(sink.events))
			}
			e := sink.events[0]
			if e.Action != tc.wantAction || e.TargetType != tc.wantTarget || e.TargetID != tc.wantTargetID || e.ActorType != tc.wantActorType {
				t.Errorf("event = %+v", e)
			}
			if e.OrgID != "org_1" || e.Mode != "live" || e.Status != tc.status || e.RequestID != "req_01K2GZJA2B3C4D5E6F7GHJKMNP" {
				t.Errorf("event scope = %+v", e)
			}
			if e.IP != netip.MustParseAddr("203.0.113.9") || e.UserAgent != "shadway-go/1.0" {
				t.Errorf("source = %v %q", e.IP, e.UserAgent)
			}
			switch tc.wantActorType {
			case "user":
				if e.ActorUserID != tc.principal.HumanUserID || e.APIKeyID != "" {
					t.Errorf("user actor = %+v", e)
				}
			case "api_key":
				if e.APIKeyID != tc.principal.APIKeyID || e.ActorUserID != "" {
					t.Errorf("key actor = %+v", e)
				}
			}
			if e.ActorID != tc.principal.ActorID {
				t.Errorf("actor id = %q, want %q", e.ActorID, tc.principal.ActorID)
			}
		})
	}
}

func TestAuditSkipsWhatIsNotAChange(t *testing.T) {
	caller := reqctx.Principal{OrgID: "org_1", Mode: "live", APIKeyID: "ak_1"}
	cases := []struct {
		name      string
		principal *reqctx.Principal
		method    string
		path      string
		status    int
	}{
		{name: "client error", principal: &caller, method: "POST", path: "/v1/api_keys", status: http.StatusBadRequest},
		{name: "server error", principal: &caller, method: "POST", path: "/v1/api_keys", status: http.StatusInternalServerError},
		{name: "read", principal: &caller, method: "GET", path: "/v1/api_keys", status: http.StatusOK},
		{name: "skipped operation", principal: &caller, method: "POST", path: "/v1/billing/payment_sessions", status: http.StatusCreated},
		{name: "unknown route", principal: &caller, method: "POST", path: "/v1/not_a_route", status: http.StatusOK},
		{name: "no principal", method: "POST", path: "/v1/api_keys", status: http.StatusCreated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := &auditSink{}
			h := Audit(sink, discardLogger())(respond(tc.status, `{"id":"x"}`))
			h.ServeHTTP(httptest.NewRecorder(), auditRequest(tc.method, tc.path, tc.principal))
			if len(sink.events) != 0 {
				t.Fatalf("recorded %+v, want nothing", sink.events)
			}
		})
	}
}

// A failed audit write must not turn a completed change into an error the
// caller would retry.
func TestAuditWriteFailureKeepsResponse(t *testing.T) {
	sink := &auditSink{err: errors.New("db down")}
	h := Audit(sink, discardLogger())(respond(http.StatusCreated, `{"id":"mnd_1"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, auditRequest("POST", "/v1/mandates", &reqctx.Principal{OrgID: "org_1", Mode: "test", APIKeyID: "ak_1"}))
	if rec.Code != http.StatusCreated || rec.Body.String() != `{"id":"mnd_1"}` {
		t.Fatalf("response = %d %q", rec.Code, rec.Body.String())
	}
}
