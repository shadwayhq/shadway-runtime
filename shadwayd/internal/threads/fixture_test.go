package threads

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/reqctx"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signer"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/sourcecatalog"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// planFunc is a scripted model driver: each test decides what the model
// "says" and when.
type planFunc func(context.Context, modeldriver.Request) (modeldriver.Completion, error)

func (f planFunc) Plan(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
	return f(ctx, req)
}

type allModels struct{}

func (allModels) Supports(string) bool { return true }

type noopStarter struct{}

func (noopStarter) Start(context.Context, string) error { return nil }

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

// fixture is one seeded workspace person with a thread service over the real
// store and runtime services.
type fixture struct {
	t        *testing.T
	ctx      context.Context
	store    *storage.Store
	pool     *pgxpool.Pool
	svc      *Service
	p        reqctx.Principal
	mandates *service.Mandates
	agents   *service.Agents
	events   *service.Events
}

// newFixture builds a Service whose chat model is plan. mutate may adjust the
// dependencies before the service is built.
func newFixture(t *testing.T, plan planFunc, mutate ...func(*Deps)) *fixture {
	t.Helper()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	ctx := context.Background()
	store, err := storage.New(ctx, dsn)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(store.Close)
	pool := dbtest.Pool(t)

	orgID, actorID := ids.New("org"), ids.New("act")
	if err := store.CreateOrganization(ctx, orgID, "Thread Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}
	seed := []struct {
		sql  string
		args []any
	}{
		{`insert into actors (id, org_id, mode, type, display_name) values ($1, $2, 'test', 'human', 'Person')`, []any{actorID, orgID}},
		{`insert into capabilities (id, org_id, mode, name, execution_mode) values ($1, $2, 'test', 'email.send', 'available')`, []any{ids.New("cap"), orgID}},
	}
	for _, s := range seed {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if _, err := pool.Exec(ctx,
		`insert into capability_revisions (id, capability_id, revision, description, risk, effect,
		   input_schema, output_schema, authorize, verify, idempotency, schema_hash)
		 select $1, id, 1, 'Send an email', 'communications', 'write', '{}', '{}', '{}', 'none', 'keyed', $2
		 from capabilities where org_id = $3 and name = 'email.send'`,
		ids.New("cpr"), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", orgID); err != nil {
		t.Fatalf("seed capability revision: %v", err)
	}

	key, err := signer.Generate()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := signer.New("k1", map[string]ed25519.PrivateKey{"k1": key})
	if err != nil {
		t.Fatal(err)
	}
	catalog := sourcecatalog.New(store, wallClock{}, sourcecatalog.Options{})
	f := &fixture{
		t: t, ctx: ctx, store: store, pool: pool,
		p:        reqctx.Principal{OrgID: orgID, Mode: "test", ActorID: actorID, HumanUserID: "user_1", CredentialID: "sess_1"},
		mandates: service.NewMandates(store, sig, allModels{}, noopStarter{}, wallClock{}, catalog, nil),
		agents:   service.NewAgents(store, nil, nil, allModels{}, nil, nil),
		events:   service.NewEvents(store),
	}
	registry := modeldriver.NewRegistry()
	registry.Register("test", plan)
	model, err := NewModel(registry, "test/chat")
	if err != nil {
		t.Fatal(err)
	}
	deps := Deps{
		Store: store, Capabilities: service.NewCapabilities(store), Sources: service.NewSources(catalog),
		Agents: f.agents, Mandates: f.mandates, Events: f.events, Model: model, ExecutionModel: "test/agent",
		Decisions: service.NewApprovals(store, nil, wallClock{}, nil, nil, nil),
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Limits:    Limits{StreamPoll: 20 * time.Millisecond, Heartbeat: time.Second},
	}
	for _, m := range mutate {
		m(&deps)
	}
	f.svc, err = New(deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		f.svc.Stop(ctx)
	})
	return f
}

// collect reads a reply's events until its final one.
func collect(t *testing.T, r *Reply) []Event {
	t.Helper()
	defer r.Close()
	var out []Event
	timeout := time.After(10 * time.Second)
	for {
		select {
		case e, open := <-r.Events():
			if !open {
				t.Fatal("reply stream closed before its final event")
			}
			if e.replyID != r.ReplyID {
				continue
			}
			out = append(out, e)
			if e.final(r.ReplyID) {
				return out
			}
		case <-timeout:
			t.Fatalf("no final event; got %d events", len(out))
		}
	}
}

func types(events []Event) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.Type
	}
	return out
}

