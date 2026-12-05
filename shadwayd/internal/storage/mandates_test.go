package storage

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signer"
)

// seedAgentFor inserts the prerequisites a mandate needs (org, actor, agent,
// agent revision) WITHOUT a mandate, so CreateMandate can write the mandate
// itself. It returns the ids CreateMandate references.
func seedAgentFor(t *testing.T, s *Store) (orgID, actorID, agentID, agentRevID string) {
	t.Helper()
	ctx := context.Background()
	orgID = ids.New("org")
	if err := s.CreateOrganization(ctx, orgID, "Test Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	actorID = ids.New("act")
	agentID = ids.New("agt")
	agentRevID = ids.New("agr")
	if _, err := s.pool.Exec(ctx,
		`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','machine','Test')`,
		actorID, orgID); err != nil {
		t.Fatalf("seed actor: %v", err)
	}
	if _, err := s.pool.Exec(ctx,
		`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','Collector','anthropic/claude-x')`,
		agentID, orgID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	if _, err := s.pool.Exec(ctx,
		`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'Collector','anthropic/claude-x')`,
		agentRevID, agentID); err != nil {
		t.Fatalf("seed agent revision: %v", err)
	}
	return orgID, actorID, agentID, agentRevID
}

func testSigner(t *testing.T) *signer.Ed25519Signer {
	t.Helper()
	k, err := signer.Generate()
	if err != nil {
		t.Fatal(err)
	}
	s, err := signer.New("k1", map[string]ed25519.PrivateKey{"k1": k})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCreateMandateRoundTripsSignedAuthority(t *testing.T) {
	s := testStore(t)
	sig := testSigner(t)
	ctx := context.Background()
	orgID, actorID, agentID, agentRevID := seedAgentFor(t, s)
	mandateID := ids.New("mnd")

	// A signed runtime mandate is the source of truth stored in the authority
	// version and re-verified on load.
	signed, err := shadway.Mandate{
		ID: mandateID, Version: 1, TaskID: mandateID,
		Principal: orgID, Subject: "debtor@example.com",
		Capabilities: []string{"email"},
		Allow:        []shadway.Rule{{ID: "allow-email.send", Action: "email.send"}},
		ExpiresAt:    time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		OnBoundary:   shadway.BoundaryPause,
	}.Sign(sig)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	signedDoc, err := json.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}

	created := outbox.Event{
		OrgID: orgID, Mode: "test", MandateID: mandateID, Type: outbox.TypeMandateCreated,
		Data:       json.RawMessage(`{"mandate":{"id":"` + mandateID + `"}}`),
		OccurredAt: time.Now().UTC().Truncate(time.Microsecond), DedupeKey: "mandate.created:" + mandateID,
	}
	if err := s.CreateMandate(ctx, NewMandate{
		MandateID: mandateID, OrgID: orgID, Mode: "test", AgentID: agentID, AgentRevisionID: agentRevID,
		Objective: "collect the outstanding invoice", CreatedBy: actorID,
		Authority: []byte(`{"capabilities":["email"]}`), SignedDocument: signedDoc, Created: created,
	}); err != nil {
		t.Fatalf("CreateMandate: %v", err)
	}

	// The runtime loads the task and re-verifies the signed authority.
	tm, err := s.LoadMandateForTask(ctx, mandateID)
	if err != nil {
		t.Fatalf("LoadMandateForTask: %v", err)
	}
	if tm.Objective != "collect the outstanding invoice" || tm.AgentName != "Collector" {
		t.Errorf("task mandate = %+v", tm)
	}
	var reloaded shadway.Mandate
	if err := json.Unmarshal(tm.SignedDocument, &reloaded); err != nil {
		t.Fatalf("unmarshal signed document: %v", err)
	}
	if err := reloaded.Verify(sig); err != nil {
		t.Errorf("stored authority failed re-verification: %v", err)
	}
	if len(reloaded.Capabilities) != 1 || reloaded.Capabilities[0] != "email" {
		t.Errorf("reloaded capabilities = %v", reloaded.Capabilities)
	}

	// The head reads back at 'created' with its objective and agent.
	head, err := s.GetMandate(ctx, mandateID, orgID, "test")
	if err != nil {
		t.Fatalf("GetMandate: %v", err)
	}
	if head.Status != "created" || head.Objective != "collect the outstanding invoice" || head.AgentName != "Collector" {
		t.Errorf("mandate head = %+v", head)
	}

	// The birth event landed at sequence 1.
	if seqs := mandateEventSequences(t, s, mandateID); len(seqs) != 1 || seqs[0] != 1 {
		t.Errorf("mandate.created event sequences = %v, want [1]", seqs)
	}
}

func TestUpdateMandateStatusProjects(t *testing.T) {
	s := testStore(t)
	sig := testSigner(t)
	ctx := context.Background()
	orgID, actorID, agentID, agentRevID := seedAgentFor(t, s)
	mandateID := ids.New("mnd")

	signed, _ := shadway.Mandate{
		ID: mandateID, Version: 1, TaskID: mandateID, Capabilities: []string{"email"},
		Allow: []shadway.Rule{{ID: "a", Action: "email.send"}}, ExpiresAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	}.Sign(sig)
	signedDoc, _ := json.Marshal(signed)
	if err := s.CreateMandate(ctx, NewMandate{
		MandateID: mandateID, OrgID: orgID, Mode: "test", AgentID: agentID, AgentRevisionID: agentRevID,
		Objective: "x", CreatedBy: actorID, Authority: []byte(`{}`), SignedDocument: signedDoc,
		Created: outbox.Event{
			OrgID: orgID, Mode: "test", MandateID: mandateID, Type: outbox.TypeMandateCreated,
			Data: json.RawMessage(`{}`), OccurredAt: time.Now().UTC(), DedupeKey: "c:" + mandateID,
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := s.UpdateMandateStatus(ctx, mandateID, StatusUpdate{
		Status: "waiting_external", Summary: "waiting for a reply", WaitingOn: "email reply",
	}); err != nil {
		t.Fatalf("UpdateMandateStatus: %v", err)
	}
	head, err := s.GetMandate(ctx, mandateID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if head.Status != "waiting_external" || head.CurrentSummary != "waiting for a reply" {
		t.Errorf("projected status = %+v", head)
	}
	if head.WaitingOn == nil || *head.WaitingOn != "email reply" {
		t.Errorf("waiting_on = %v", head.WaitingOn)
	}
}

func TestListMandatesNewestFirst(t *testing.T) {
	s := testStore(t)
	sig := testSigner(t)
	ctx := context.Background()
	orgID, actorID, agentID, agentRevID := seedAgentFor(t, s)

	var created []string
	for range 3 {
		id := ids.New("mnd")
		signed, _ := shadway.Mandate{ID: id, Version: 1, TaskID: id, ExpiresAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}.Sign(sig)
		doc, _ := json.Marshal(signed)
		if err := s.CreateMandate(ctx, NewMandate{
			MandateID: id, OrgID: orgID, Mode: "test", AgentID: agentID, AgentRevisionID: agentRevID,
			Objective: "x", CreatedBy: actorID, Authority: []byte(`{}`), SignedDocument: doc,
			Created: outbox.Event{OrgID: orgID, Mode: "test", MandateID: id, Type: outbox.TypeMandateCreated,
				Data: json.RawMessage(`{}`), OccurredAt: time.Now().UTC(), DedupeKey: "c:" + id},
		}); err != nil {
			t.Fatal(err)
		}
		created = append(created, id)
		time.Sleep(time.Millisecond)
	}

	list, err := s.ListMandates(ctx, orgID, "test", MandateFilter{}, 10, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) < 3 {
		t.Fatalf("listed %d mandates, want at least 3", len(list))
	}
	// Newest first: the last created id is first.
	if list[0].ID != created[2] {
		t.Errorf("first listed = %s, want newest %s", list[0].ID, created[2])
	}
}

func TestListMandatesFilters(t *testing.T) {
	s := testStore(t)
	sig := testSigner(t)
	ctx := context.Background()
	orgID, actorID, agentID, agentRevID := seedAgentFor(t, s)

	for range 3 {
		id := ids.New("mnd")
		signed, _ := shadway.Mandate{ID: id, Version: 1, TaskID: id, ExpiresAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)}.Sign(sig)
		doc, _ := json.Marshal(signed)
		if err := s.CreateMandate(ctx, NewMandate{
			MandateID: id, OrgID: orgID, Mode: "test", AgentID: agentID, AgentRevisionID: agentRevID,
			Objective: "x", CreatedBy: actorID, Authority: []byte(`{}`), SignedDocument: doc,
			Created: outbox.Event{OrgID: orgID, Mode: "test", MandateID: id, Type: outbox.TypeMandateCreated,
				Data: json.RawMessage(`{}`), OccurredAt: time.Now().UTC(), DedupeKey: "c:" + id},
		}); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name   string
		filter MandateFilter
		want   int
	}{
		{"no filter", MandateFilter{}, 3},
		{"status present", MandateFilter{Statuses: []string{"created"}}, 3},
		{"status absent", MandateFilter{Statuses: []string{"completed"}}, 0},
		{"status set includes match", MandateFilter{Statuses: []string{"completed", "created"}}, 3},
		{"agent match", MandateFilter{Agent: agentID}, 3},
		{"agent miss", MandateFilter{Agent: ids.New("agt")}, 0},
		{"status and agent compose", MandateFilter{Statuses: []string{"created"}, Agent: agentID}, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			list, err := s.ListMandates(ctx, orgID, "test", tc.filter, 10, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(list) != tc.want {
				t.Errorf("listed %d mandates, want %d", len(list), tc.want)
			}
		})
	}
}

func TestMandateLifecycleCommandsAreAtomic(t *testing.T) {
	s := testStore(t)
	sig := testSigner(t)
	ctx := context.Background()
	orgID, actorID, agentID, agentRevID := seedAgentFor(t, s)
	mandateID := ids.New("mnd")

	signed, err := shadway.Mandate{
		ID: mandateID, Version: 1, TaskID: mandateID,
		ExpiresAt: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
	}.Sign(sig)
	if err != nil {
		t.Fatal(err)
	}
	signedDoc, err := json.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	createdAt := time.Date(2026, 8, 18, 12, 0, 0, 0, time.UTC)
	if err := s.CreateMandate(ctx, NewMandate{
		MandateID: mandateID, OrgID: orgID, Mode: "test", AgentID: agentID,
		AgentRevisionID: agentRevID, Objective: "finish the work", CreatedBy: actorID,
		Authority: []byte(`{}`), SignedDocument: signedDoc,
		Created: outbox.Event{
			OrgID: orgID, Mode: "test", MandateID: mandateID,
			Type: outbox.TypeMandateCreated, Data: json.RawMessage(`{}`),
			OccurredAt: createdAt, DedupeKey: "created:" + mandateID,
		},
	}); err != nil {
		t.Fatal(err)
	}
	checkpoint := agent.State{Spent: 75, ActionCount: 2, Outcome: "work preserved"}
	if err := s.SaveState(ctx, mandateID, checkpoint); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateMandateStatus(ctx, mandateID, StatusUpdate{Status: "working"}); err != nil {
		t.Fatal(err)
	}

	pauseAt := createdAt.Add(time.Minute)
	applied, err := s.RequestMandatePause(ctx, MandateCommand{
		MandateID:      mandateID,
		OrgID:          orgID,
		Mode:           "test",
		ExpectedStatus: "working",
		Summary:        "Pause requested: review",
		At:             pauseAt,
	})
	if err != nil {
		t.Fatalf("request pause: %v", err)
	}
	if !applied {
		t.Fatal("pause compare-and-set did not apply")
	}
	control, err := s.GetTaskControl(ctx, mandateID)
	if err != nil {
		t.Fatal(err)
	}
	if !control.PauseRequested || control.Status == "canceled" {
		t.Errorf("control after pause = %+v", control)
	}
	head, err := s.GetMandate(ctx, mandateID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if head.Status != "working" || head.PauseKind == nil || *head.PauseKind != "manual" {
		t.Errorf("head after pause request = %+v", head)
	}

	pausedAt := pauseAt.Add(time.Minute)
	if err := s.ProjectMandateStatus(ctx, mandateID, StatusUpdate{Status: "paused"}, outbox.Event{
		OrgID: orgID, Mode: "test", MandateID: mandateID,
		Type: outbox.TypeMandateStatusChanged, Data: json.RawMessage(`{}`), OccurredAt: pausedAt,
	}); err != nil {
		t.Fatalf("project paused: %v", err)
	}

	resumeAt := pausedAt.Add(time.Minute)
	taskID, applied, err := s.ResumeMandate(ctx, MandateCommand{
		MandateID:      mandateID,
		OrgID:          orgID,
		Mode:           "test",
		ExpectedStatus: "paused",
		Summary:        "Resuming.",
		At:             resumeAt,
		Event: outbox.Event{
			OrgID:      orgID,
			Mode:       "test",
			MandateID:  mandateID,
			Type:       outbox.TypeMandateStatusChanged,
			Data:       json.RawMessage(`{}`),
			OccurredAt: resumeAt,
		},
	})
	if err != nil {
		t.Fatalf("resume mandate: %v", err)
	}
	if !applied || taskID != mandateID+"/r2" {
		t.Fatalf("resume = (%q, %v), want (%q, true)", taskID, applied, mandateID+"/r2")
	}
	resumedState, err := s.LoadState(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if resumedState.Spent != checkpoint.Spent || resumedState.ActionCount != checkpoint.ActionCount || resumedState.Outcome != checkpoint.Outcome {
		t.Errorf("resumed checkpoint = %+v, want %+v", resumedState, checkpoint)
	}
	head, err = s.GetMandate(ctx, mandateID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if head.Status != "created" || head.PauseKind != nil {
		t.Errorf("head after resume = %+v", head)
	}
	control, err = s.GetTaskControl(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if control.PauseRequested || control.Status == "canceled" {
		t.Errorf("resumed control = %+v, want zero", control)
	}

	cancelAt := resumeAt.Add(time.Minute)
	applied, err = s.CancelMandate(ctx, MandateCommand{
		MandateID:      mandateID,
		OrgID:          orgID,
		Mode:           "test",
		ExpectedStatus: "created",
		Summary:        "Canceled: no longer needed",
		At:             cancelAt,
		Event: outbox.Event{
			OrgID:      orgID,
			Mode:       "test",
			MandateID:  mandateID,
			Type:       outbox.TypeMandateStatusChanged,
			Data:       json.RawMessage(`{}`),
			OccurredAt: cancelAt,
		},
	})
	if err != nil {
		t.Fatalf("cancel mandate: %v", err)
	}
	if !applied {
		t.Fatal("cancel compare-and-set did not apply")
	}
	head, err = s.GetMandate(ctx, mandateID, orgID, "test")
	if err != nil {
		t.Fatal(err)
	}
	if head.Status != "canceled" || head.CurrentSummary != "Canceled: no longer needed" {
		t.Errorf("head after cancel = %+v", head)
	}

	applied, err = s.CancelMandate(ctx, MandateCommand{
		MandateID:      mandateID,
		OrgID:          orgID,
		Mode:           "test",
		ExpectedStatus: "created",
		Summary:        "duplicate",
		At:             cancelAt,
		Event: outbox.Event{
			OrgID:      orgID,
			Mode:       "test",
			MandateID:  mandateID,
			Type:       outbox.TypeMandateStatusChanged,
			Data:       json.RawMessage(`{}`),
			OccurredAt: cancelAt,
		},
	})
	if err != nil {
		t.Fatalf("stale cancel: %v", err)
	}
	if applied {
		t.Error("stale cancel compare-and-set applied")
	}
	if seqs := mandateEventSequences(t, s, mandateID); len(seqs) != 4 {
		t.Errorf("lifecycle event sequences = %v, want four events (stale no-op must not append)", seqs)
	}
}
