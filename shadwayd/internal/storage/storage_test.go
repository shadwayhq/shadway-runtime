package storage

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/ledger"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
)

// These are integration tests against a real Postgres. They self-skip when
// SHADWAYD_TEST_DATABASE_URL is unset (as in the DB-free CI job) and run in the
// Postgres CI job and locally against the dev database. Each test uses fresh,
// random ids so runs are independent without needing to delete append-only rows.

func testStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("SHADWAYD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SHADWAYD_TEST_DATABASE_URL unset; skipping Postgres integration test")
	}
	s, err := New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// fixedClock returns a time with sub-microsecond precision, so tests prove the
// recorder truncates to microseconds before hashing (or the chain would fail
// verification after a Postgres round-trip).
type fixedClock struct{ t time.Time }

func (c fixedClock) Now() time.Time { return c.t }

// seedMandate inserts the minimal fixture chain a task needs (org, actor, agent,
// agent revision, mandate) and returns the org and mandate ids.
func seedMandate(t *testing.T, s *Store) (orgID, mandateID string) {
	t.Helper()
	ctx := context.Background()
	orgID = ids.New("org")
	if err := s.CreateOrganization(ctx, orgID, "Test Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	actorID := ids.New("act")
	agentID := ids.New("agt")
	agentRevID := ids.New("agr")
	mandateID = ids.New("mnd")
	execs := []string{
		`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,'test','machine','Test')`,
		`insert into agents (id, org_id, mode, name, model) values ($1,$2,'test','A','anthropic/claude-x')`,
	}
	if _, err := s.pool.Exec(ctx, execs[0], actorID, orgID); err != nil {
		t.Fatalf("seed actor: %v", err)
	}
	if _, err := s.pool.Exec(ctx, execs[1], agentID, orgID); err != nil {
		t.Fatalf("seed agent: %v", err)
	}
	if _, err := s.pool.Exec(ctx,
		`insert into agent_revisions (id, agent_id, revision, name, model) values ($1,$2,1,'A','anthropic/claude-x')`,
		agentRevID, agentID); err != nil {
		t.Fatalf("seed agent revision: %v", err)
	}
	if _, err := s.pool.Exec(ctx,
		`insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, created_by)
		 values ($1,$2,'test',$3,$4,'do a thing','working',$5)`,
		mandateID, orgID, agentID, agentRevID, actorID); err != nil {
		t.Fatalf("seed mandate: %v", err)
	}
	return orgID, mandateID
}

func seedTask(t *testing.T, s *Store, orgID, mandateID, taskID string, run int32) {
	t.Helper()
	if err := s.CreateTask(context.Background(), TaskRow{
		TaskID: taskID, MandateID: mandateID, OrgID: orgID, Mode: "test", Run: run, RuntimeStatus: "running",
	}); err != nil {
		t.Fatalf("seed task run %d: %v", run, err)
	}
}

func TestWebhookDeliveryClaimExecutesAgainstMigratedSchema(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	endpoint, err := s.CreateWebhookEndpoint(ctx, NewWebhookEndpoint{
		OrgID: orgID, Mode: "test", URL: "https://hooks.example.com/events",
		SubscribedEvents: []string{string(outbox.TypeMandateCreated)},
		SecretCiphertext: []byte("sealed-test-secret"), Metadata: []byte(`{}`),
	})
	if err != nil {
		t.Fatalf("create webhook endpoint: %v", err)
	}
	now := time.Now().UTC()
	if err := s.AppendEvent(ctx, outbox.Event{
		OrgID: orgID, Mode: "test", MandateID: mandateID, Type: outbox.TypeMandateCreated,
		Data: []byte(`{"mandate":{"id":"test"}}`), OccurredAt: now, DedupeKey: ids.New("ded"),
	}); err != nil {
		t.Fatalf("append event: %v", err)
	}
	delivery, err := s.ClaimWebhookDelivery(ctx, ids.New("whl"), now.Add(time.Minute), now.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("claim webhook delivery: %v", err)
	}
	if delivery.EndpointID != endpoint.ID || delivery.AttemptCount != 1 {
		t.Fatalf("delivery = %+v, want endpoint %s attempt 1", delivery, endpoint.ID)
	}
}

func evt(id string, wake int) agent.Event {
	return agent.Event{
		ID:       id,
		Wake:     wake,
		Action:   shadway.Action{Name: "email.send", Params: map[string]any{"to": "x@example.com"}},
		Decision: shadway.Decision{Verdict: shadway.Allow, Rule: "allow-email"},
		Result:   &shadway.Result{OK: true, Proof: "evidence:" + id},
	}
}

// verifyChain walks entries starting from seed and returns whether the whole
// chain is internally consistent.
func verifyChain(seed ledger.Entry, entries []ledger.Entry) bool {
	prev := seed
	for _, e := range entries {
		if !ledger.Verify(prev, e) {
			return false
		}
		prev = e
	}
	return true
}

func TestLedgerChainAndIdempotency(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)

	// A clock with nanoseconds present, to prove microsecond truncation.
	rec := NewRecorder(s, fixedClock{t: time.Date(2026, 8, 13, 10, 0, 0, 123456789, time.UTC)})

	for i := 0; i < 3; i++ {
		if err := rec.Record(ctx, taskID, evt(ids.New("ev"), i)); err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}
	// Re-record the same operation id: must be an idempotent no-op.
	replayed := evt(ids.New("ev"), 3)
	if err := rec.Record(ctx, taskID, replayed); err != nil {
		t.Fatalf("record replayed: %v", err)
	}
	if err := rec.Record(ctx, taskID, replayed); err != nil {
		t.Fatalf("re-record replayed: %v", err)
	}

	entries, err := s.ListLedgerByTask(ctx, taskID)
	if err != nil {
		t.Fatalf("list ledger: %v", err)
	}
	if len(entries) != 4 {
		t.Fatalf("want 4 entries (replay deduped), got %d", len(entries))
	}
	if !verifyChain(ledger.Entry{}, entries) {
		t.Fatal("chain failed verification after round-trip")
	}
	for _, e := range entries {
		if e.At.Truncate(time.Microsecond) != e.At {
			t.Fatalf("entry %d timestamp not microsecond-truncated: %v", e.Seq, e.At)
		}
	}
}

