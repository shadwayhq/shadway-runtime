package browserbind

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/ledger"
	"github.com/shadwayhq/shadway-runtime/protecteddata"
	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signals"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// testClock is a fixed clock for the drive suite.
type testClock struct{ now time.Time }

func (c testClock) Now() time.Time { return c.now }

// capturingWaker records the wakes the signal router delivers.
type capturingWaker struct {
	mu    sync.Mutex
	wakes []string
}

func (w *capturingWaker) Wake(taskID, _, _ string, _ agent.Signal) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.wakes = append(w.wakes, taskID)
	return nil
}

func (w *capturingWaker) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.wakes)
}

var _ ingress.Waker = (*capturingWaker)(nil)

// fakeSessions is an in-memory browser.Sessions for the drive suite: it serves
// screenshots, records acts for at-most-once proofs, tracks the live URL, and
// injects an act failure at a chosen index.
type fakeSessions struct {
	mu         sync.Mutex
	id         string
	live       bool
	currentURL string
	acts       []browser.Act
	failAt     int
	frame      []byte
	dom        browser.DOMSnapshot
	domErr     error
	// element is what Inspect reports for a clicked point. Its zero value is
	// unavailable, so a test that does not set it exercises the fallback path where
	// the classifier has no element info.
	element browser.ElementInfo
	// starts and releasedIDs record session turnover for rollover proofs.
	starts      []browser.StartSpec
	releasedIDs []string
}

// ExportContext makes fakeSessions a browser.ContextExporter; the blob names
// the session it came from.
func (s *fakeSessions) ExportContext(_ context.Context, id string) (json.RawMessage, error) {
	return json.RawMessage(`{"from":"` + id + `"}`), nil
}

// Inspect makes fakeSessions a browser.Inspector, so a barrier test can give the
// classifier the element semantics Steel cannot supply today.
func (s *fakeSessions) Inspect(_ context.Context, _ string, _, _ int) (browser.ElementInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.element, nil
}

type fakeDisclosure struct {
	mu           sync.Mutex
	decision     runtimeadapt.DisclosureDecision
	resolveCalls int
	authorizes   int
	materializes int
	delivered    int
	unknown      int
}

func (f *fakeDisclosure) ResolveAlias(context.Context, string, string) (runtimeadapt.ResolvedAlias, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolveCalls++
	return runtimeadapt.ResolvedAlias{ValueID: "prv_test", Kind: protecteddata.KindPassword}, true, nil
}

func (f *fakeDisclosure) Authorize(context.Context, protecteddata.DisclosureIntent, string) (runtimeadapt.DisclosureDecision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.authorizes++
	return f.decision, nil
}

func (f *fakeDisclosure) Materialize(context.Context, string) (protecteddata.Plaintext, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.materializes++
	return protecteddata.NewPlaintext([]byte("test-secret")), nil
}

func (f *fakeDisclosure) MarkDelivered(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.delivered++
	return nil
}

func (f *fakeDisclosure) MarkUnknown(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unknown++
	return nil
}

func (s *fakeSessions) Start(_ context.Context, spec browser.StartSpec) (browser.SessionState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.live = true
	s.id = spec.SessionID // the runner's client-chosen id — unique per run
	s.starts = append(s.starts, spec)
	return browser.SessionState{ID: s.id, Live: true, ReplayRef: "vendor://replay/1", CurrentURL: s.currentURL}, nil
}

func (s *fakeSessions) Get(context.Context, string) (browser.SessionState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return browser.SessionState{ID: s.id, Live: s.live, CurrentURL: s.currentURL}, nil
}

func (s *fakeSessions) Screenshot(context.Context, string) (browser.Screenshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.frame != nil {
		return browser.Screenshot{PNG: s.frame}, nil
	}
	return browser.Screenshot{PNG: []byte("frame")}, nil
}

func (s *fakeSessions) DOMSnapshot(context.Context, string) (browser.DOMSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.domErr != nil {
		return browser.DOMSnapshot{}, s.domErr
	}
	return s.dom, nil
}

func (s *fakeSessions) Act(_ context.Context, _ string, act browser.Act) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acts = append(s.acts, act)
	if s.failAt != 0 && len(s.acts) == s.failAt {
		// A transport-shaped error: browser.IsIndeterminate classifies it as
		// effect-unknown, exactly the ambiguous-act case.
		return indeterminateErr{}
	}
	return nil
}

