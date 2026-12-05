package handlers

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/notify"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type prefStore struct {
	prefs    map[string]storage.NotificationPreferences
	lastTest map[string]time.Time
}

func newPrefStore() *prefStore {
	return &prefStore{prefs: map[string]storage.NotificationPreferences{}, lastTest: map[string]time.Time{}}
}

func (s *prefStore) NotificationPreferences(_ context.Context, orgID, userID string) (storage.NotificationPreferences, error) {
	p, ok := s.prefs[orgID+"/"+userID]
	if !ok {
		return storage.NotificationPreferences{}, storage.ErrNotFound
	}
	return p, nil
}

func (s *prefStore) PutNotificationPreferences(_ context.Context, orgID, userID string, p storage.NotificationPreferences) (storage.NotificationPreferences, error) {
	p.UpdatedAt = time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)
	s.prefs[orgID+"/"+userID] = p
	return p, nil
}

func (s *prefStore) ReserveNotificationTest(_ context.Context, orgID, userID string, now time.Time, interval time.Duration) (bool, error) {
	key := orgID + "/" + userID
	if last, ok := s.lastTest[key]; ok && now.Sub(last) < interval {
		return false, nil
	}
	s.lastTest[key] = now
	return true, nil
}

func (s *prefStore) GetOrganization(_ context.Context, id string) (storage.Organization, error) {
	return storage.Organization{ID: id, Name: "Acme"}, nil
}

type recordingSender struct{ sent []notify.Message }

func (s *recordingSender) Send(_ context.Context, m notify.Message) error {
	s.sent = append(s.sent, m)
	return nil
}

type mapEmails map[string]string

func (m mapEmails) Email(_ context.Context, userID string) (string, error) {
	if email, ok := m[userID]; ok {
		return email, nil
	}
	return "", notify.ErrNoEmail
}

func notificationServer(sender notify.Sender) (*Server, *prefStore) {
	store := newPrefStore()
	svc := notify.NewService(notify.ServiceConfig{
		Store: store, Sender: sender, Emails: mapEmails{"human": "ada@example.com"},
		AppBaseURL: "https://app.example.com", Now: func() time.Time { return time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC) },
	})
	return NewServer(Deps{Notifications: svc}), store
}

func asPrincipal(p reqctx.Principal) context.Context {
	return reqctx.WithPrincipal(context.Background(), p)
}

func TestGetNotificationPreferencesDefaults(t *testing.T) {
	server, _ := notificationServer(nil)
	human := reqctx.Principal{OrgID: "org", Mode: "live", HumanUserID: "human"}
	res, err := server.GetNotificationPreferences(asPrincipal(human), gen.GetNotificationPreferencesRequestObject{})
	if err != nil {
		t.Fatal(err)
	}
	got := gen.NotificationPreferences(res.(gen.GetNotificationPreferences200JSONResponse))
	if got.Object != gen.NotificationPreferencesObjectNotificationPreferences || got.Approvals != gen.NotificationLevelAll ||
		got.TaskFinished != gen.NotificationLevelOff || got.TaskFailed != gen.NotificationLevelMine || got.UpdatedAt != nil {
		t.Fatalf("defaults = %+v", got)
	}
	if got.Email == nil || *got.Email != "ada@example.com" {
		t.Fatalf("email = %v, want ada@example.com", got.Email)
	}

	// A person with no verified address still gets their preferences.
	res, err = server.GetNotificationPreferences(asPrincipal(member), gen.GetNotificationPreferencesRequestObject{})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.(gen.GetNotificationPreferences200JSONResponse); got.Email != nil {
		t.Fatalf("email = %q, want null", *got.Email)
	}
}