// TestLedgerCarriesConsequenceAndVerification proves the two slice-9 payloads
// round-trip on an execution entry and do not disturb the hash chain: an entry
// that carries them verifies, an entry that omits them verifies in the same
// chain, and the values come back byte-for-byte.
func TestLedgerCarriesConsequenceAndVerification(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	rec := NewRecorder(s, fixedClock{t: time.Date(2026, 8, 27, 10, 0, 0, 0, time.UTC)})

	// A plain execution with neither payload, then one carrying both, so the
	// chain mixes entries with and without the new columns.
	if err := rec.Record(ctx, taskID, evt(ids.New("ev"), 0)); err != nil {
		t.Fatalf("record plain: %v", err)
	}
	assessed := evt(ids.New("ev"), 1)
	assessed.Consequence = &shadway.Consequence{
		Level: shadway.ConsequenceHigh, ExternalCommitment: true, Rationale: "external send moving a material amount",
	}
	assessed.Verification = &shadway.Verification{Verdict: shadway.VerifyPass, Reason: "pass"}
	if err := rec.Record(ctx, taskID, assessed); err != nil {
		t.Fatalf("record assessed: %v", err)
	}

	entries, err := s.ListLedgerByTask(ctx, taskID)
	if err != nil {
		t.Fatalf("list ledger: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("want 2 entries, got %d", len(entries))
	}
	if !verifyChain(ledger.Entry{}, entries) {
		t.Fatal("chain failed verification with a consequence/verification entry present")
	}
	if entries[0].Consequence != nil || entries[0].Verification != nil {
		t.Errorf("plain entry carried payloads: %+v", entries[0])
	}
	got := entries[1]
	if got.Consequence == nil || got.Consequence.Level != shadway.ConsequenceHigh || !got.Consequence.ExternalCommitment {
		t.Errorf("consequence round-trip = %+v", got.Consequence)
	}
	if got.Verification == nil || got.Verification.Verdict != shadway.VerifyPass {
		t.Errorf("verification round-trip = %+v", got.Verification)
	}
}

func TestLedgerCrossRunContinuity(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	rec := NewRecorder(s, fixedClock{t: time.Date(2026, 8, 13, 11, 0, 0, 0, time.UTC)})

	run1 := mandateID
	seedTask(t, s, orgID, mandateID, run1, 1)
	for i := 0; i < 2; i++ {
		if err := rec.Record(ctx, run1, evt(ids.New("ev"), i)); err != nil {
			t.Fatalf("run1 record: %v", err)
		}
	}
	run1Entries, _ := s.ListLedgerByTask(ctx, run1)
	run1Tail := run1Entries[len(run1Entries)-1]

	// A resumed run: a new task under the same mandate.
	run2 := mandateID + "/r2"
	seedTask(t, s, orgID, mandateID, run2, 2)
	if err := rec.Record(ctx, run2, evt(ids.New("ev"), 0)); err != nil {
		t.Fatalf("run2 record: %v", err)
	}
	run2Entries, _ := s.ListLedgerByTask(ctx, run2)

	// The resumed run restarts sequence at 1 but links onto the previous run's
	// terminal hash.
	if run2Entries[0].Seq != 1 {
		t.Fatalf("resumed run should restart seq at 1, got %d", run2Entries[0].Seq)
	}
	if run2Entries[0].PrevHash != run1Tail.Hash {
		t.Fatalf("resumed run genesis prev_hash = %q, want previous run tail %q", run2Entries[0].PrevHash, run1Tail.Hash)
	}

	// The whole mandate verifies as one continuous chain: run1 from zero, then
	// run2 seeded with run1's tail.
	if !verifyChain(ledger.Entry{}, run1Entries) {
		t.Fatal("run1 chain invalid")
	}
	if !verifyChain(ledger.Entry{Seq: 0, Hash: run1Tail.Hash}, run2Entries) {
		t.Fatal("run2 chain does not continue run1")
	}

	// ListLedgerByMandate returns both runs in chain order.
	all, err := s.ListLedgerByMandate(ctx, mandateID)
	if err != nil {
		t.Fatalf("list by mandate: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("want 3 entries across runs, got %d", len(all))
	}
}

func TestLedgerRejectsDuplicateSeq(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	rec := NewRecorder(s, fixedClock{t: time.Now().UTC()})
	if err := rec.Record(ctx, taskID, evt(ids.New("ev"), 0)); err != nil {
		t.Fatalf("record: %v", err)
	}
	// A hand-built entry at seq 1 (already taken) with a different operation id
	// must be rejected by the (task_id, seq) primary key.
	dup := ledger.Entry{TaskID: taskID, Seq: 1, OperationID: ids.New("ev"), Kind: ledger.KindActionExecuted,
		Action: shadway.Action{Name: "x"}, At: time.Now().UTC().Truncate(time.Microsecond), Hash: "deadbeef"}
	if err := s.Append(ctx, dup); err == nil {
		t.Fatal("expected duplicate-seq append to be rejected")
	}
}

func TestStateRoundTrip(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)

	if st, err := s.LoadState(ctx, taskID); err != nil || st.Status != "" {
		t.Fatalf("fresh task should load zero state, got %+v err %v", st, err)
	}
	want := agent.State{
		Spent:                  4200,
		ActionCount:            3,
		CapabilityActionCounts: map[string]int{"email": 2},
		ConsecutiveFailures:    1,
		Status:                 agent.StatusRunning,
		Outcome:                "in progress",
	}
	if err := s.SaveState(ctx, taskID, want); err != nil {
		t.Fatalf("save state: %v", err)
	}
	got, err := s.LoadState(ctx, taskID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if got.Spent != want.Spent || got.ActionCount != want.ActionCount ||
		got.ConsecutiveFailures != want.ConsecutiveFailures || got.Status != want.Status ||
		got.CapabilityActionCounts["email"] != 2 {
		t.Fatalf("state round-trip mismatch: got %+v want %+v", got, want)
	}
}

func TestJobProgressFollowsThePlanAndSkipsQuietSaves(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	seedTask(t, s, orgID, mandateID, mandateID, 1)

	if err := s.SaveState(ctx, mandateID, agent.State{Status: agent.StatusRunning}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetJobProgress(ctx, orgID, "test", mandateID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a job with no plan has progress: %v", err)
	}
	st := agent.State{Status: agent.StatusRunning, Plan: agent.WorkPlan{ActiveID: "wi_2", Items: []agent.WorkItem{
		{ID: "wi_1", Title: "Book Ana", Status: agent.WorkDone, Closure: agent.ClosureConfirmed},
		{ID: "wi_2", Title: "Book Leo", Status: agent.WorkActive},
	}}}
	if err := s.SaveState(ctx, mandateID, st); err != nil {
		t.Fatal(err)
	}
	p, err := s.GetJobProgress(ctx, orgID, "test", mandateID)
	if err != nil {
		t.Fatal(err)
	}
	if p.Total != 2 || p.Done != 1 || p.Active != "Book Leo" || len(p.Items) != 2 || p.Items[1].Status != "active" {
		t.Fatalf("progress = %+v", p)
	}
	// A save that changes nothing a person sees leaves the row alone.
	st.Spent = 100
	if err := s.SaveState(ctx, mandateID, st); err != nil {
		t.Fatal(err)
	}
	again, err := s.GetJobProgress(ctx, orgID, "test", mandateID)
	if err != nil {
		t.Fatal(err)
	}
	if !again.UpdatedAt.Equal(p.UpdatedAt) {
		t.Fatal("a quiet save rewrote the progress row")
	}
}

func TestUsageReplayIdempotency(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	opID := "exec:" + mandateID + ":0:0"
	rec := UsageRecord{OperationID: opID, OrgID: orgID, Mode: "test", MandateID: mandateID,
		Capability: "email", ActionClass: "send", Units: 5, At: time.Now().UTC()}
	for i := 0; i < 3; i++ {
		if err := s.RecordUsage(ctx, rec); err != nil {
			t.Fatalf("record usage %d: %v", i, err)
		}
	}
	sum, err := s.SumUsageByMandate(ctx, mandateID)
	if err != nil {
		t.Fatalf("sum usage: %v", err)
	}
	if sum != 5 {
		t.Fatalf("replayed usage should count once (5), got %d", sum)
	}
}

func TestApiKeyAndActorLifecycle(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, _ := seedMandate(t, s)

	keyID := ids.New("ak")
	hash := sha256.Sum256([]byte("sk_test_" + keyID))
	if _, err := s.CreateApiKey(ctx, NewApiKey{ID: keyID, OrgID: orgID, Name: "srv", Mode: "test",
		SecretHash: hash[:], Last4: "abcd", Metadata: []byte(`{}`)}); err != nil {
		t.Fatalf("create api key: %v", err)
	}
	found, err := s.GetApiKeyBySecretHash(ctx, hash[:])
	if err != nil || found.ID != keyID {
		t.Fatalf("lookup by secret hash: got %+v err %v", found, err)
	}
	wrong := sha256.Sum256([]byte("wrong"))
	if _, err := s.GetApiKeyBySecretHash(ctx, wrong[:]); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown secret should be ErrNotFound, got %v", err)
	}
	revoked, err := s.RevokeApiKey(ctx, keyID, orgID, "live")
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if revoked.Status != "revoked" || revoked.RevokedAt == nil {
		t.Fatalf("revoked key = %+v, want revoked status and timestamp", revoked)
	}
	revokedAgain, err := s.RevokeApiKey(ctx, keyID, orgID, "live")
	if err != nil {
		t.Fatalf("re-revoke: %v", err)
	}
	if revokedAgain.Status != revoked.Status || revokedAgain.RevokedAt == nil || !revokedAgain.RevokedAt.Equal(*revoked.RevokedAt) {
		t.Fatalf("re-revoke changed key: first = %+v, second = %+v", revoked, revokedAgain)
	}

	// Minting a machine actor for a key is idempotent under repeated calls.
	a1, err := s.EnsureMachineActor(ctx, ids.New("act"), orgID, "test", "srv", keyID)
	if err != nil {
		t.Fatalf("mint actor: %v", err)
	}
	a2, err := s.EnsureMachineActor(ctx, ids.New("act"), orgID, "test", "srv", keyID)
	if err != nil {
		t.Fatalf("mint actor again: %v", err)
	}
	if a1 != a2 {
		t.Fatalf("machine actor should be stable per key: %s != %s", a1, a2)
	}
}

func TestIdempotencyClaimAndReplay(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, _ := seedMandate(t, s)
	key := ids.New("idem")
	fp := sha256.Sum256([]byte("POST /v1/mandates {...}"))

	if err := s.ClaimIdempotencyKey(ctx, orgID, "live", "2026-08-12", key, fp[:], ids.New("req")); err != nil {
		t.Fatalf("claim: %v", err)
	}
	rec, err := s.GetIdempotencyKey(ctx, orgID, "live", "2026-08-12", key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if rec.Completed() {
		t.Fatal("freshly claimed key should not be completed")
	}
	firstReq := rec.RequestID

	// A second claim of the same key is a no-op: the first holder stands.
	if err := s.ClaimIdempotencyKey(ctx, orgID, "live", "2026-08-12", key, fp[:], ids.New("req")); err != nil {
		t.Fatalf("second claim: %v", err)
	}
	rec2, _ := s.GetIdempotencyKey(ctx, orgID, "live", "2026-08-12", key)
	if rec2.RequestID != firstReq {
		t.Fatalf("second claim overwrote the first holder: %s -> %s", firstReq, rec2.RequestID)
	}

	if err := s.CompleteIdempotencyKey(ctx, orgID, "live", "2026-08-12", key, 201, []byte(`{}`), []byte(`{"id":"mnd_x"}`)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	done, _ := s.GetIdempotencyKey(ctx, orgID, "live", "2026-08-12", key)
	if !done.Completed() || *done.ResponseStatus != 201 || string(done.ResponseBody) != `{"id":"mnd_x"}` {
		t.Fatalf("completed record should replay stored response, got %+v", done)
	}
}

// TestLedgerRecordsNewKinds proves the C1 vocabulary round-trips through
// Postgres: a rejection, a denial, an inference failure, and a loop note each
// persist with their kind and payload, the mixed-kind chain verifies end to end,
// and the per-kind CHECK constraints (migration 0028) accept these shapes.
func TestLedgerRecordsNewKinds(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)
	rec := NewRecorder(s, fixedClock{t: time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)})

	events := []agent.Event{
		{
			ID:   ids.New("ev"),
			Kind: agent.EventActionRejected,
			Rejection: &ledger.Rejection{
				Proposal: shadway.ProposedAction{Name: "mailbox.read_thread", Params: map[string]any{"body": "x"}},
				Reason:   "schema_mismatch",
				Fields:   []string{"body", "to"},
			},
		},
		{
			ID:       ids.New("ev"),
			Kind:     agent.EventActionDenied,
			Action:   shadway.Action{Name: "mailbox.send"},
			Decision: shadway.Decision{Verdict: shadway.Deny, Reason: "requirements:unbacked_principal_claim"},
		},
		{
			ID:               ids.New("ev"),
			Kind:             agent.EventInferenceFailed,
			InferenceFailure: &ledger.InferenceFailure{Class: "malformed_response", Attempt: 1, Message: "empty tool name"},
		},
		{
			ID:   ids.New("ev"),
			Kind: agent.EventLoopNote,
			Loop: &ledger.LoopEvent{Code: "await_refused", Detail: "no executed outbound to wait on"},
			Note: "no executed outbound to wait on",
		},
	}
	for i, ev := range events {
		if err := rec.Record(ctx, taskID, ev); err != nil {
			t.Fatalf("record %d (%s): %v", i, ev.Kind, err)
		}
	}

	entries, err := s.ListLedgerByTask(ctx, taskID)
	if err != nil {
		t.Fatalf("list ledger: %v", err)
	}
	if len(entries) != len(events) {
		t.Fatalf("want %d entries, got %d", len(events), len(entries))
	}
	if !verifyChain(ledger.Entry{}, entries) {
		t.Fatal("chain failed verification with the new kinds present")
	}

	wantKind := []string{
		ledger.KindActionRejected, ledger.KindActionDenied,
		ledger.KindInferenceFailed, ledger.KindLoopNote,
	}
	for i, e := range entries {
		if e.Kind != wantKind[i] {
			t.Errorf("entry %d kind = %q, want %q", i, e.Kind, wantKind[i])
		}
	}
	if r := entries[0].Rejection; r == nil || r.Reason != "schema_mismatch" || len(r.Fields) != 2 {
		t.Errorf("rejection round-trip = %+v", entries[0].Rejection)
	}
	if entries[1].ResultRef != "" {
		t.Errorf("denied entry carried a result ref: %q", entries[1].ResultRef)
	}
	if f := entries[2].InferenceFailure; f == nil || f.Class != "malformed_response" {
		t.Errorf("inference failure round-trip = %+v", entries[2].InferenceFailure)
	}
	if l := entries[3].Loop; l == nil || l.Code != "await_refused" {
		t.Errorf("loop note round-trip = %+v", entries[3].Loop)
	}
}

// TestLedgerAppendRejectsEmptyKind proves the storage layer no longer guesses a
// kind: a kindless entry is refused rather than silently booked as an execution.
func TestLedgerAppendRejectsEmptyKind(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID := seedMandate(t, s)
	taskID := mandateID
	seedTask(t, s, orgID, mandateID, taskID, 1)

	// Link accepts an empty (legacy) kind, so it seals; the storage layer is the
	// one that must refuse to persist it without a kind.
	sealed, err := ledger.Link(ledger.Entry{}, ledger.Entry{
		TaskID:      taskID,
		OperationID: ids.New("ev"),
		Action:      shadway.Action{Name: "mailbox.send"},
		At:          time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	if err := s.Append(ctx, sealed); err == nil {
		t.Fatal("Append persisted an entry with no kind; want error")
	}
}