func (s *fakeSessions) ProtectedFill(_ context.Context, _ string, value protecteddata.Plaintext) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.acts = append(s.acts, browser.Act{Kind: browser.ActType, Text: "[protected]"})
	if s.failAt != 0 && len(s.acts) == s.failAt {
		return indeterminateErr{}
	}
	return nil
}

func (s *fakeSessions) Release(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.releasedIDs = append(s.releasedIDs, id)
	// Releasing a session the run already replaced leaves the current one.
	if id == "" || id == s.id {
		s.live = false
	}
	return nil
}

func (s *fakeSessions) released() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.live
}

func (s *fakeSessions) actKinds() []browser.ActKind {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]browser.ActKind, len(s.acts))
	for i, a := range s.acts {
		out[i] = a.Kind
	}
	return out
}

// indeterminateErr is a transport-shaped failure: browser.IsIndeterminate
// classifies any non-canceled, non-definitive error as effect-unknown, which is
// the ambiguous-act case the driver must reconcile rather than re-dispatch.
type indeterminateErr struct{}

func (indeterminateErr) Error() string { return "act outcome unknown" }

// driveFixture seeds a runnable task and returns everything a drive test needs.
type driveFixture struct {
	store    *storage.Store
	runner   *Runner
	sessions *fakeSessions
	model    *scriptedDriver
	waker    *capturingWaker
	clock    testClock
	taskID   string
}

func newDriveFixture(t *testing.T, calls ...modeldriver.Completion) *driveFixture {
	t.Helper()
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

	taskID := seedRunnableTask(t, store, dsn)

	reg := modeldriver.NewRegistry()
	model := &scriptedDriver{calls: calls}
	reg.Register("test", model)
	clock := testClock{now: time.Now().UTC()}
	waker := &capturingWaker{}
	router, err := signals.New(store, waker)
	if err != nil {
		t.Fatal(err)
	}

	b, err := New(Deps{Store: store, Clock: clock, Config: Config{
		SteelAPIKey: "unused", DefaultModel: "test/m", MaxSteps: 5, MaxMinutes: 15,
		Concurrency: 2, SweepInterval: time.Hour, LeaseTTL: time.Minute,
	}})
	if err != nil {
		t.Fatal(err)
	}
	sessions := &fakeSessions{
		currentURL: "https://portal.example.com",
		// A password field the protected-fill suite proposes against; the DOM
		// validation requires presence, visibility, editability, a matching
		// frame origin, and a semantic overlap.
		dom: browser.DOMSnapshot{
			URL:  "https://portal.example.com/login",
			Text: "Sign in to the portal",
			Elements: []browser.DOMElement{{
				Handle: "field-1", FrameOrigin: "https://portal.example.com",
				Role: "textbox", Name: "Password", InputType: "password",
				Editable: true, Visible: true, X: 40, Y: 60, W: 200, H: 24,
			}},
		},
	}
	runner := b.NewRunner(RunnerDeps{
		Sessions: sessions, Reasoner: b.NewReasoner(reg), Signals: router,
	})
	return &driveFixture{store: store, runner: runner, sessions: sessions, model: model, waker: waker, clock: clock, taskID: taskID}
}

// place claims a legacy browser run (no operation link) so the legacy runner and
// driver under test own it. The operation-driven placement path is covered
// separately by the OpDriver test.
func (f *driveFixture) place(t *testing.T) string {
	return f.placeWithAliases(t, nil)
}

