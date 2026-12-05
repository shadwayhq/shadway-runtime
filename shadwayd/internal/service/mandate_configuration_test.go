package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestConfigurationVersionsRemainIndependentOfAuthority(t *testing.T) {
	svc, _, signer, store, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	ctx := context.Background()
	mandate, err := svc.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{
		AgentID: agentID, Objective: "Collect overdue invoices",
		Authority: gen.Authority{Capabilities: stringSlicePointer("email.send")},
	})
	if err != nil {
		t.Fatal(err)
	}
	input := gen.MandateConfigurationParams{
		ExpectedConfigVersion: 1, Confirmed: true, Reason: "Prioritize enterprise accounts",
		Guidance: []string{"Prioritize enterprise accounts"},
	}
	updated, err := svc.UpdateConfiguration(ctx, orgID, "test", actorID, mandate.ID, input)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ConfigVersion != 2 || updated.AuthorityVersion != 1 || updated.Objective != mandate.Objective {
		t.Fatalf("guidance change advanced wrong versions: config=%d authority=%d objective=%q", updated.ConfigVersion, updated.AuthorityVersion, updated.Objective)
	}
	if _, err := svc.UpdateConfiguration(ctx, orgID, "test", actorID, mandate.ID, input); !errors.Is(err, storage.ErrConfigurationConflict) {
		t.Fatalf("stale configuration error = %v", err)
	}
	maximum := 3
	input.ExpectedConfigVersion = 2
	input.Authority = &gen.Authority{Capabilities: stringSlicePointer("email.send"), MaximumActions: &maximum}
	updated, err = svc.UpdateConfiguration(ctx, orgID, "test", actorID, mandate.ID, input)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ConfigVersion != 3 || updated.AuthorityVersion != 2 {
		t.Fatalf("authority change versions = %d/%d", updated.ConfigVersion, updated.AuthorityVersion)
	}
	effective, err := store.LoadMandateForTask(ctx, mandate.ID)
	if err != nil {
		t.Fatal(err)
	}
	var signed shadway.Mandate
	if err := json.Unmarshal(effective.SignedDocument, &signed); err != nil {
		t.Fatal(err)
	}
	if err := signed.Verify(signer); err != nil {
		t.Fatal(err)
	}
	if signed.Limits.MaxActions != maximum {
		t.Fatal("task did not load the current effective authority")
	}
	if effective.ConfigVersion != 3 || len(effective.Guidance) != 1 || effective.Guidance[0] != "Prioritize enterprise accounts" {
		t.Fatalf("task loaded configuration %d with guidance %v; want version 3 and the person's instruction", effective.ConfigVersion, effective.Guidance)
	}
}

// TestConfigurationChangeWakesTheJob proves a changed configuration is sent
// to the running job, so it reads the person's new instructions now rather
// than when what it waits on next reports back.
func TestConfigurationChangeWakesTheJob(t *testing.T) {
	svc, _, _, _, orgID, actorID, agentID := mandateFixture(t, fakeModels{ok: true})
	waker := &recordingConfigWaker{}
	svc.UseConfigurationWaker(waker)
	ctx := context.Background()
	mandate, err := svc.CreateMandate(ctx, orgID, "test", actorID, service.NewMandate{
		AgentID: agentID, Objective: "Report the top post",
		Authority: gen.Authority{Capabilities: stringSlicePointer("email.send")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateConfiguration(ctx, orgID, "test", actorID, mandate.ID, gen.MandateConfigurationParams{
		ExpectedConfigVersion: 1, Confirmed: true, Reason: "Also read the comments",
		Guidance: []string{"Also read the top comments"},
	}); err != nil {
		t.Fatal(err)
	}
	if len(waker.calls) != 1 || waker.calls[0] != mandate.ID+":2" {
		t.Fatalf("wakes = %v, want the job woken at configuration 2", waker.calls)
	}
}

type recordingConfigWaker struct{ calls []string }

func (w *recordingConfigWaker) ConfigurationChanged(_ context.Context, mandateID string, version int32) {
	w.calls = append(w.calls, fmt.Sprintf("%s:%d", mandateID, version))
}
