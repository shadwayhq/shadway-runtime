package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dbos-inc/dbos-transact-golang/dbos"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/scheduler"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ingresshttp"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ingressinbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Split-mode tests. Each "process" below has its own connection pool and its
// own LISTEN connection and shares nothing with the other but the database,
// which is exactly what separates an api instance from a worker instance.
// The wake deadlines sit under the worker's 5s sweep and the reconciler's 15s
// tick, so passing them proves the NOTIFY path, not the backstop.

const splitDeadline = 3 * time.Second

func openProcessStore(t *testing.T) *storage.Store {
	t.Helper()
	dsn := os.Getenv(dbtest.EnvDatabaseURL)
	if dsn == "" {
		t.Skip(dbtest.EnvDatabaseURL + " unset; skipping Postgres integration test")
	}
	s, err := storage.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// delivered is one wake the worker side handed to DBOS.
type delivered struct {
	workflowID, topic, key string
	sig                    agent.Signal
}

// recordingWake stands in for the worker's DBOS send. It delivers only the
// workflows this test owns and skips the rest, so it never consumes or delays
// another test's rows in the shared database; failFirst makes the first send of each
// owned workflow fail, as a send to a not-yet-started workflow would.
type recordingWake struct {
	mu        sync.Mutex
	owned     map[string]bool
	failFirst map[string]bool
	got       chan delivered
}

func newRecordingWake(owned ...string) *recordingWake {
	w := &recordingWake{owned: map[string]bool{}, failFirst: map[string]bool{}, got: make(chan delivered, 16)}
	for _, id := range owned {
		w.owned[id] = true
	}
	return w
}

func (w *recordingWake) wake(_ context.Context, workflowID, topic string, sig agent.Signal, key string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.owned[workflowID] {
		return storage.ErrWakeSkipped
	}
	if w.failFirst[workflowID] {
		delete(w.failFirst, workflowID)
		return errors.New("workflow does not exist yet")
	}
	w.got <- delivered{workflowID: workflowID, topic: topic, key: key, sig: sig}
	return nil
}

func startWorkerSide(t *testing.T, wake func(context.Context, string, string, agent.Signal, string) error) *controlPlane {
	t.Helper()
	cp := newControlPlane(openProcessStore(t), quietLogger(), wake)
	cp.Start()
	t.Cleanup(cp.Stop)
	select {
	case <-cp.listening:
	case <-time.After(splitDeadline):
		t.Fatal("control plane never subscribed")
	}
	return cp
}

func expectDelivery(t *testing.T, got <-chan delivered, within time.Duration) delivered {
	t.Helper()
	select {
	case d := <-got:
		return d
	case <-time.After(within):
		t.Fatalf("no wake delivered within %v", within)
		return delivered{}
	}
}

// TestSplitModeWakesReachTheWorker proves a decision and a routed webhook
// recorded by an API-only process reach the worker's runtime promptly, once
// each, with their idempotency keys and payloads intact.
func TestSplitModeWakesReachTheWorker(t *testing.T) {
	approvalWF, ingressWF := ids.New("mnd"), ids.New("mnd")
	rec := newRecordingWake(approvalWF, ingressWF)
	startWorkerSide(t, rec.wake)
	api := newWakeOutbox(openProcessStore(t), quietLogger())
	ctx := context.Background()

	sig := agent.Signal{Approved: true, Note: "go ahead", ActionDigest: "sha256:abc", Data: map[string]any{"amount": 12.5}}
	for i := 0; i < 2; i++ { // a retried decision is one message
		if err := api.WakeApproval(ctx, approvalWF, "approval:apr_1", sig, "apr_1:decision"); err != nil {
			t.Fatal(err)
		}
	}
	d := expectDelivery(t, rec.got, splitDeadline)
	if d.workflowID != approvalWF || d.topic != "approval:apr_1" || d.key != "apr_1:decision" || !reflect.DeepEqual(d.sig, sig) {
		t.Fatalf("delivered %+v, want the decision as sent", d)
	}

	evt := agent.Signal{Data: map[string]any{"kind": "email.delivered"}}
	if err := api.IngressWaker().Wake(ingressWF, "await:"+ingressWF, "ingress:5:emailmsg_1", evt); err != nil {
		t.Fatal(err)
	}
	d = expectDelivery(t, rec.got, splitDeadline)
	if d.workflowID != ingressWF || d.key != "ingress:5:emailmsg_1" || !reflect.DeepEqual(d.sig, evt) {
		t.Fatalf("delivered %+v, want the webhook wake", d)
	}

	select {
	case extra := <-rec.got:
		t.Fatalf("a repeated wake was delivered twice: %+v", extra)
	case <-time.After(300 * time.Millisecond):
	}
}

// TestSplitModeWakeRetriesUntilTheRunExists proves a wake that cannot be
// delivered yet is kept and delivered by the worker's backstop sweep.
func TestSplitModeWakeRetriesUntilTheRunExists(t *testing.T) {
	wf := ids.New("mnd")
	rec := newRecordingWake(wf)
	rec.failFirst[wf] = true
	startWorkerSide(t, rec.wake)
	api := newWakeOutbox(openProcessStore(t), quietLogger())
	if err := api.WakeApproval(context.Background(), wf, "await", agent.Signal{Approved: true}, "k1"); err != nil {
		t.Fatal(err)
	}
	d := expectDelivery(t, rec.got, controlSweepInterval+splitDeadline)
	if d.workflowID != wf {
		t.Fatalf("delivered %+v", d)
	}
}

// TestControlPlaneDropsOnlyLongMissingWorkflows proves a wake is dropped only
// when DBOS has kept saying its workflow does not exist, never on another
// failure.
func TestControlPlaneDropsOnlyLongMissingWorkflows(t *testing.T) {
	missing := fmt.Errorf("scheduler: wake: %w", dbos.ErrNonExistentWorkflow)
	outage := errors.New("connection refused")
	cases := []struct {
		name     string
		err      error
		attempts int
		wantKept bool
	}{
		{name: "missing, early", err: missing, attempts: 0, wantKept: true},
		{name: "missing, long enough", err: missing, attempts: maxMissingWorkflowAttempts - 1, wantKept: false},
		{name: "outage, however long", err: outage, attempts: 1000, wantKept: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cp := newControlPlane(nil, quietLogger(), func(context.Context, string, string, agent.Signal, string) error { return tc.err })
			err := cp.deliver(context.Background(), storage.WorkflowWake{
				WorkflowID: "mnd_x", Topic: "await", IdempotencyKey: "k", Payload: []byte(`{}`), Attempts: tc.attempts,
			})
			if kept := err != nil; kept != tc.wantKept {
				t.Fatalf("kept = %v (err %v), want %v", kept, err, tc.wantKept)
			}
		})
	}
}