func (f *driveFixture) placeWithAliases(t *testing.T, aliases []string) string {
	t.Helper()
	opID := "exec:" + f.taskID + ":0:0"
	tm, err := f.store.LoadMandateForTask(context.Background(), f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.ClaimBrowserRun(context.Background(), storage.NewBrowserRun{
		OperationID: opID, OrgID: tm.OrgID, Mode: tm.Mode, TaskID: f.taskID,
		Objective: "check the portal", StartURL: "https://portal.example.com",
		MaxSteps: 5, MaxMinutes: 15, ViewportWidth: 1280, ViewportHeight: 800, Model: "test/m",
		ProtectedAliases: aliases,
	}); err != nil {
		t.Fatal(err)
	}
	return opID
}

func TestDriveProtectedFillUsesBrokeredSink(t *testing.T) {
	f := newDriveFixture(t,
		toolCall("propose_protected_fill", map[string]any{"alias": "protected.password", "element_handle": "field-1", "semantic": "password"}),
		toolCall("done", map[string]any{"summary": "filled"}),
	)
	disclosure := &fakeDisclosure{decision: runtimeadapt.DisclosureDecision{
		Outcome: runtimeadapt.DisclosureAuthorized, AuthorizationID: "auth_test", Destination: "https://portal.example.com",
	}}
	f.runner.disclosure = disclosure
	opID := f.placeWithAliases(t, []string{"protected.password"})

	settled := f.leaseAndDrive(t, opID)
	if settled.Status != browser.RunCompleted {
		t.Fatalf("status = %s, want completed", settled.Status)
	}
	if disclosure.materializes != 1 || disclosure.delivered != 1 || disclosure.unknown != 0 {
		t.Fatalf("broker calls = materialize:%d delivered:%d unknown:%d", disclosure.materializes, disclosure.delivered, disclosure.unknown)
	}
	entries, err := f.store.ListLedgerByTask(context.Background(), f.taskID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(entries, func(e ledger.Entry) bool { return e.Kind == ledger.KindActionDisclosed }) {
		t.Fatalf("ledger has no %s entry", ledger.KindActionDisclosed)
	}
}

func TestDriveProtectedFillPausesWithoutMaterializing(t *testing.T) {
	f := newDriveFixture(t,
		toolCall("propose_protected_fill", map[string]any{"alias": "protected.password", "element_handle": "field-1", "semantic": "password"}),
	)
	disclosure := &fakeDisclosure{decision: runtimeadapt.DisclosureDecision{
		Outcome: runtimeadapt.DisclosureNeedsApproval, Destination: "https://portal.example.com", Reason: "approval_required",
	}}
	f.runner.disclosure = disclosure
	opID := f.placeWithAliases(t, []string{"protected.password"})

	settled := f.leaseAndDrive(t, opID)
	if settled.Status != browser.RunWaitingInput {
		t.Fatalf("status = %s, want waiting_input", settled.Status)
	}
	if disclosure.materializes != 0 || disclosure.delivered != 0 {
		t.Fatalf("approval-required disclosure reached sink: %+v", disclosure)
	}
}

func TestDriveProtectedUploadFailsClosedBeforeBroker(t *testing.T) {
	f := newDriveFixture(t,
		toolCall("propose_protected_upload", map[string]any{"alias": "protected.file", "element_handle": "upload-1"}),
		toolCall("done", map[string]any{"summary": "continued"}),
	)
	disclosure := &fakeDisclosure{}
	f.runner.disclosure = disclosure
	opID := f.placeWithAliases(t, []string{"protected.file"})

	settled := f.leaseAndDrive(t, opID)
	if settled.Status != browser.RunCompleted {
		t.Fatalf("status = %s, want completed", settled.Status)
	}
	if disclosure.resolveCalls != 0 || disclosure.authorizes != 0 || disclosure.materializes != 0 {
		t.Fatalf("unsupported upload reached broker: %+v", disclosure)
	}
}

// TestDriveProtectedFillDOMValidationFailsClosed drives one fill proposal per
// drift case and proves the alias is never resolved, let alone authorized or
// materialized: DOM validation runs before the broker is consulted, and any
// drift settles the step not_applied so the reasoner decides again.
func TestDriveProtectedFillDOMValidationFailsClosed(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*fakeSessions)
	}{
		{"element missing", func(s *fakeSessions) { s.dom.Elements = nil }},
		{"not visible", func(s *fakeSessions) { s.dom.Elements[0].Visible = false }},
		{"not editable", func(s *fakeSessions) { s.dom.Elements[0].Editable = false }},
		{"frame origin mismatch", func(s *fakeSessions) {
			s.dom.Elements[0].FrameOrigin = "https://evil.example.net"
		}},
		{"semantic drift", func(s *fakeSessions) {
			el := &s.dom.Elements[0]
			el.Name, el.Role, el.InputType = "Search", "searchbox", "text"
		}},
		{"dom unavailable", func(s *fakeSessions) { s.domErr = errors.New("no dom surface") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newDriveFixture(t,
				toolCall("propose_protected_fill", map[string]any{"alias": "protected.password", "element_handle": "field-1", "semantic": "password"}),
				toolCall("done", map[string]any{"summary": "moved on"}),
			)
			disclosure := &fakeDisclosure{decision: runtimeadapt.DisclosureDecision{
				Outcome: runtimeadapt.DisclosureAuthorized, AuthorizationID: "auth_test",
			}}
			f.runner.disclosure = disclosure
			tc.mutate(f.sessions)
			opID := f.placeWithAliases(t, []string{"protected.password"})

			settled := f.leaseAndDrive(t, opID)
			if settled.Status != browser.RunCompleted {
				t.Fatalf("status = %s, want completed", settled.Status)
			}
			if disclosure.resolveCalls != 0 || disclosure.authorizes != 0 || disclosure.materializes != 0 {
				t.Fatalf("drift reached the broker: %+v", disclosure)
			}
			if settled.Sensitive {
				t.Fatal("run marked sensitive without a materialization")
			}
			for _, k := range f.sessions.actKinds() {
				if k == browser.ActType {
					t.Fatal("something was typed despite the refused fill")
				}
			}
		})
	}
}

