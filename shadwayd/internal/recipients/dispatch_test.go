package recipients

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/billingplan"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type dispatchStore struct {
	plan    billingplan.Name
	planErr error
	allowed bool
	seen    string
}

func (s *dispatchStore) GetPlanEntitlement(context.Context, string) (storage.PlanEntitlement, error) {
	if s.planErr != nil {
		return storage.PlanEntitlement{}, s.planErr
	}
	return storage.PlanEntitlement{Plan: s.plan}, nil
}

func TestDispatchGuardFailsClosedWithoutPlan(t *testing.T) {
	// Even a destination the store would permit is refused: a planless
	// organization has no recipient policy to evaluate.
	guard := NewDispatchGuard(&dispatchStore{planErr: storage.ErrNotFound, allowed: true})
	ctx := context.Background()
	if ok, err := guard.Email(ctx, "org", []string{"owner@example.com"}, nil, nil); err != nil || ok {
		t.Fatalf("planless email allowed=%v err=%v", ok, err)
	}
	if ok, err := guard.Phone(ctx, "org", "+14155552671"); err != nil || ok {
		t.Fatalf("planless phone allowed=%v err=%v", ok, err)
	}
}

func TestDispatchGuardPropagatesPlanReadFailure(t *testing.T) {
	failure := errors.New("database unavailable")
	guard := NewDispatchGuard(&dispatchStore{planErr: failure, allowed: true})
	ctx := context.Background()
	if ok, err := guard.Email(ctx, "org", []string{"owner@example.com"}, nil, nil); !errors.Is(err, failure) || ok {
		t.Fatalf("email allowed=%v err=%v", ok, err)
	}
	if ok, err := guard.Phone(ctx, "org", "+14155552671"); !errors.Is(err, failure) || ok {
		t.Fatalf("phone allowed=%v err=%v", ok, err)
	}
}
func (s *dispatchStore) RecipientPermitted(_ context.Context, _, _, destination string) (bool, error) {
	s.seen = destination
	return s.allowed, nil
}

func TestDispatchGuardRechecksRevocationAndExplicitRecipient(t *testing.T) {
	store := &dispatchStore{plan: billingplan.Sandbox, allowed: true}
	guard := NewDispatchGuard(store)
	ctx := context.Background()
	if ok, err := guard.Email(ctx, "org", []string{"Owner+reply@EXAMPLE.COM"}, nil, nil); err != nil || !ok || store.seen != "Owner+reply@example.com" {
		t.Fatalf("recipient=%s allowed=%v err=%v", store.seen, ok, err)
	}
	store.allowed = false
	if ok, err := guard.Email(ctx, "org", []string{"Owner+reply@example.com"}, nil, nil); err != nil || ok {
		t.Fatalf("revocation ignored: %v %v", ok, err)
	}
	store.allowed = true
	for _, to := range [][]string{nil, {"a@example.com", "b@example.com"}} {
		if ok, err := guard.Email(ctx, "org", to, nil, nil); err != nil || ok {
			t.Fatalf("implicit/multiple recipients allowed: %v %v", ok, err)
		}
	}
	if ok, err := guard.Email(ctx, "org", []string{"a@example.com"}, []string{"b@example.com"}, nil); err != nil || ok {
		t.Fatalf("CC allowed: %v %v", ok, err)
	}
	if ok, err := guard.Phone(ctx, "org", "+14165552671"); err != nil || ok {
		t.Fatalf("Canadian number allowed: %v %v", ok, err)
	}
	store.plan = billingplan.Developer
	store.allowed = false
	if ok, err := guard.Email(ctx, "org", []string{"a@example.com"}, nil, nil); err != nil || !ok {
		t.Fatalf("paid recipient blocked: %v %v", ok, err)
	}
	if ok, err := guard.Phone(ctx, "org", "+442079460123"); err != nil || ok {
		t.Fatalf("international paid call allowed: %v %v", ok, err)
	}
}