// streamReply writes reply deltas the way a provider streams them: the
// respond call's arguments grow, and the reply field with them.
func streamReply(req modeldriver.Request, deltas ...string) error {
	text := ""
	for _, d := range deltas {
		text += d
		quoted, err := json.Marshal(text)
		if err != nil {
			return err
		}
		if req.OnToolArguments == nil {
			continue
		}
		args := `{"action":"reply","reply":` + string(quoted[:len(quoted)-1])
		if err := req.OnToolArguments(0, args); err != nil {
			return err
		}
	}
	return nil
}

// turnCompletion is a model reply that makes one respond call.
func turnCompletion(turn Turn) modeldriver.Completion {
	raw, _ := json.Marshal(turn)
	return modeldriver.Completion{
		StopReason: modeldriver.StopToolUse,
		ToolCalls:  []modeldriver.ToolCall{{Name: respondToolName, Input: raw}},
	}
}

// textReply is a model that streams deltas and answers in the chat.
func textReply(deltas ...string) planFunc {
	return func(_ context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
		if err := streamReply(req, deltas...); err != nil {
			return modeldriver.Completion{}, err
		}
		return turnCompletion(Turn{Action: actionReply, Reply: strings.Join(deltas, "")}), nil
	}
}

// invoiceJob is a complete job to start.
func invoiceJob() JobSpec {
	return JobSpec{
		Title: "Chase the invoice", Objective: "Collect the overdue invoice from Acme.",
		Instructions: "Email Acme's billing contact.", Capabilities: []string{"email.send"},
		Steps:    []string{"Email Acme's billing contact", "Follow up until they give a date"},
		Guidance: []string{"Stay polite."}, DoneWhen: "Acme confirms a payment date.",
	}
}

// starting is a model that starts invoiceJob on every work turn and narrates
// otherwise.
func starting(_ context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
	if strings.Contains(req.System, `"state":"job_running"`) {
		return turnCompletion(Turn{Action: actionReply, Reply: "It's still running."}), nil
	}
	return turnCompletion(Turn{Action: actionStart, Reply: "Here's the plan.", Job: ptr(invoiceJob())}), nil
}

func ptr[T any](v T) *T { return &v }

// liveThread starts a job from a first message and returns the thread and
// its mandate.
func (f *fixture) liveThread() (threadID, mandateID string) {
	f.t.Helper()
	reply, err := f.svc.Create(f.ctx, f.p, SendInput{Message: "Get Acme to pay", ClientMessageID: "client-msg-1"})
	if err != nil {
		f.t.Fatal(err)
	}
	events := collect(f.t, reply)
	done, ok := events[len(events)-1].Data.(replyDone)
	if !ok || done.Thread.State != gen.ThreadStateLive || done.Thread.Mandate == nil {
		f.t.Fatalf("start reply = %v, want a live thread", types(events))
	}
	return done.Thread.Id, *done.Thread.Mandate
}

func (f *fixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx, query, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// script answers each call with the next completion, repeating the last.
type script struct {
	mu    sync.Mutex
	calls int
	steps []planFunc
}

func (s *script) plan(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
	s.mu.Lock()
	step := s.steps[min(s.calls, len(s.steps)-1)]
	s.calls++
	s.mu.Unlock()
	return step(ctx, req)
}

func (s *script) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}