// TestDriveProtectedFillEntersSensitiveMode proves the durable sensitive bit is
// set by a materialized fill and that the very next model turn is built for it:
// SensitiveVision on, and — with no leak guard wired to prove the DOM clean —
// no image part at all.
func TestDriveProtectedFillEntersSensitiveMode(t *testing.T) {
	f := newDriveFixture(t,
		toolCall("propose_protected_fill", map[string]any{"alias": "protected.password", "element_handle": "field-1", "semantic": "password"}),
		toolCall("done", map[string]any{"summary": "filled"}),
	)
	disclosure := &fakeDisclosure{decision: runtimeadapt.DisclosureDecision{
		Outcome: runtimeadapt.DisclosureAuthorized, AuthorizationID: "auth_test", Destination: "https://portal.example.com",
	}}
	f.runner.disclosure = disclosure
	opID := f.placeWithAliases(t, []string{"protected.password"})

	settled := f.leaseAndDrive(t, opID)
	if settled.Status != browser.RunCompleted {
		t.Fatalf("status = %s, want completed", settled.Status)
	}
	if !settled.Sensitive {
		t.Fatal("run did not enter durable sensitive mode")
	}

	// The driver focused the verified node itself: a click preceded the fill.
	kinds := f.sessions.actKinds()
	if len(kinds) != 2 || kinds[0] != browser.ActClick || kinds[1] != browser.ActType {
		t.Fatalf("acts = %v, want [click type]", kinds)
	}

	reqs := f.model.requests()
	last := reqs[len(reqs)-1]
	if !last.SensitiveVision {
		t.Fatal("post-fill request does not declare sensitive vision")
	}
	for _, m := range last.Messages {
		for _, p := range m.Parts {
			if p.Type == modeldriver.PartImage {
				t.Fatal("post-fill request carries an image with no clean-DOM proof")
			}
		}
	}
}

// TestDriveSensitiveObservationResumesSanitizedVisuals wires a leak guard that
// clears the DOM text and a decodable frame, and proves the post-fill turn gets
// its view back only as a sanitizer proof: an image part with Sanitized set and
// no raw bytes, alongside the guard-cleared page text.
func TestDriveSensitiveObservationResumesSanitizedVisuals(t *testing.T) {
	f := newDriveFixture(t,
		toolCall("propose_protected_fill", map[string]any{"alias": "protected.password", "element_handle": "field-1", "semantic": "password"}),
		toolCall("done", map[string]any{"summary": "filled"}),
	)
	disclosure := &fakeDisclosure{decision: runtimeadapt.DisclosureDecision{
		Outcome: runtimeadapt.DisclosureAuthorized, AuthorizationID: "auth_test",
	}}
	f.runner.disclosure = disclosure
	f.runner.leak = protecteddata.NopGuard()
	f.sessions.frame = testPNG(t, 320, 120)
	opID := f.placeWithAliases(t, []string{"protected.password"})

	settled := f.leaseAndDrive(t, opID)
	if settled.Status != browser.RunCompleted || !settled.Sensitive {
		t.Fatalf("settled = %s sensitive=%v, want completed sensitive", settled.Status, settled.Sensitive)
	}

	reqs := f.model.requests()
	last := reqs[len(reqs)-1]
	if !last.SensitiveVision {
		t.Fatal("post-fill request does not declare sensitive vision")
	}
	var sawProof bool
	for _, m := range last.Messages {
		for _, p := range m.Parts {
			switch p.Type {
			case modeldriver.PartImage:
				if p.Sanitized == nil || len(p.Data) > 0 {
					t.Fatalf("image part is not a bare sanitizer proof (sanitized=%v, raw=%d bytes)", p.Sanitized != nil, len(p.Data))
				}
				sawProof = true
			case modeldriver.PartText:
				if !strings.Contains(p.Text, "Sign in to the portal") {
					t.Fatalf("cleared page text missing from observation: %q", p.Text)
				}
			}
		}
	}
	if !sawProof {
		t.Fatal("no sanitized image part on the clean post-fill turn")
	}
}