// fakeCreated lists one created run, standing in for the created-task query
// (the shared test database holds other tests' created runs).
type fakeCreated struct{ taskID string }

func (f fakeCreated) ListCreatedMandateTaskIDs(context.Context, int32) ([]string, error) {
	return []string{f.taskID}, nil
}

type chanStarter chan string

func (c chanStarter) Start(_ context.Context, taskID string) error {
	c <- taskID
	return nil
}

// TestSplitModeStartAndKicksReachTheWorker proves a run an API-only process
// creates is started by the worker at once rather than at the reconciler's
// 15s tick, and that answered-need kicks reach the worker's runners.
func TestSplitModeStartAndKicksReachTheWorker(t *testing.T) {
	taskID := ids.New("mnd")
	started := make(chanStarter, 16)
	starter := newMandateStarter(fakeCreated{taskID: taskID}, started, nil, quietLogger())
	starter.Start()
	t.Cleanup(starter.Stop)
	<-started // the reconciler's first pass at boot

	kicks := make(chan string, 16)
	cp := newControlPlane(openProcessStore(t), quietLogger(), newRecordingWake().wake)
	cp.startRuns = starter.Kick
	cp.kickCommands = func() { kicks <- "commands" }
	cp.kickInvocations = func() { kicks <- "invocations" }
	cp.sweepOperations = func() { kicks <- "sweep" }
	cp.deliverOperationWakes = func() { kicks <- "wakes" }
	cp.Start()
	t.Cleanup(cp.Stop)
	<-cp.listening

	api := newWakeOutbox(openProcessStore(t), quietLogger())
	if err := api.Start(context.Background(), taskID); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-started:
		if got != taskID {
			t.Fatalf("started %s, want %s", got, taskID)
		}
	case <-time.After(splitDeadline):
		t.Fatal("the worker did not start the run promptly")
	}

	kinds := []string{
		storage.OperationKickCommands, storage.OperationKickInvocations,
		storage.OperationKickSweep, storage.OperationKickWakes,
	}
	for _, want := range kinds {
		api.kick(want)
		select {
		case got := <-kicks:
			if got != want {
				t.Fatalf("kick = %s, want %s", got, want)
			}
		case <-time.After(splitDeadline):
			t.Fatalf("kick %s never reached the worker", want)
		}
	}
}

// recvApproval is a durable run that waits for one decision, the shape of an
// approval pause.
func recvApproval(ctx dbos.Context, topic string) (agent.Signal, error) {
	return dbos.Recv[agent.Signal](ctx, topic, 30*time.Second)
}

