package inbound

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/sms"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signer"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcecatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type okModels struct{}

func (okModels) Supports(string) bool { return true }

type noopStarter struct{ started []string }

func (s *noopStarter) Start(_ context.Context, taskID string) error {
	s.started = append(s.started, taskID)
	return nil
}

// TestIntakeJobCompilesAndSigns runs the intake step against the real
// mandate service: the intake authority must compile and sign, the job must
// start on the text, and the signed mandate must grant exactly the intake
// actions with sms.send prohibited.
func TestIntakeJobCompilesAndSigns(t *testing.T) {
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	orgID := ids.New("org")
	if err := store.CreateOrganization(ctx, orgID, "Acme Plumbing", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	actions := []string{sms.ActionSend, sms.ActionReply, sms.ActionReadConversation, sms.ActionAttachToJob, sms.ActionOpenJob, sms.ActionEscalate}
	for _, name := range actions {
		capID := ids.New("cap")
		if _, err := pool.Exec(ctx, `insert into capabilities (id, org_id, mode, name, execution_mode) values ($1,$2,'test',$3,'available')`,
			capID, orgID, name); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `insert into capability_revisions (id, capability_id, revision, description, risk, effect,
			input_schema, output_schema, authorize, verify, idempotency, schema_hash)
			values ($1,$2,1,'sms','communications','write','{}','{}','{}','none','keyed',$3)`,
			ids.New("cpr"), capID, strings.Repeat("a", 64)); err != nil {
			t.Fatal(err)
		}
	}
	agentRow, err := store.CreateAgent(ctx, storage.NewAgent{
		OrgID: orgID, Mode: "test", Name: "Front desk", Model: "anthropic/claude-x", Capabilities: actions, Metadata: []byte(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := store.CreateManagedResource(ctx, storage.NewManagedResource{
		OrgID: orgID, Mode: "test", ResourceType: "phone_number", Provider: "phone", IdempotencyKey: ids.New("idem"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ours := fmt.Sprintf("+1415%07d", rand.IntN(10_000_000))
	pn, err := store.CreatePhoneNumber(ctx, storage.NewPhoneNumber{OrgID: orgID, Mode: "test", ResourceID: res.ID, E164: ours, AssignmentStatus: storage.PhoneAvailable})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `update phone_numbers set assignment_status = 'assigned', assigned_agent_id = $2 where id = $1`, pn.ID, agentRow.ID); err != nil {
		t.Fatal(err)
	}
	theirs := fmt.Sprintf("+1628%07d", rand.IntN(10_000_000))
	at := time.Now().UTC()
	rec, err := store.RecordInbound(ctx, storage.InboundRecord{
		ProviderMessageID: ids.New("msg"), WorkspaceAddress: ours, ContactAddress: theirs,
		Body: "My water heater is leaking again", OccurredAt: at, RouteAt: at,
	})
	if err != nil {
		t.Fatal(err)
	}

	key, err := signer.Generate()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := signer.New("k1", map[string]ed25519.PrivateKey{"k1": key})
	if err != nil {
		t.Fatal(err)
	}
	clock := fixedClock{now: at}
	starter := &noopStarter{}
	jobs := service.NewMandates(store, sig, okModels{}, starter, clock, sourcecatalog.New(store, clock, sourcecatalog.Options{}), nil)
	step := &IntakeStep{Jobs: jobs, Store: store, Recorder: &fakeRecorder{}, Clock: clock, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	identity, err := store.ConversationIdentity(ctx, rec.Conversation)
	if err != nil {
		t.Fatal(err)
	}
	out, handled, err := step.Handle(ctx, Message{Conversation: rec.Conversation, Identity: identity, Message: rec.Message})
	if err != nil || !handled {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
	if len(starter.started) != 1 || starter.started[0] != out.MandateID {
		t.Errorf("started = %v", starter.started)
	}

	tm, err := store.LoadMandateForTask(ctx, out.MandateID)
	if err != nil {
		t.Fatal(err)
	}
	var signed shadway.Mandate
	if err := json.Unmarshal(tm.SignedDocument, &signed); err != nil {
		t.Fatal(err)
	}
	if err := signed.Verify(sig); err != nil {
		t.Fatalf("intake authority does not verify: %v", err)
	}
	for _, c := range signed.Capabilities {
		if c == sms.ActionSend {
			t.Errorf("intake was granted sms.send: %v", signed.Capabilities)
		}
	}
	if len(signed.Prohibitions) == 0 {
		t.Error("intake mandate carries no prohibition on sms.send")
	}
	state, err := store.LoadState(ctx, out.MandateID)
	if err != nil {
		t.Fatal(err)
	}
	if state.PendingWake == nil || state.PendingWake.Data["kind"] != KindReceived {
		t.Errorf("intake run does not start on the text: %+v", state.PendingWake)
	}

	// The retry path finds the same job.
	again, handled, err := step.Handle(ctx, Message{Conversation: rec.Conversation, Identity: identity, Message: rec.Message})
	if err != nil || !handled || again.MandateID != out.MandateID || len(starter.started) != 1 {
		t.Errorf("retry = %+v (started %d), want the same job", again, len(starter.started))
	}
}