// TestDriveSensitiveObservationWithholdsTaintedPage wires a leak guard that
// flags the DOM text and proves the post-fill turn gets neither pixels nor page
// text — only the explanation that the view is withheld.
func TestDriveSensitiveObservationWithholdsTaintedPage(t *testing.T) {
	f := newDriveFixture(t,
		toolCall("propose_protected_fill", map[string]any{"alias": "protected.password", "element_handle": "field-1", "semantic": "password"}),
		toolCall("done", map[string]any{"summary": "filled"}),
	)
	disclosure := &fakeDisclosure{decision: runtimeadapt.DisclosureDecision{
		Outcome: runtimeadapt.DisclosureAuthorized, AuthorizationID: "auth_test",
	}}
	f.runner.disclosure = disclosure
	f.runner.leak = rejectingLeakGuard{}
	f.sessions.dom.Text = "your number is 123-45-6789"
	opID := f.placeWithAliases(t, []string{"protected.password"})

	settled := f.leaseAndDrive(t, opID)
	if settled.Status != browser.RunCompleted || !settled.Sensitive {
		t.Fatalf("settled = %s sensitive=%v, want completed sensitive", settled.Status, settled.Sensitive)
	}

	reqs := f.model.requests()
	last := reqs[len(reqs)-1]
	for _, m := range last.Messages {
		for _, p := range m.Parts {
			if p.Type == modeldriver.PartImage {
				t.Fatal("tainted page still produced an image part")
			}
			if p.Type == modeldriver.PartText && strings.Contains(p.Text, "123-45-6789") {
				t.Fatal("tainted DOM text reached the model request")
			}
		}
	}
}

// rejectingLeakGuard flags every model-request scan, standing in for a page
// that still shows the disclosed value.
type rejectingLeakGuard struct{}

func (rejectingLeakGuard) CheckDurable(context.Context, string, []byte) error { return nil }
func (rejectingLeakGuard) CheckModelRequest(context.Context, []string) error {
	return errors.New("tainted")
}
func (rejectingLeakGuard) CheckModelCompletion(context.Context, []string) error { return nil }

