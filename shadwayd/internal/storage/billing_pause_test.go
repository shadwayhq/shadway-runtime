package storage

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
)

// A mandate that a billing block paused is marked 'billing' and offered for
// resume once the account is paid up; a mandate a person paused is not.
func TestBillingPauseIsMarkedAndOfferedForResume(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org, actor, agent, revision := seedAgentFor(t, s)
	enrolledAccount(t, s, org)
	if err := s.RecordBillingSync(ctx, org, BillingSnapshot{BalanceCents: "100"}); err != nil {
		t.Fatal(err)
	}
	create := func() string {
		t.Helper()
		id := ids.New("mnd")
		if err := s.CreateMandate(ctx, NewMandate{
			MandateID: id, OrgID: org, Mode: "live", AgentID: agent, AgentRevisionID: revision,
			Objective: "work", CreatedBy: actor, Authority: []byte(`{}`), SignedDocument: []byte(`{}`),
			Created: outbox.Event{OrgID: org, Mode: "live", MandateID: id, Type: outbox.TypeMandateCreated, Data: []byte(`{}`), OccurredAt: time.Now().UTC(), DedupeKey: id},
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateMandateStatus(ctx, id, StatusUpdate{Status: "working"}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	pause := func(id string) {
		t.Helper()
		if err := s.ProjectMandateStatus(ctx, id, StatusUpdate{Status: "paused"}, outbox.Event{
			OrgID: org, Mode: "live", MandateID: id, Type: outbox.TypeMandateStatusChanged,
			Data: json.RawMessage(`{}`), OccurredAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	kind := func(id string) string {
		t.Helper()
		head, err := s.GetMandate(ctx, id, org, "live")
		if err != nil {
			t.Fatal(err)
		}
		if head.PauseKind == nil {
			return ""
		}
		return *head.PauseKind
	}
	resumable := func() map[string]bool {
		t.Helper()
		list, err := s.ListBillingResumableMandates(ctx, 100)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, m := range list {
			if m.OrgID == org {
				out[m.ID] = true
			}
		}
		return out
	}

	manual, byBilling := create(), create()
	if applied, err := s.RequestMandatePause(ctx, MandateCommand{
		MandateID: manual, OrgID: org, Mode: "live", ExpectedStatus: "working", Summary: "Pause requested", At: time.Now().UTC(),
	}); err != nil || !applied {
		t.Fatalf("manual pause: applied=%v err=%v", applied, err)
	}
	if err := s.RecordBillingSync(ctx, org, BillingSnapshot{BalanceCents: "0"}); err != nil {
		t.Fatal(err)
	}
	pause(manual)
	pause(byBilling)
	if got := kind(manual); got != "manual" {
		t.Fatalf("manual pause kind = %q during a billing block, want manual", got)
	}
	if got := kind(byBilling); got != "billing" {
		t.Fatalf("billing pause kind = %q, want billing", got)
	}
	if got := resumable(); len(got) != 0 {
		t.Fatalf("offered for resume while still blocked: %v", got)
	}

	if err := s.RecordBillingSync(ctx, org, BillingSnapshot{BalanceCents: "2500"}); err != nil {
		t.Fatal(err)
	}
	if got := resumable(); !got[byBilling] || got[manual] || len(got) != 1 {
		t.Fatalf("resumable = %v, want only %s", got, byBilling)
	}

	// A system pause while the account is in good standing is not a billing pause.
	healthy := create()
	pause(healthy)
	if got := kind(healthy); got != "" {
		t.Fatalf("pause kind with a funded account = %q, want none", got)
	}
}

func TestRecordBillingBalanceKeepsStripeFlags(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	org := seedOrg(t, s)
	enrolledAccount(t, s, org)
	if err := s.RecordBillingSync(ctx, org, BillingSnapshot{BalanceCents: "0", Delinquent: true, PaymentMethod: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordBillingBalance(ctx, org, BillingSnapshot{BalanceCents: "900"}, "stripe_unavailable"); err != nil {
		t.Fatal(err)
	}
	account, err := s.GetBillingAccount(ctx, org)
	if err != nil {
		t.Fatal(err)
	}
	if account.BalanceCents != "900" || !account.Delinquent || !account.PaymentMethod || account.SyncError != "stripe_unavailable" {
		t.Fatalf("account = %+v", account)
	}
}
