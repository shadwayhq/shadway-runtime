package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestMandateAmendmentReplacesSignedAuthorityAtNextLoad(t *testing.T) {
	svc, _, sig, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	mandate, err := svc.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{
		AgentID:   agentID,
		Objective: "finish the work",
		Authority: gen.Authority{
			Capabilities: stringSlicePointer("email.send"),
		},
	})
	if err != nil {
		t.Fatalf("create mandate: %v", err)
	}

	maximumActions := 3
	amendment, err := svc.CreateMandateAmendment(
		ctx,
		orgID,
		"test",
		actorID,
		mandate.ID,
		service.NewMandateAmendment{
			Authority: gen.Authority{
				Capabilities:   stringSlicePointer("email.send"),
				MaximumActions: &maximumActions,
			},
			Reason:          "reduce the action budget",
			ExpectedVersion: 1,
		},
	)
	if err != nil {
		t.Fatalf("create amendment: %v", err)
	}
	if amendment.Version != 2 || amendment.Reason != "reduce the action budget" {
		t.Errorf("amendment = %+v", amendment)
	}
	var previous gen.Authority
	if err := json.Unmarshal(amendment.PreviousAuthority, &previous); err != nil {
		t.Fatal(err)
	}
	if previous.Capabilities == nil || len(*previous.Capabilities) != 1 {
		t.Errorf("previous authority = %+v", previous)
	}

	head, err := store.GetMandate(ctx, mandate.ID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if head.AuthorityVersion != 2 {
		t.Errorf("authority version = %d, want 2", head.AuthorityVersion)
	}
	taskMandate, err := store.LoadMandateForTask(ctx, mandate.ID)
	if err != nil {
		t.Fatal(err)
	}
	var signed shadway.Mandate
	if err := json.Unmarshal(taskMandate.SignedDocument, &signed); err != nil {
		t.Fatal(err)
	}
	if err := signed.Verify(sig); err != nil {
		t.Fatalf("verify amended authority: %v", err)
	}
	if signed.Version != 2 || signed.Limits.MaxActions != maximumActions {
		t.Errorf("signed amendment = version %d, limits %+v", signed.Version, signed.Limits)
	}

	page, err := svc.ListMandateAmendments(ctx, orgID, "test", mandate.ID, 10, "")
	if err != nil {
		t.Fatalf("list amendments: %v", err)
	}
	if len(page.Amendments) != 1 || page.Amendments[0].ID != amendment.ID {
		t.Errorf("amendments = %+v", page.Amendments)
	}
	events, err := store.ListEvents(ctx, orgID, "test", storage.EventFilter{Mandate: mandate.ID}, 10, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("events = %+v, want creation and amendment", events)
	}
	// Both events carry the same fixed-clock occurred_at, so the workspace
	// listing's order between them is a tie with an unspecified id tiebreak.
	// The deterministic claim is the per-mandate sequence: creation first,
	// amendment second.
	sequences := map[string]int64{}
	for _, e := range events {
		sequences[e.Type] = e.Sequence
	}
	if sequences["mandate.created"] != 1 || sequences["mandate.amended"] != 2 {
		t.Errorf("event sequences = %v, want mandate.created=1, mandate.amended=2", sequences)
	}
}

func TestMandateAmendmentRejectsStaleWidenedAndTerminalChanges(t *testing.T) {
	svc, _, _, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	mandate, err := svc.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{
		AgentID:   agentID,
		Objective: "finish the work",
	})
	if err != nil {
		t.Fatalf("create mandate: %v", err)
	}

	_, err = svc.CreateMandateAmendment(ctx, orgID, "test", actorID, mandate.ID, service.NewMandateAmendment{
		Authority:       gen.Authority{Capabilities: stringSlicePointer("phone.call")},
		Reason:          "try to widen",
		ExpectedVersion: 1,
	})
	var notGranted *service.CapabilityNotGrantedError
	if !errors.As(err, &notGranted) {
		t.Fatalf("widened amendment error = %v, want CapabilityNotGrantedError", err)
	}

	_, err = svc.CreateMandateAmendment(ctx, orgID, "test", actorID, mandate.ID, service.NewMandateAmendment{
		Authority:       gen.Authority{},
		Reason:          "stale edit",
		ExpectedVersion: 9,
	})
	var conflict *service.AmendmentConflictError
	if !errors.As(err, &conflict) || conflict.Actual != 1 {
		t.Fatalf("stale amendment error = %v, want version conflict at 1", err)
	}

	if err := store.UpdateMandateStatus(ctx, mandate.ID, storage.StatusUpdate{Status: "completed"}); err != nil {
		t.Fatal(err)
	}
	_, err = svc.CreateMandateAmendment(ctx, orgID, "test", actorID, mandate.ID, service.NewMandateAmendment{
		Authority:       gen.Authority{},
		Reason:          "too late",
		ExpectedVersion: 1,
	})
	var stateErr *ontology.Error
	if !errors.As(err, &stateErr) || stateErr.Code != ontology.CodeInvalidState {
		t.Fatalf("terminal amendment error = %v, want invalid state", err)
	}
}

func TestConcurrentMandateAmendmentsCommitOneVersion(t *testing.T) {
	svc, _, _, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	mandate, err := svc.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{
		AgentID:   agentID,
		Objective: "finish the work",
	})
	if err != nil {
		t.Fatalf("create mandate: %v", err)
	}

	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, reason := range []string{"first editor", "second editor"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := svc.CreateMandateAmendment(
				ctx,
				orgID,
				"test",
				actorID,
				mandate.ID,
				service.NewMandateAmendment{
					Authority:       gen.Authority{},
					Reason:          reason,
					ExpectedVersion: 1,
				},
			)
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	var succeeded int
	var conflicted int
	for err := range errs {
		if err == nil {
			succeeded++
			continue
		}
		var conflict *service.AmendmentConflictError
		if errors.As(err, &conflict) {
			conflicted++
			continue
		}
		t.Errorf("concurrent amendment returned unexpected error: %v", err)
	}
	if succeeded != 1 || conflicted != 1 {
		t.Errorf("concurrent results = %d success, %d conflict", succeeded, conflicted)
	}
	head, err := store.GetMandate(ctx, mandate.ID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if head.AuthorityVersion != 2 {
		t.Errorf("authority version = %d, want 2", head.AuthorityVersion)
	}
}

func stringSlicePointer(values ...string) *[]string {
	return &values
}