// testPNG encodes a blank frame large enough to hold the fixture's editable
// field masks.
func testPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// leaseAndDrive leases the placed run and drives it to rest, synchronously.
func (f *driveFixture) leaseAndDrive(t *testing.T, opID string) storage.BrowserRun {
	t.Helper()
	token := "test-lease"
	now := f.clock.now
	runs, err := f.store.LeaseBrowserRuns(context.Background(), token, now.Add(time.Minute), now, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !containsOp(runs, opID) {
		t.Fatalf("lease did not include %s", opID)
	}
	d := &driver{r: f.runner, ctx: context.Background(), token: token, op: opID}
	run, _ := f.store.GetBrowserRun(context.Background(), opID)
	d.runID, d.taskID = run.ID, run.TaskID
	if err := d.run(); err != nil {
		t.Fatalf("drive: %v", err)
	}
	settled, err := f.store.GetBrowserRun(context.Background(), opID)
	if err != nil {
		t.Fatal(err)
	}
	return settled
}

// The sweep goroutine and drive share one WaitGroup slot; drive adds one more
// for its heartbeat. Any extra Done makes Stop panic on the first real run,
// which is exactly how the bug surfaced the first time Steel was bound.
func TestSweepDriveStopBalancesWaitGroup(t *testing.T) {
	f := newDriveFixture(t, toolCall("done", map[string]any{"summary": "swept"}))
	opID := f.place(t)

	f.runner.sweep()
	// Stop abandons whatever is still in flight, so let the swept run settle on
	// its own before asking the runner to unwind.
	deadline := time.Now().Add(10 * time.Second)
	for {
		run, err := f.store.GetBrowserRun(context.Background(), opID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status == browser.RunCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("swept run = %s, want completed", run.Status)
		}
		time.Sleep(20 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := f.runner.Stop(ctx); err != nil {
		t.Fatalf("Stop after sweep: %v", err)
	}
}

func TestDriveHappyPath(t *testing.T) {
	f := newDriveFixture(t,
		toolCall("click", map[string]any{"x": 10, "y": 20}),
		toolCall("type", map[string]any{"text": "PO-1042"}),
		toolCall("done", map[string]any{"summary": "PO-1042 ships Friday"}),
	)
	opID := f.place(t)

	settled := f.leaseAndDrive(t, opID)
	if settled.Status != browser.RunCompleted || settled.ResultSummary != "PO-1042 ships Friday" {
		t.Fatalf("settled = %+v, want completed with a summary", settled)
	}
	if settled.StepsTaken != 2 {
		t.Fatalf("steps taken = %d, want 2 (click, type)", settled.StepsTaken)
	}
	if settled.WakeEmittedAt == nil || f.waker.count() != 1 {
		t.Fatalf("wake not delivered exactly once (emitted=%v wakes=%d)", settled.WakeEmittedAt, f.waker.count())
	}

	// Every step resolved applied; no raw typed text rests in the log.
	steps, err := f.store.ListBrowserRunSteps(context.Background(), opID)
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 2 {
		t.Fatalf("step rows = %d, want 2", len(steps))
	}
	for _, s := range steps {
		if s.Status != storage.BrowserStepResolved || s.Resolution != storage.BrowserStepApplied {
			t.Errorf("step %d = %s/%s, want resolved/applied", s.StepIndex, s.Status, s.Resolution)
		}
		if bytesContains(s.ActionParams, "PO-1042") {
			t.Errorf("step %d leaked raw typed text: %s", s.StepIndex, s.ActionParams)
		}
	}
}

func TestDriveIndeterminateActReconciles(t *testing.T) {
	f := newDriveFixture(t,
		toolCall("click", map[string]any{"x": 1, "y": 2}), // this act times out
		toolCall("done", map[string]any{"summary": "recovered"}),
	)
	opID := f.place(t)

	// Lease, start the session, then make the first act time out.
	token := "test-lease"
	now := f.clock.now
	if _, err := f.store.LeaseBrowserRuns(context.Background(), token, now.Add(time.Minute), now, 0, 1000); err != nil {
		t.Fatal(err)
	}
	f.sessions.failAt = 1 // first act's outcome is unknown
	d := &driver{r: f.runner, ctx: context.Background(), token: token, op: opID}
	run, _ := f.store.GetBrowserRun(context.Background(), opID)
	d.runID, d.taskID = run.ID, run.TaskID
	if err := d.run(); err != nil {
		t.Fatalf("drive: %v", err)
	}

	steps, _ := f.store.ListBrowserRunSteps(context.Background(), opID)
	// The first step is indeterminate (never re-dispatched); the run still
	// completes via the follow-up decision.
	var sawIndeterminate bool
	for _, s := range steps {
		if s.Status == storage.BrowserStepIndeterminate {
			sawIndeterminate = true
		}
	}
	if !sawIndeterminate {
		t.Errorf("expected an indeterminate step, got %+v", steps)
	}
	// Exactly one click was dispatched for the timed-out step (no re-dispatch).
	clicks := 0
	for _, k := range f.sessions.actKinds() {
		if k == browser.ActClick {
			clicks++
		}
	}
	if clicks != 1 {
		t.Errorf("click dispatched %d times, want exactly 1 (no re-dispatch)", clicks)
	}
}

func TestDriveMaxStepsAbort(t *testing.T) {
	// Every turn is a click; with MaxSteps=5 the run must abort on budget.
	calls := make([]modeldriver.Completion, 10)
	for i := range calls {
		calls[i] = toolCall("click", map[string]any{"x": i, "y": i})
	}
	f := newDriveFixture(t, calls...)
	opID := f.place(t)

	settled := f.leaseAndDrive(t, opID)
	if settled.Status != browser.RunFailed || settled.ErrorCode != browser.RunErrMaxSteps {
		t.Fatalf("settled = %s/%s, want failed/max_steps_exceeded", settled.Status, settled.ErrorCode)
	}
	if settled.StepsTaken != 5 {
		t.Fatalf("steps taken = %d, want the 5-step budget", settled.StepsTaken)
	}
}

func TestDriveCancelRequested(t *testing.T) {
	f := newDriveFixture(t, toolCall("click", map[string]any{"x": 1, "y": 1}))
	opID := f.place(t)
	if _, err := f.store.RequestBrowserRunCancel(context.Background(), opID); err != nil {
		t.Fatal(err)
	}
	settled := f.leaseAndDrive(t, opID)
	if settled.Status != browser.RunCanceled {
		t.Fatalf("settled = %s, want canceled", settled.Status)
	}
}

func containsOp(runs []storage.BrowserRun, opID string) bool {
	for _, r := range runs {
		if r.OperationID == opID {
			return true
		}
	}
	return false
}

// seedRunnableTask inserts org/actor/agent/agent_revision/mandate/task through a
// raw pool (the store's seed helpers are package-private) and returns the task
// id. capability_config pins the browser reasoner to the test model.
func seedRunnableTask(t *testing.T, store *storage.Store, dsn string, modes ...string) string {
	t.Helper()
	mode := "test"
	if len(modes) > 0 {
		mode = modes[0]
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	orgID := ids.New("org")
	actorID := ids.New("act")
	agentID := ids.New("agt")
	agentRevID := ids.New("agr")
	mandateID := ids.New("mnd")
	taskID := mandateID
	// Every test's runner leases any open loop operation in the shared
	// database, from any org. An operation a test leaves running would be
	// adopted by the next test's runner a lease later and driven with that
	// test's scripted model, spending answers its own run needed. Cleanups
	// run last first, so this runs after the test's runner has stopped.
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `update operations
			set status = 'canceled', lease_token = '', lease_expires_at = null, finished_at = coalesce(finished_at, now())
			where org_id = $1 and status not in ('completed', 'failed', 'canceled', 'indeterminate')`, orgID); err != nil {
			t.Errorf("close the test's open operations: %v", err)
		}
	})
	config, _ := json.Marshal(map[string]map[string]string{"browser": {"model": "test/m"}})

	// The org has required columns beyond this test's concern; use the store's
	// own constructor for it, then seed the rest raw.
	if err := store.CreateOrganization(ctx, orgID, "Drive Org", "2026-08-12", []byte(`{}`)); err != nil {
		t.Fatalf("seed org: %v", err)
	}

	stmts := []struct {
		sql  string
		args []any
	}{
		{`insert into actors (id, org_id, mode, type, display_name) values ($1,$2,$3,'machine','T')`, []any{actorID, orgID, mode}},
		{`insert into agents (id, org_id, mode, name, model, capabilities, capability_config) values ($1,$2,$3,'A','test/m','{browser}',$4)`, []any{agentID, orgID, mode, config}},
		{`insert into agent_revisions (id, agent_id, revision, name, model, capabilities, capability_config) values ($1,$2,1,'A','test/m','{browser}',$3)`, []any{agentRevID, agentID, config}},
		{`insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, authority_version, created_by) values ($1,$2,$3,$4,$5,'do a thing','working',1,$6)`, []any{mandateID, orgID, mode, agentID, agentRevID, actorID}},
		{`insert into mandate_authority_versions (mandate_id, version, org_id, mode, authority, signed_document, created_by) values ($1,1,$2,$3,'{}','{}',$4)`, []any{mandateID, orgID, mode, actorID}},
		{`insert into tasks (task_id, mandate_id, org_id, mode, run, runtime_status) values ($1,$2,$3,$4,1,'running')`, []any{taskID, mandateID, orgID, mode}},
	}
	for _, s := range stmts {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, s.sql)
		}
	}
	return taskID
}