func TestNotificationPreferencesRejectAPIKeys(t *testing.T) {
	server, _ := notificationServer(&recordingSender{})
	ctx := asPrincipal(apiKey)
	_, getErr := server.GetNotificationPreferences(ctx, gen.GetNotificationPreferencesRequestObject{})
	_, putErr := server.UpdateNotificationPreferences(ctx, gen.UpdateNotificationPreferencesRequestObject{Body: &gen.NotificationPreferencesParams{
		Approvals: gen.NotificationLevelAll, TaskFinished: gen.NotificationLevelAll, TaskFailed: gen.NotificationLevelAll,
	}})
	_, testErr := server.SendTestNotification(ctx, gen.SendTestNotificationRequestObject{})
	for name, err := range map[string]error{"get": getErr, "put": putErr, "test": testErr} {
		if code := apiCode(t, err); code != apierror.CodeAuthorityLimitExceeded {
			t.Errorf("%s code = %s, want authority_limit_exceeded", name, code)
		}
	}
}

func TestUpdateNotificationPreferences(t *testing.T) {
	human := asPrincipal(reqctx.Principal{OrgID: "org", Mode: "live", HumanUserID: "human"})
	cases := []struct {
		name      string
		body      gen.NotificationPreferencesParams
		wantParam string
	}{
		{name: "valid", body: gen.NotificationPreferencesParams{Approvals: "mine", TaskFinished: "all", TaskFailed: "off"}},
		{name: "unknown level", body: gen.NotificationPreferencesParams{Approvals: "all", TaskFinished: "loud", TaskFailed: "off"}, wantParam: "task_finished"},
		{name: "missing field", body: gen.NotificationPreferencesParams{Approvals: "all", TaskFinished: "off"}, wantParam: "task_failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server, store := notificationServer(nil)
			body := tc.body
			res, err := server.UpdateNotificationPreferences(human, gen.UpdateNotificationPreferencesRequestObject{Body: &body})
			if tc.wantParam != "" {
				if code := apiCode(t, err); code != apierror.CodeInvalidParameter {
					t.Fatalf("code = %s, want invalid_parameter", code)
				}
				if !strings.Contains(err.Error(), tc.wantParam) {
					t.Fatalf("err = %v, want it to name %s", err, tc.wantParam)
				}
				if len(store.prefs) != 0 {
					t.Fatal("invalid preferences were saved")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got := res.(gen.UpdateNotificationPreferences200JSONResponse)
			if got.Approvals != "mine" || got.TaskFinished != "all" || got.TaskFailed != "off" || got.UpdatedAt == nil {
				t.Fatalf("saved = %+v", got)
			}
		})
	}
}

func TestSendTestNotification(t *testing.T) {
	human := asPrincipal(reqctx.Principal{OrgID: "org", Mode: "live", HumanUserID: "human"})

	unconfigured, _ := notificationServer(nil)
	if _, err := unconfigured.SendTestNotification(human, gen.SendTestNotificationRequestObject{}); apiCode(t, err) != apierror.CodeCapabilityUnavailable {
		t.Fatalf("unconfigured err = %v, want capability_unavailable", err)
	}

	sender := &recordingSender{}
	server, _ := notificationServer(sender)
	res, err := server.SendTestNotification(human, gen.SendTestNotificationRequestObject{})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.(gen.SendTestNotification202JSONResponse); got.Email != "ada@example.com" || got.Object != gen.NotificationTestObjectNotificationTest {
		t.Fatalf("response = %+v", got)
	}
	if len(sender.sent) != 1 || sender.sent[0].To != "ada@example.com" {
		t.Fatalf("sent = %+v", sender.sent)
	}
	if _, err := server.SendTestNotification(human, gen.SendTestNotificationRequestObject{}); apiCode(t, err) != apierror.CodeRateLimited {
		t.Fatalf("second test err = %v, want rate_limited", err)
	}
	if _, err := server.SendTestNotification(asPrincipal(member), gen.SendTestNotificationRequestObject{}); apiCode(t, err) != apierror.CodeInvalidState {
		t.Fatalf("no-email err = %v, want invalid_state", err)
	}
}

func TestNotificationPreferencesUnavailableWithoutService(t *testing.T) {
	server := NewServer(Deps{})
	_, err := server.GetNotificationPreferences(asPrincipal(member), gen.GetNotificationPreferencesRequestObject{})
	if code := apiCode(t, err); code != apierror.CodeCapabilityUnavailable {
		t.Fatalf("code = %s, want capability_unavailable", code)
	}
}
