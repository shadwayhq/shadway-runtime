package notify

import (
	"context"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type memPreferences struct {
	stored *storage.NotificationPreferences
}

func (m *memPreferences) NotificationPreferences(context.Context, string, string) (storage.NotificationPreferences, error) {
	if m.stored == nil {
		return storage.NotificationPreferences{}, storage.ErrNotFound
	}
	return *m.stored, nil
}

func (m *memPreferences) PutNotificationPreferences(_ context.Context, _, _ string, p storage.NotificationPreferences) (storage.NotificationPreferences, error) {
	p.UpdatedAt = time.Now()
	m.stored = &p
	return p, nil
}

func (m *memPreferences) ReserveNotificationTest(context.Context, string, string, time.Time, time.Duration) (bool, error) {
	return true, nil
}

func (m *memPreferences) GetOrganization(context.Context, string) (storage.Organization, error) {
	return storage.Organization{}, nil
}

// A client that predates the digest must not switch it off by saving its
// other preferences.
func TestUpdateKeepsTheDigestChoiceWhenOmitted(t *testing.T) {
	store := new(memPreferences)
	svc := NewService(ServiceConfig{Store: store, Now: time.Now})
	ctx := context.Background()
	if got, _ := svc.Get(ctx, "org", "user"); got.ApprovalDigest != DigestOff {
		t.Fatalf("default digest = %q", got.ApprovalDigest)
	}
	on := DefaultPreferences()
	on.ApprovalDigest = DigestDaily
	if _, err := svc.Update(ctx, "org", "user", on); err != nil {
		t.Fatal(err)
	}
	legacy := DefaultPreferences()
	legacy.ApprovalDigest = ""
	got, err := svc.Update(ctx, "org", "user", legacy)
	if err != nil || got.ApprovalDigest != DigestDaily {
		t.Fatalf("after a legacy update = %+v, %v", got.Preferences, err)
	}
	bad := DefaultPreferences()
	bad.ApprovalDigest = "hourly"
	if _, err := svc.Update(ctx, "org", "user", bad); err == nil {
		t.Fatal("an unknown digest frequency was accepted")
	}
}