// TestSplitModeDecisionResumesADurableRun is the end-to-end proof with a real
// DBOS runtime: a run waits in the worker, the decision is recorded by an
// API-only process that has no DBOS connection, and the run receives it.
// It needs a Postgres DBOS system database, named by
// SHADWAYD_TEST_SYSTEM_DATABASE_URL.
func TestSplitModeDecisionResumesADurableRun(t *testing.T) {
	sysURL := os.Getenv("SHADWAYD_TEST_SYSTEM_DATABASE_URL")
	if sysURL == "" {
		t.Skip("SHADWAYD_TEST_SYSTEM_DATABASE_URL unset; skipping DBOS integration test")
	}
	ctx := context.Background()
	rt, err := scheduler.New(ctx, scheduler.Config{
		AppName: "shadwayd-split-test", AppVersion: "split-test", SystemDatabaseURL: sysURL, Logger: quietLogger(),
	})
	if err != nil {
		t.Fatal(err)
	}
	dbos.RegisterWorkflow(rt.DBOS(), recvApproval)
	if err := rt.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Stop() })

	wf := ids.New("mnd")
	handle, err := dbos.RunWorkflow(rt.DBOS(), recvApproval, "approval:"+wf, dbos.WithWorkflowID(wf))
	if err != nil {
		t.Fatal(err)
	}
	startWorkerSide(t, func(_ context.Context, workflowID, topic string, sig agent.Signal, key string) error {
		if workflowID != wf {
			return storage.ErrWakeSkipped
		}
		return scheduler.Wake(rt, workflowID, topic, sig, key)
	})

	api := newWakeOutbox(openProcessStore(t), quietLogger())
	want := agent.Signal{Approved: true, Note: "approved from another process", ActionDigest: "sha256:def"}
	if err := api.WakeApproval(ctx, wf, "approval:"+wf, want, "apr_x:decision"); err != nil {
		t.Fatal(err)
	}
	got, err := handle.GetResult()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("run received %+v, want %+v", got, want)
	}
}

// splitTranslator is a verified translation, standing in for a provider's
// signature check and parse.
type splitTranslator struct{ ev ingress.RawEvent }

func (s splitTranslator) Translate(context.Context, http.Header, []byte, time.Time) (ingress.RawEvent, bool, error) {
	return s.ev, true, nil
}

// splitRouter records this test's routed events and skips the rest of the
// shared inbox.
type splitRouter struct {
	id     string
	routed chan string
}

func (r splitRouter) Route(_ context.Context, ev ingress.RawEvent) (ingress.Disposition, error) {
	if ev.ProviderEventID != r.id {
		return "", ingressinbox.ErrSkipped
	}
	r.routed <- ev.ProviderEventID
	return ingress.DispositionRouted, nil
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now().UTC() }

// TestSplitModeWebhookIsAnsweredThenRoutedByTheWorker proves the async ingress
// path across processes: the API's edge answers a verified delivery once it is
// held, without routing it, and the worker routes it promptly on the inbox's
// notification rather than its sweep.
func TestSplitModeWebhookIsAnsweredThenRoutedByTheWorker(t *testing.T) {
	eventID := ids.New("evt")
	routed := make(chan string, 4)
	workerStore := openProcessStore(t)
	drainer := ingressinbox.NewDrainer(workerStore, splitRouter{id: eventID, routed: routed}, nil, quietLogger(), ingressinbox.Config{})
	drainer.Start()
	t.Cleanup(drainer.Stop)
	cp := newControlPlane(workerStore, quietLogger(), newRecordingWake().wake)
	cp.drainIngress = drainer.Kick
	cp.Start()
	t.Cleanup(cp.Stop)
	<-cp.listening

	apiStore := openProcessStore(t)
	inlineRouter, err := ingress.New(ingress.Deps{
		Correlator: failingPort{}, Dedupe: apiStore, Recorder: failingPort{}, Waker: failingPort{},
	})
	if err != nil {
		t.Fatal(err)
	}
	edge, err := ingresshttp.New(ingresshttp.Deps{
		Router: inlineRouter,
		Translators: map[string]provider.Translator{"email": splitTranslator{ev: ingress.RawEvent{
			Provider: "email", ProviderEventID: eventID, Capability: "email", Kind: "email.delivered",
			CorrelationKeys: []string{"message:m1"}, ReceivedAt: time.Now().UTC(),
		}}},
		Clock: wallClock{}, Logger: quietLogger(), Inbox: ingressinbox.NewInbox(apiStore),
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("POST /ingress/{provider}", edge)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/ingress/email", strings.NewReader("{}")))
	if w.Code != http.StatusOK {
		t.Fatalf("edge answered %d, want 200", w.Code)
	}
	select {
	case got := <-routed:
		if got != eventID {
			t.Fatalf("routed %s, want %s", got, eventID)
		}
	case <-time.After(splitDeadline):
		t.Fatal("the worker did not route the held delivery promptly")
	}
}

// failingPort fails any inline routing, proving the edge did not route the
// held delivery itself.
type failingPort struct{}

func (failingPort) Correlate(context.Context, string, []string) (string, string, error) {
	return "", "", errors.New("the edge must not route a held delivery")
}

func (failingPort) Record(context.Context, shadway.ExternalEvent) error {
	return errors.New("the edge must not route a held delivery")
}

func (failingPort) Wake(string, string, string, agent.Signal) error {
	return errors.New("the edge must not route a held delivery")
}
