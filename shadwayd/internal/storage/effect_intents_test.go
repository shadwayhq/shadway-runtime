package storage

import (
	"context"
	"testing"
	"time"
)

// quotaGate mirrors the executor's admission policy (Phase 6) closely enough to
// exercise the storage-level atomicity: recorded usage plus outstanding
// reservations must stay under quota.
func quotaGate(snap EntitlementSnapshot) AdmitDecision {
	switch {
	case !snap.Found:
		return AdmitDecision{Admit: false, ErrorCode: "capability_not_enabled"}
	case snap.Status != EntitlementActive:
		return AdmitDecision{Admit: false, ErrorCode: "temporarily_unavailable"}
	case snap.QuotaUnits != nil && snap.Used+snap.Outstanding >= *snap.QuotaUnits:
		return AdmitDecision{Admit: false, ErrorCode: "quota_exceeded"}
	default:
		return AdmitDecision{Admit: true}
	}
}

func admitReq(orgID, taskID, opID string) AdmitRequest {
	return AdmitRequest{
		OperationID: opID, OrgID: orgID, Mode: "test", TaskID: taskID,
		Capability: "email.send", Action: "email.send", Addon: "email",
		WindowStart: time.Now().UTC().Add(-time.Hour),
	}
}

// TestAdmitDeniesWithoutEntitlement proves a missing add-on records an abandoned
// intent carrying the denial code, so the refusal replays deterministically and
// never dispatches.
func TestAdmitDeniesWithoutEntitlement(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)

	intent, err := s.AdmitEffectIntent(ctx, admitReq(orgID, taskID, "exec:"+taskID+":0:0"), quotaGate, nil)
	if err != nil {
		t.Fatal(err)
	}
	if intent.State != IntentAbandoned || intent.ErrorCode != "capability_not_enabled" {
		t.Fatalf("intent = %s/%q, want abandoned/capability_not_enabled", intent.State, intent.ErrorCode)
	}
}

// TestAdmitReplayReturnsRecordedIntent proves admission decides exactly once: a
// second admit of the same operation id returns the first intent untouched, even
// as the decision function would now decide differently.
func TestAdmitReplayReturnsRecordedIntent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	quota := int64(5)
	if _, err := s.GrantEntitlement(ctx, orgID, "test", "email", "beta-standard", &quota); err != nil {
		t.Fatal(err)
	}
	opID := "exec:" + taskID + ":0:1"

	first, err := s.AdmitEffectIntent(ctx, admitReq(orgID, taskID, opID), quotaGate, nil)
	if err != nil {
		t.Fatal(err)
	}
	if first.State != IntentClaimed {
		t.Fatalf("first admit = %s, want claimed", first.State)
	}
	// A replay must not re-decide, even under a decision that would now deny.
	replay, err := s.AdmitEffectIntent(ctx, admitReq(orgID, taskID, opID),
		func(EntitlementSnapshot) AdmitDecision {
			return AdmitDecision{Admit: false, ErrorCode: "should_not_apply"}
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if replay.State != IntentClaimed || replay.ErrorCode != "" {
		t.Fatalf("replay = %s/%q, want the original claimed intent", replay.State, replay.ErrorCode)
	}
}

// TestAdmitQuotaRaceAdmitsOne proves the atomic admission: with quota 1, two
// concurrent effects against different operation ids yield exactly one claimed
// intent; the loser is abandoned with quota_exceeded, so a second dispatch is
// structurally impossible.
func TestAdmitQuotaRaceAdmitsOne(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	quota := int64(1)
	if _, err := s.GrantEntitlement(ctx, orgID, "test", "email", "beta-standard", &quota); err != nil {
		t.Fatal(err)
	}

	type res struct {
		intent EffectIntent
		err    error
	}
	results := make(chan res, 2)
	start := make(chan struct{})
	for i := range 2 {
		go func() {
			<-start
			intent, err := s.AdmitEffectIntent(ctx, admitReq(orgID, taskID, "exec:"+taskID+":0:2:"+string(rune('a'+i))), quotaGate, nil)
			results <- res{intent, err}
		}()
	}
	close(start)

	claimed, abandoned := 0, 0
	for range 2 {
		r := <-results
		if r.err != nil {
			t.Fatalf("admit: %v", r.err)
		}
		switch r.intent.State {
		case IntentClaimed:
			claimed++
		case IntentAbandoned:
			if r.intent.ErrorCode != "quota_exceeded" {
				t.Fatalf("abandoned code = %q, want quota_exceeded", r.intent.ErrorCode)
			}
			abandoned++
		}
	}
	if claimed != 1 || abandoned != 1 {
		t.Fatalf("claimed=%d abandoned=%d, want exactly one of each", claimed, abandoned)
	}
}

// TestEffectIntentLifecycle walks a claimed intent through executed to resolved,
// proving a definitive outcome is persisted and the intent never lingers as
// executed.
func TestEffectIntentLifecycle(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	quota := int64(10)
	if _, err := s.GrantEntitlement(ctx, orgID, "test", "email", "beta-standard", &quota); err != nil {
		t.Fatal(err)
	}
	opID := "exec:" + taskID + ":0:3"

	if _, err := s.AdmitEffectIntent(ctx, admitReq(orgID, taskID, opID), quotaGate, nil); err != nil {
		t.Fatal(err)
	}
	if intent, err := s.MarkEffectIntentExecuted(ctx, opID); err != nil || intent.State != IntentExecuted {
		t.Fatalf("execute = %+v err %v", intent, err)
	}
	resolved, err := s.MarkEffectIntentResolved(ctx, opID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.State != IntentResolved || resolved.ErrorCode != "" {
		t.Fatalf("resolved = %s/%q, want resolved with no error", resolved.State, resolved.ErrorCode)
	}
}
