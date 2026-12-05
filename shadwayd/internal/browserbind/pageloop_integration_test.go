package browserbind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
	"github.com/shadwayhq/shadway-runtime/providers/browser"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/dbtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore/memstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/runtimeadapt"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signals"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// fakePages is an in-memory browser.Pages. It serves a fixed set of elements
// as the page, records every act with the digest it carried, and answers acts
// from a queue so a test can script refusals, rematch candidates, and dialogs.
type fakePages struct {
	mu       sync.Mutex
	url      string
	elements map[string]browser.ElementInfo
	// static keeps the tree hash fixed across acts, for the no-progress test.
	static bool
	seq    int
	dialog *browser.Dialog
	// dialogOn opens a confirm dialog with this message when the ref is
	// clicked, tagged with the click's act id as browserd tags it.
	dialogOn map[string]string

	acts       []browser.RefAct
	snapshots  []string
	results    []browser.ActResult
	attaches   int
	detaches   int
	fills      []browser.Target
	fillLens   []int
	specs      []browser.ObserveSpec
	keepalives int
	// attachGate, when set, holds Attach until it is closed.
	attachGate chan struct{}
	attaching  chan struct{}
	// readFails fails that many ReadText calls first; observesAtRead is the
	// observation count at each read.
	readFails      int
	observesAtRead []int
}

func newFakePages(elements ...browser.ElementInfo) *fakePages {
	f := &fakePages{url: "https://portal.example.com/", elements: make(map[string]browser.ElementInfo, len(elements))}
	for _, el := range elements {
		el.Available = true
		if el.FrameOrigin == "" {
			el.FrameOrigin = "https://portal.example.com"
		}
		f.elements[el.Ref] = el
	}
	return f
}

func (f *fakePages) Attach(context.Context, browser.Lease) error {
	if f.attachGate != nil {
		f.attaching <- struct{}{}
		<-f.attachGate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attaches++
	return nil
}

func (f *fakePages) Detach(context.Context, browser.Lease) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.detaches++
	return nil
}

func (f *fakePages) Observe(_ context.Context, _ browser.Lease, spec browser.ObserveSpec) (browser.Observation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.specs = append(f.specs, spec)
	return f.observationLocked(), nil
}

func (f *fakePages) observationLocked() browser.Observation {
	f.seq++
	obs := browser.Observation{
		SnapshotID: fmt.Sprintf("s%d", f.seq), URL: f.url,
		Tabs:    []browser.Tab{{ID: "t1", URL: f.url, Active: true}},
		Settled: true,
	}
	if f.dialog != nil {
		d := *f.dialog
		obs.SnapshotID, obs.Dialog = "", &d
		return obs
	}
	refs := make([]string, 0, len(f.elements))
	for ref := range f.elements {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	var tree strings.Builder
	for _, ref := range refs {
		el := f.elements[ref]
		fmt.Fprintf(&tree, "- %s %q [ref=%s]\n", el.Role, el.Name, ref)
	}
	obs.Tree = tree.String()
	obs.TreeHash = "static"
	if !f.static {
		obs.TreeHash = fmt.Sprintf("h%d", f.seq)
	}
	return obs
}

func (f *fakePages) Describe(_ context.Context, _ browser.Lease, _, ref string) (browser.ElementInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	el, ok := f.elements[ref]
	if !ok {
		return browser.ElementInfo{}, errors.New("fake: no such ref")
	}
	return el, nil
}

func (f *fakePages) Perform(_ context.Context, _ browser.Lease, snapshotID string, act browser.RefAct, _ bool) (browser.ActResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acts = append(f.acts, act)
	f.snapshots = append(f.snapshots, snapshotID)
	if snapshotID == "" && act.Ref != "" {
		// Like browserd: no live snapshot, so nothing is dispatched and the
		// element matching the digest comes back as a candidate.
		for _, el := range f.elements {
			if el.Role == act.Expect.Role && el.Name == act.Expect.Name && el.FrameOrigin == act.Expect.FrameOrigin {
				obs := f.observationLocked()
				return browser.ActResult{
					Outcome: browser.OutcomeNotApplied, Code: browser.RefusedTargetChanged,
					Candidate: &browser.Candidate{SnapshotID: obs.SnapshotID, Element: el}, Observation: &obs,
				}, nil
			}
		}
		obs := f.observationLocked()
		return browser.ActResult{Outcome: browser.OutcomeNotApplied, Code: browser.RefusedTargetChanged, Observation: &obs}, nil
	}
	if act.Kind == browser.RefDialog {
		f.dialog = nil
	}
	if msg, ok := f.dialogOn[act.Ref]; ok && act.Kind == browser.RefClick {
		f.dialog = &browser.Dialog{Type: "confirm", Message: msg, TabID: "t1", ActID: act.ActID}
	}
	var res browser.ActResult
	if len(f.results) > 0 && act.Ref != "" {
		res, f.results = f.results[0], f.results[1:]
	} else {
		res = browser.ActResult{Outcome: browser.OutcomeApplied}
	}
	if res.Observation == nil {
		obs := f.observationLocked()
		res.Observation = &obs
	}
	return res, nil
}

func (f *fakePages) Frame(context.Context, browser.Lease) (browser.Frame, error) {
	return browser.Frame{JPEG: []byte{0xff, 0xd8, 0xff}, Width: 1280, Height: 800}, nil
}

func (f *fakePages) KeepAlive(context.Context, browser.Lease) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keepalives++
	return nil
}

func (f *fakePages) ReadText(context.Context, browser.Lease, string, string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.observesAtRead = append(f.observesAtRead, len(f.specs))
	if f.readFails > 0 {
		f.readFails--
		return "", errors.New("fake: the page connection closed")
	}
	return "Order total: $40.00", nil
}

func (f *fakePages) FillProtected(_ context.Context, _ browser.Lease, target browser.Target, value protecteddata.Plaintext) (browser.ActResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fills = append(f.fills, target)
	f.fillLens = append(f.fillLens, value.Len())
	obs := f.observationLocked()
	return browser.ActResult{Outcome: browser.OutcomeApplied, Observation: &obs}, nil
}

// pageActs returns the recorded acts after the runtime's start-page navigation.
func (f *fakePages) pageActs() []browser.RefAct {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]browser.RefAct, 0, len(f.acts))
	for i, a := range f.acts {
		if i == 0 && a.Kind == browser.RefNavigate {
			continue
		}
		out = append(out, a)
	}
	return out
}

func (f *fakePages) queue(results ...browser.ActResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results = append(f.results, results...)
}

type pageFixture struct {
	*opDriveFixture
	pages  *fakePages
	model  *scriptedDriver
	driver *OpDriver
}

// pageDeps are optional collaborators a page test wires into the OpDriver.
type pageDeps struct {
	guard          *operation.Guard
	disclosure     ProtectedDisclosure
	leak           protecteddata.Guard
	sessionMinutes int
	frames         objectstore.Store
}

// newPageFixture wires the OpDriver with a page driver, so runs take the
// element-ref loop.
func newPageFixture(t *testing.T, pages *fakePages, guard *operation.Guard, calls ...modeldriver.Completion) *pageFixture {
	t.Helper()
	return newPageFixtureWith(t, pages, pageDeps{guard: guard}, calls...)
}

func newPageFixtureWith(t *testing.T, pages *fakePages, deps pageDeps, calls ...modeldriver.Completion) *pageFixture {
	t.Helper()
	guard := deps.guard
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
	b, err := New(Deps{Store: store, Clock: clock, Config: Config{SteelAPIKey: "unused", DefaultModel: "test/m", MaxSteps: 10, MaxMinutes: 15}})
	if err != nil {
		t.Fatal(err)
	}
	sessions := &fakeSessions{currentURL: "https://portal.example.com"}
	opDriver := b.NewOpDriver(OpDriverDeps{
		Sessions: sessions, Pages: pages, Reasoner: b.NewReasoner(reg), Disclosure: deps.disclosure, Leak: deps.leak,
		SessionMinutes: deps.sessionMinutes, Frames: deps.frames,
	})
	runner, err := operation.NewRunner(operation.Deps{
		Store: store, Drivers: []operation.LoopDriver{opDriver}, Signals: router, EffectGuard: guard,
		Clock: clock, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, operation.Config{Concurrency: 2, SweepInterval: 25 * time.Millisecond, LeaseTTL: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	return &pageFixture{
		opDriveFixture: &opDriveFixture{store: store, runner: runner, sessions: sessions, waker: waker, taskID: taskID},
		pages:          pages,
		model:          model,
		driver:         opDriver,
	}
}

// placeStepsMinutes places a run with a step and time budget.
func (f *pageFixture) placeStepsMinutes(t *testing.T, maxSteps, maxMinutes int) (execKey, opID string) {
	t.Helper()
	execKey = "exec:" + f.taskID + ":0:0"
	adapter := &runStore{store: f.store, defaultModel: "test/m"}
	out, _, err := adapter.ClaimRun(context.Background(), browser.RunRecord{
		OperationID: execKey, TaskID: f.taskID, Status: browser.RunQueued,
		Objective: "buy the item", StartURL: "https://portal.example.com",
		MaxSteps: maxSteps, MaxMinutes: maxMinutes, ViewportWidth: 1280, ViewportHeight: 800,
	})
	if err != nil {
		t.Fatal(err)
	}
	return execKey, out.RootOperationID
}

// placeSteps places a run with a step budget.
func (f *pageFixture) placeSteps(t *testing.T, maxSteps int, aliases ...string) (execKey, opID string) {
	t.Helper()
	execKey = "exec:" + f.taskID + ":0:0"
	adapter := &runStore{store: f.store, defaultModel: "test/m"}
	out, _, err := adapter.ClaimRun(context.Background(), browser.RunRecord{
		OperationID: execKey, TaskID: f.taskID, Status: browser.RunQueued,
		Objective: "buy the item", StartURL: "https://portal.example.com",
		MaxSteps: maxSteps, MaxMinutes: 15, ViewportWidth: 1280, ViewportHeight: 800,
		ProtectedAliases: aliases,
	})
	if err != nil {
		t.Fatal(err)
	}
	return execKey, out.RootOperationID
}

var (
	placeOrder = browser.ElementInfo{Ref: "e5", Role: "button", Name: "Place order", InForm: true, SubmitsForm: true, FormMethod: "post", Visible: true}
	searchBox  = browser.ElementInfo{Ref: "e2", Role: "textbox", Name: "Search", Editable: true, Visible: true}
	nextLink   = browser.ElementInfo{Ref: "e3", Role: "button", Name: "Next", Visible: true}
)

func click(ref, role, name string) modeldriver.Completion {
	return toolCall(toolClick, map[string]any{"ref": ref, "role": role, "name": name})
}

func TestPageLoopHappyPath(t *testing.T) {
	pages := newFakePages(searchBox, nextLink)
	f := newPageFixture(t, pages, nil,
		toolCall(toolType, map[string]any{"ref": "e2", "role": "textbox", "name": "Search", "text": "PO-1042"}),
		click("e3", "button", "Next"),
		toolCall("done", map[string]any{"summary": "PO-1042 ships Friday"}),
	)
	execKey, opID := f.placeSteps(t, 10)
	op := f.awaitTerminal(t, opID)
	if op.Status != storage.OpCompleted || op.EffectsClaimed != 2 {
		effs, _ := f.store.ListRecentOperationEffects(context.Background(), opID, 20)
		for _, e := range effs {
			t.Logf("effect %d %s %s %s %s", e.EffectIndex, e.Kind, e.Status, e.Resolution, e.Params)
		}
		t.Fatalf("operation = %s with %d effects (%s), want completed with 2", op.Status, op.EffectsClaimed, op.ProgressSummary)
	}
	acts := pages.pageActs()
	if len(acts) != 2 {
		t.Fatalf("acts = %+v, want type then click", acts)
	}
	if acts[0].Kind != browser.RefType || acts[0].Ref != "e2" || acts[0].Expect.Name != "Search" || acts[0].Text != "PO-1042" {
		t.Fatalf("type act = %+v", acts[0])
	}
	if acts[1].Kind != browser.RefClick || acts[1].Expect != (browser.ElementDigest{Role: "button", Name: "Next", FrameOrigin: "https://portal.example.com"}) {
		t.Fatalf("click act = %+v, want the described element's digest", acts[1])
	}
	if acts[1].ActID == "" {
		t.Fatal("act carries no act id")
	}
	pages.mu.Lock()
	first := pages.acts[0]
	pages.mu.Unlock()
	if first.Kind != browser.RefNavigate || first.URL != "https://portal.example.com" {
		t.Fatalf("first act = %+v, want the start page", first)
	}
	// The public run view is mirrored just after the operation settles.
	var run storage.BrowserRun
	var err error
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if run, err = f.store.GetBrowserRun(context.Background(), execKey); err == nil && run.ResultSummary != "" {
			break
		}
	}
	if err != nil || run.ResultSummary != "PO-1042 ships Friday" {
		t.Fatalf("run = %+v, %v", run, err)
	}
}

// TestPageLoopRecordsNamedSteps proves a visit reads as the steps the model
// named: acts described alike share a step, an act with no words joins the
// step before it, and a finished run leaves every step done and the run
// marked as masked (the element-ref driver hides private values).
func TestPageLoopRecordsNamedSteps(t *testing.T) {
	pages := newFakePages(searchBox, nextLink)
	f := newPageFixture(t, pages, nil,
		toolCall(toolType, map[string]any{"ref": "e2", "role": "textbox", "name": "Search", "text": "PO-1042", "step": "Looking up PO-1042."}),
		click("e3", "button", "Next"),
		toolCall(toolClick, map[string]any{"ref": "e3", "role": "button", "name": "Next", "step": "Checking the delivery date"}),
		toolCall("done", map[string]any{"summary": "PO-1042 ships Friday"}),
	)
	execKey, opID := f.placeSteps(t, 10)
	if op := f.awaitTerminal(t, opID); op.Status != storage.OpCompleted {
		t.Fatalf("operation = %s/%s, want completed", op.Status, op.ErrorCode)
	}
	run, err := f.store.GetBrowserRun(context.Background(), execKey)
	if err != nil {
		t.Fatal(err)
	}
	var steps []storage.BrowserVisitStep
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if steps, err = f.store.ListBrowserVisitSteps(context.Background(), run.ID); err == nil && len(steps) == 2 && steps[1].State == storage.VisitStepDone {
			break
		}
	}
	if len(steps) != 2 {
		t.Fatalf("steps = %+v, want 2", steps)
	}
	if steps[0].Text != "Looking up PO-1042" || steps[0].Acts != 2 || steps[0].State != storage.VisitStepDone {
		t.Fatalf("first step = %+v, want the typed and unnamed acts together, done", steps[0])
	}
	if steps[1].Text != "Checking the delivery date" || steps[1].Acts != 1 || steps[1].State != storage.VisitStepDone {
		t.Fatalf("second step = %+v", steps[1])
	}
	if run, _ = f.store.GetBrowserRun(context.Background(), execKey); !run.Masked || run.SessionCount != 1 {
		t.Fatalf("run masked=%v sessions=%d, want masked with one session", run.Masked, run.SessionCount)
	}
}

// TestPageLoopReadsNotesBeforeEachStep proves a note a person sends while
// watching reaches the model with every step from then on, outside the page's
// untrusted text, and is marked read once a step carried it.
func TestPageLoopReadsNotesBeforeEachStep(t *testing.T) {
	pages := newFakePages(searchBox, nextLink)
	f := newPageFixture(t, pages, nil,
		click("e3", "button", "Next"),
		toolCall("done", map[string]any{"summary": "done"}),
	)
	execKey, opID := f.placeSteps(t, 10)
	ctx := context.Background()
	run, err := f.store.GetBrowserRun(ctx, execKey)
	if err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, os.Getenv(dbtest.EnvDatabaseURL))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var actorID string
	if err := pool.QueryRow(ctx, `select created_by from mandates where id = $1`, f.taskID).Scan(&actorID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.AddBrowserRunNote(ctx, run, actorID, "Use Jun as his preferred name"); err != nil {
		t.Fatal(err)
	}

	if op := f.awaitTerminal(t, opID); op.Status != storage.OpCompleted {
		t.Fatalf("operation = %s/%s, want completed", op.Status, op.ErrorCode)
	}
	reqs := f.model.requests()
	if len(reqs) != 2 {
		t.Fatalf("model turns = %d, want 2", len(reqs))
	}
	for i, req := range reqs {
		text := requestText(req)
		note := strings.Index(text, "- Use Jun as his preferred name")
		page := strings.Index(text, "<page_snapshot>")
		if note < 0 || page < 0 || note > page {
			t.Fatalf("turn %d does not carry the note ahead of the page:\n%s", i+1, text)
		}
	}
	notes, err := f.store.ListBrowserRunNotes(ctx, run.ID)
	if err != nil || len(notes) != 1 || notes[0].DeliveredAt == nil {
		t.Fatalf("notes = %+v, %v, want the one note marked read", notes, err)
	}
}

// requestText joins every text part a model request carried.
func requestText(req modeldriver.Request) string {
	var b strings.Builder
	for _, m := range req.Messages {
		b.WriteString(m.Content)
		for _, p := range m.Parts {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// TestPageLoopKeepsAFrameAfterEachChange proves every act that changed the
// page stores a picture of it, filed under the step it landed on and dated
// for retention, and that the bucket holds exactly the pictures the rows name.
func TestPageLoopKeepsAFrameAfterEachChange(t *testing.T) {
	pages := newFakePages(searchBox, nextLink)
	bucket := memstore.New()
	f := newPageFixtureWith(t, pages, pageDeps{frames: bucket},
		toolCall(toolType, map[string]any{"ref": "e2", "role": "textbox", "name": "Search", "text": "PO-1042", "step": "Looking up PO-1042."}),
		click("e3", "button", "Next"),
		toolCall(toolClick, map[string]any{"ref": "e3", "role": "button", "name": "Next", "step": "Checking the delivery date"}),
		toolCall("done", map[string]any{"summary": "PO-1042 ships Friday"}),
	)
	execKey, opID := f.placeSteps(t, 10)
	if op := f.awaitTerminal(t, opID); op.Status != storage.OpCompleted {
		t.Fatalf("operation = %s/%s, want completed", op.Status, op.ErrorCode)
	}
	run, err := f.store.GetBrowserRun(context.Background(), execKey)
	if err != nil {
		t.Fatal(err)
	}
	frames, err := f.store.ListBrowserFrames(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 3 {
		t.Fatalf("frames = %d, want one per act", len(frames))
	}
	for i, want := range []int{1, 1, 2} {
		fr := frames[i]
		if fr.Seq != i+1 || fr.StepSeq != want {
			t.Fatalf("frame %d = seq %d step %d, want seq %d step %d", i, fr.Seq, fr.StepSeq, i+1, want)
		}
		if !strings.HasPrefix(fr.ObjectKey, "frames/"+run.OrgID+"/"+run.Mode+"/"+run.ID+"/") {
			t.Fatalf("frame key %q is not under the run", fr.ObjectKey)
		}
		if n, err := bucket.Stat(context.Background(), fr.ObjectKey); err != nil || n != 3 {
			t.Fatalf("stored image for %s = %d bytes, %v", fr.ObjectKey, n, err)
		}
		if days := time.Until(fr.RetainUntil).Hours() / 24; days < 89 || days > 91 {
			t.Fatalf("frame kept %.1f days, want 90", days)
		}
	}
}

// TestFrameKeeperDeletesFramesPastRetention proves retention removes a
// frame's image and row together once its date passes, and nothing before.
func TestFrameKeeperDeletesFramesPastRetention(t *testing.T) {
	pages := newFakePages(searchBox, nextLink)
	bucket := memstore.New()
	f := newPageFixtureWith(t, pages, pageDeps{frames: bucket},
		click("e3", "button", "Next"),
		toolCall("done", map[string]any{"summary": "Looked."}),
	)
	execKey, opID := f.placeSteps(t, 10)
	f.awaitTerminal(t, opID)
	run, err := f.store.GetBrowserRun(context.Background(), execKey)
	if err != nil {
		t.Fatal(err)
	}
	frames, err := f.store.ListBrowserFrames(context.Background(), run.ID)
	if err != nil || len(frames) != 1 {
		t.Fatalf("frames = %v, %v; want one", frames, err)
	}
	key := frames[0].ObjectKey

	early := NewFrameKeeper(f.store, bucket, testClock{now: time.Now().UTC().Add(89 * 24 * time.Hour)}, nil)
	early.Pass(context.Background())
	if n, _ := f.store.CountBrowserFrames(context.Background(), run.ID); n != 1 {
		t.Fatalf("frames after an early pass = %d, want 1", n)
	}
	late := NewFrameKeeper(f.store, bucket, testClock{now: time.Now().UTC().Add(91 * 24 * time.Hour)}, nil)
	late.Pass(context.Background())
	if n, _ := f.store.CountBrowserFrames(context.Background(), run.ID); n != 0 {
		t.Fatalf("frames after retention = %d, want 0", n)
	}
	if _, err := bucket.Stat(context.Background(), key); !errors.Is(err, objectstore.ErrNotFound) {
		t.Fatalf("image after retention: %v, want not found", err)
	}
}

// TestPageLoopKeepsNoFrameOfAnUnchangedPage proves an act that left the page
// as it was stores no second picture of it.
func TestPageLoopKeepsNoFrameOfAnUnchangedPage(t *testing.T) {
	pages := newFakePages(searchBox, nextLink)
	pages.static = true
	f := newPageFixtureWith(t, pages, pageDeps{frames: memstore.New()},
		click("e3", "button", "Next"),
		click("e3", "button", "Next"),
		toolCall("done", map[string]any{"summary": "Looked."}),
	)
	execKey, opID := f.placeSteps(t, 10)
	f.awaitTerminal(t, opID)
	run, err := f.store.GetBrowserRun(context.Background(), execKey)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := f.store.CountBrowserFrames(context.Background(), run.ID); err != nil || n != 1 {
		t.Fatalf("frames = %d, %v; want the first picture only", n, err)
	}
}

// TestPageLoopRollsOverBeforeTheVendorLimit proves a run allowed longer than
// one vendor session moves to a fresh session seeded with the old one's
// cookies, back on the same page, and lets the old session go. The fixture's
// clock stands still, so with one-minute sessions every turn is due.
func TestPageLoopRollsOverBeforeTheVendorLimit(t *testing.T) {
	pages := newFakePages(searchBox, nextLink)
	f := newPageFixtureWith(t, pages, pageDeps{sessionMinutes: 1},
		click("e3", "button", "Next"),
		toolCall("done", map[string]any{"summary": "found it"}),
	)
	execKey, opID := f.placeStepsMinutes(t, 10, 30)
	if op := f.awaitTerminal(t, opID); op.Status != storage.OpCompleted {
		t.Fatalf("operation = %s/%s, want completed", op.Status, op.ErrorCode)
	}
	f.sessions.mu.Lock()
	starts := append([]browser.StartSpec(nil), f.sessions.starts...)
	released := append([]string(nil), f.sessions.releasedIDs...)
	f.sessions.mu.Unlock()
	if len(starts) < 2 {
		t.Fatalf("starts = %d, want a rollover", len(starts))
	}
	for i, s := range starts {
		if s.TimeoutMinutes != 1 || !s.Fullscreen {
			t.Fatalf("session %d = %+v, want the vendor limit 1, fullscreen", i, s)
		}
	}
	if len(starts[0].Context) != 0 {
		t.Fatalf("first session seeded with %s", starts[0].Context)
	}
	if want := `{"from":"` + starts[0].SessionID + `"}`; string(starts[1].Context) != want {
		t.Fatalf("second session context = %s, want %s", starts[1].Context, want)
	}
	if len(released) == 0 || released[0] != starts[0].SessionID {
		t.Fatalf("released = %v, want the first session let go first", released)
	}
	pages.mu.Lock()
	var navigations int
	for _, a := range pages.acts {
		if a.Kind == browser.RefNavigate && strings.HasPrefix(a.URL, "https://portal.example.com") {
			navigations++
		}
	}
	pages.mu.Unlock()
	if navigations < 2 {
		t.Fatalf("navigations to the page = %d, want the new session back on it", navigations)
	}
	run, err := f.store.GetBrowserRun(context.Background(), execKey)
	if err != nil || run.SessionCount < 2 {
		t.Fatalf("run session count = %d, %v; want the viewer told of the new session", run.SessionCount, err)
	}
}

// TestPageLoopCaptureGoesWithTheResult proves page text the model captures
// reaches the job as the page's own words, under the model's report, rather
// than retyped by the model.
func TestPageLoopCaptureGoesWithTheResult(t *testing.T) {
	pages := newFakePages(searchBox)
	f := newPageFixture(t, pages, nil,
		toolCall(toolCapture, map[string]any{"ref": "e2", "label": "Order summary"}),
		toolCall("done", map[string]any{"summary": "Captured the order summary."}),
	)
	execKey, opID := f.placeSteps(t, 10)
	if op := f.awaitTerminal(t, opID); op.Status != storage.OpCompleted {
		t.Fatalf("operation = %s/%s, want completed", op.Status, op.ErrorCode)
	}
	var run storage.BrowserRun
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if run, _ = f.store.GetBrowserRun(context.Background(), execKey); run.ResultSummary != "" {
			break
		}
	}
	for _, want := range []string{"Captured the order summary.", "## Order summary", "Order total: $40.00"} {
		if !strings.Contains(run.ResultSummary, want) {
			t.Fatalf("result does not carry %q:\n%s", want, run.ResultSummary)
		}
	}
	f.model.mu.Lock()
	second := f.model.reqs[1]
	f.model.mu.Unlock()
	if text := second.Messages[0].Parts[0].Text; !strings.Contains(text, `Saved 19 characters as "Order summary"`) {
		t.Fatalf("the model was not told the text was saved:\n%s", text)
	}
	// The run only read, so it settles as an observation proven by its capture,
	// not by the browsing model's report.
	caps, err := f.store.ListBrowserCaptures(context.Background(), run.ID)
	if err != nil || len(caps) != 1 {
		t.Fatalf("captures = %v (%v), want one", caps, err)
	}
	op, err := f.store.GetOperation(context.Background(), opID)
	if err != nil {
		t.Fatal(err)
	}
	var outcome struct {
		Observed bool `json:"observed"`
	}
	_ = json.Unmarshal(op.Outcome, &outcome)
	if !slices.Equal(op.EvidenceRefs, []string{caps[0].ID}) || !outcome.Observed {
		t.Fatalf("evidence %v, outcome %s; want the capture %s and an observed outcome", op.EvidenceRefs, op.Outcome, caps[0].ID)
	}
}

// TestPageLoopFailedCaptureLooksAgain proves a capture that could not be read
// does not leave the run on the snapshot it was read from. Prod: browserd lost
// the session mid-run and 26 captures failed against the stale snapshot,
// because nothing looked at the page again, which is what reattaches.
func TestPageLoopFailedCaptureLooksAgain(t *testing.T) {
	pages := newFakePages(searchBox)
	pages.readFails = 1
	f := newPageFixture(t, pages, nil,
		toolCall(toolCapture, map[string]any{"ref": "e2", "label": "Order summary"}),
		toolCall(toolCapture, map[string]any{"ref": "e2", "label": "Order summary"}),
		toolCall("done", map[string]any{"summary": "Captured the order summary."}),
	)
	_, opID := f.placeSteps(t, 10)
	if op := f.awaitTerminal(t, opID); op.Status != storage.OpCompleted {
		t.Fatalf("operation = %s/%s, want completed", op.Status, op.ErrorCode)
	}
	pages.mu.Lock()
	defer pages.mu.Unlock()
	// The second capture reads from a fresh observation: one was made after
	// the failed read and before the next.
	if at := pages.observesAtRead; len(at) < 2 || at[1] <= at[0] {
		t.Fatalf("observations at each read = %v, want a fresh one after the failed read", at)
	}
}

// TestPageLoopRepeatedCapturesEndTheRun proves a capture of text already saved
// is not saved again, and that repeats in a row complete the run with what
// was saved. Prod: the same title line was saved 14 times and done never came.
func TestPageLoopRepeatedCapturesEndTheRun(t *testing.T) {
	pages := newFakePages(searchBox)
	capture := toolCall(toolCapture, map[string]any{"ref": "e2", "label": "Order summary"})
	f := newPageFixture(t, pages, nil, capture, capture, capture, capture, capture)
	execKey, opID := f.placeSteps(t, 10)
	if op := f.awaitTerminal(t, opID); op.Status != storage.OpCompleted {
		t.Fatalf("operation = %s/%s, want completed", op.Status, op.ErrorCode)
	}
	run, _ := f.store.GetBrowserRun(context.Background(), execKey)
	caps, err := f.store.ListBrowserCaptures(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(caps) != 1 {
		t.Fatalf("captures = %d, want the text saved once", len(caps))
	}
	f.model.mu.Lock()
	calls := len(f.model.reqs)
	second := f.model.reqs[2].Messages[0].Parts[0].Text
	f.model.mu.Unlock()
	if calls != 4 {
		t.Fatalf("model turns = %d, want 4: one save, then three repeats end it", calls)
	}
	if !strings.Contains(second, "You already saved this exact text") {
		t.Fatalf("the model was not told the text was already saved:\n%s", second)
	}
}

// TestPageLoopNextStepTakesOverTheHeldBrowser proves the job's next browser
// step continues in the browser the last one left open: no new session is
// started, and the held one is not released.
func TestPageLoopNextStepTakesOverTheHeldBrowser(t *testing.T) {
	pages := newFakePages(searchBox, nextLink)
	f := newPageFixture(t, pages, nil,
		toolCall("done", map[string]any{"summary": "found the page"}),
		toolCall("done", map[string]any{"summary": "read the next thing"}),
	)
	firstKey, firstOp := f.placeSteps(t, 10)
	if op := f.awaitTerminal(t, firstOp); op.Status != storage.OpCompleted {
		t.Fatalf("first = %s/%s", op.Status, op.ErrorCode)
	}
	first, _ := f.store.GetBrowserRun(context.Background(), firstKey)
	if first.HeldUntil == nil || first.ProviderSessionID == "" {
		t.Fatalf("first run held=%v session=%q, want its browser held open", first.HeldUntil, first.ProviderSessionID)
	}
	held := first.ProviderSessionID

	secondKey := "exec:" + f.taskID + ":1:0"
	adapter := &runStore{store: f.store, defaultModel: "test/m"}
	out, _, err := adapter.ClaimRun(context.Background(), browser.RunRecord{
		OperationID: secondKey, TaskID: f.taskID, Status: browser.RunQueued,
		Objective: "read the next thing", MaxSteps: 10, MaxMinutes: 15, ViewportWidth: 1280, ViewportHeight: 800,
	})
	if err != nil {
		t.Fatal(err)
	}
	if op := f.awaitTerminal(t, out.RootOperationID); op.Status != storage.OpCompleted {
		t.Fatalf("second = %s/%s", op.Status, op.ErrorCode)
	}
	second, _ := f.store.GetBrowserRun(context.Background(), secondKey)
	first, _ = f.store.GetBrowserRun(context.Background(), firstKey)
	if second.ProviderSessionID != held || first.ProviderSessionID != "" || first.HeldUntil != nil {
		t.Fatalf("second session %q (want %q), first now %q held %v; want the session handed over",
			second.ProviderSessionID, held, first.ProviderSessionID, first.HeldUntil)
	}
	f.sessions.mu.Lock()
	starts, released := len(f.sessions.starts), append([]string(nil), f.sessions.releasedIDs...)
	f.sessions.mu.Unlock()
	if starts != 1 {
		t.Fatalf("sessions started = %d, want 1: the second step must not open its own", starts)
	}
	for _, id := range released {
		if id == held {
			t.Fatalf("the held session was released: %v", released)
		}
	}
}

// TestPageLoopFollowUpJobTakesOverTheHeldBrowser proves a follow-up question
// in the same chat, which starts a new job, continues in the browser the last
// job left open. Prod: the follow-up opened a fresh browser on the front page
// while the held one idled.
func TestPageLoopFollowUpJobTakesOverTheHeldBrowser(t *testing.T) {
	pages := newFakePages(searchBox, nextLink)
	f := newPageFixture(t, pages, nil,
		toolCall("done", map[string]any{"summary": "found the top post"}),
		toolCall("done", map[string]any{"summary": "read its comments"}),
	)
	followUp := seedFollowUpJob(t, f.taskID)
	firstKey, firstOp := f.placeSteps(t, 10)
	if op := f.awaitTerminal(t, firstOp); op.Status != storage.OpCompleted {
		t.Fatalf("first = %s/%s", op.Status, op.ErrorCode)
	}
	first, _ := f.store.GetBrowserRun(context.Background(), firstKey)
	held := first.ProviderSessionID
	if first.HeldUntil == nil || held == "" {
		t.Fatalf("first run held=%v session=%q, want its browser held open", first.HeldUntil, held)
	}

	secondKey := "exec:" + followUp + ":0:0"
	adapter := &runStore{store: f.store, defaultModel: "test/m"}
	out, _, err := adapter.ClaimRun(context.Background(), browser.RunRecord{
		OperationID: secondKey, TaskID: followUp, Status: browser.RunQueued,
		Objective: "read its comments", MaxSteps: 10, MaxMinutes: 15, ViewportWidth: 1280, ViewportHeight: 800,
	})
	if err != nil {
		t.Fatal(err)
	}
	if op := f.awaitTerminal(t, out.RootOperationID); op.Status != storage.OpCompleted {
		t.Fatalf("second = %s/%s", op.Status, op.ErrorCode)
	}
	second, _ := f.store.GetBrowserRun(context.Background(), secondKey)
	if second.ProviderSessionID != held {
		t.Fatalf("follow-up session %q, want the held %q", second.ProviderSessionID, held)
	}
	f.sessions.mu.Lock()
	starts := len(f.sessions.starts)
	f.sessions.mu.Unlock()
	if starts != 1 {
		t.Fatalf("sessions started = %d, want 1: the follow-up must not open its own", starts)
	}
}

// seedFollowUpJob adds a second job to the chat thread taskID's job belongs
// to, as a follow-up question does, and returns its task id.
func seedFollowUpJob(t *testing.T, taskID string) string {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, os.Getenv(dbtest.EnvDatabaseURL))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	thread := ids.New("thr")
	next := ids.New("mnd")
	stmts := []struct {
		sql  string
		args []any
	}{
		{`update mandates set metadata = jsonb_build_object('thread_id', $2::text) where id = $1`, []any{taskID, thread}},
		{`insert into mandates (id, org_id, mode, agent_id, agent_revision_id, objective, status, authority_version, created_by, metadata)
			select $2, org_id, mode, agent_id, agent_revision_id, 'a follow-up', 'working', 1, created_by, jsonb_build_object('thread_id', $3::text)
			from mandates where id = $1`, []any{taskID, next, thread}},
		{`insert into mandate_authority_versions (mandate_id, version, org_id, mode, authority, signed_document, created_by)
			select $2, 1, org_id, mode, authority, signed_document, created_by from mandate_authority_versions where mandate_id = $1`, []any{taskID, next}},
		{`insert into tasks (task_id, mandate_id, org_id, mode, run, runtime_status)
			select $2, $2, org_id, mode, 1, 'running' from tasks where task_id = $1`, []any{taskID, next}},
	}
	for _, s := range stmts {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			t.Fatalf("seed follow-up: %v\n%s", err, s.sql)
		}
	}
	return next
}

// TestExpiredHoldIsReleased proves a held browser nobody takes over is let
// go once its hold passes, instead of idling until the vendor's timeout.
func TestExpiredHoldIsReleased(t *testing.T) {
	pages := newFakePages(searchBox)
	f := newPageFixture(t, pages, nil, toolCall("done", map[string]any{"summary": "done"}))
	execKey, opID := f.placeSteps(t, 10)
	if op := f.awaitTerminal(t, opID); op.Status != storage.OpCompleted {
		t.Fatalf("operation = %s/%s", op.Status, op.ErrorCode)
	}
	run, _ := f.store.GetBrowserRun(context.Background(), execKey)
	if run.HeldUntil == nil {
		t.Fatal("the finished run's browser was not held")
	}
	if err := f.store.HoldBrowserSession(context.Background(), execKey, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	f.driver.releaseExpiredHolds(context.Background())
	f.sessions.mu.Lock()
	released := append([]string(nil), f.sessions.releasedIDs...)
	f.sessions.mu.Unlock()
	if len(released) == 0 || released[len(released)-1] != run.ProviderSessionID {
		t.Fatalf("released = %v, want the held session %s", released, run.ProviderSessionID)
	}
	if run, _ = f.store.GetBrowserRun(context.Background(), execKey); run.HeldUntil != nil {
		t.Fatalf("hold still set after release: %v", run.HeldUntil)
	}
}

// TestPageLoopOpensLiveViewOnlyAfterAttach proves the run is not shown as
// running, which is what unlocks its live view, until the page driver has
// attached. Steel stalls a new CDP connection while its viewer stream starts.
func TestPageLoopOpensLiveViewOnlyAfterAttach(t *testing.T) {
	pages := newFakePages(searchBox)
	pages.attachGate, pages.attaching = make(chan struct{}), make(chan struct{}, 1)
	f := newPageFixture(t, pages, nil, toolCall("done", map[string]any{"summary": "ok"}))
	execKey, opID := f.placeSteps(t, 10)
	f.start(t)

	select {
	case <-pages.attaching:
	case <-time.After(5 * time.Second):
		t.Fatal("the page driver was never attached")
	}
	run, err := f.store.GetBrowserRun(context.Background(), execKey)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "starting" || run.ProviderSessionID == "" {
		t.Fatalf("during attach: status %q, session %q; want starting with the session recorded", run.Status, run.ProviderSessionID)
	}
	close(pages.attachGate)
	if op := f.awaitTerminal(t, opID); op.Status != storage.OpCompleted {
		t.Fatalf("operation = %s (%s), want completed", op.Status, op.ProgressSummary)
	}
}

func TestPageLoopBarrierGatesConsequentialRef(t *testing.T) {
	pages := newFakePages(placeOrder)
	guard := operation.NewGuard(fakeMandates{mandate: browserMandate("browser.run/read_navigation")}, testClock{now: time.Now().UTC()})
	f := newPageFixture(t, pages, guard, click("e5", "button", "Place order"))
	_, opID := f.placeSteps(t, 10)
	op := f.awaitTerminal(t, opID)
	if op.Status != storage.OpFailed || op.ErrorCode != browser.RunErrActionUnauthorized {
		t.Fatalf("operation = %s/%s, want failed action_unauthorized", op.Status, op.ErrorCode)
	}
	if acts := pages.pageActs(); len(acts) != 0 {
		t.Fatalf("a gated click reached the page driver: %+v", acts)
	}
}

// TestPageLoopTakesASlipAgain proves a malformed answer from the browsing
// model is a turn to take again, not a run to end: two actions batched in one
// answer run the first and drop the second, an answer with none is refused,
// then a good one finishes the run. The model is told what happened each time.
func TestPageLoopTakesASlipAgain(t *testing.T) {
	pages := newFakePages(searchBox, nextLink)
	batched := modeldriver.Completion{StopReason: modeldriver.StopToolUse, ToolCalls: []modeldriver.ToolCall{
		{ID: "a", Name: toolReadText, Input: json.RawMessage(`{}`)},
		{ID: "b", Name: "done", Input: json.RawMessage(`{"summary":"too soon"}`)},
	}}
	prose := modeldriver.Completion{Text: "The comments say", StopReason: modeldriver.StopMaxTokens}
	f := newPageFixture(t, pages, nil, batched, prose, toolCall("done", map[string]any{"summary": "PO-1042 ships Friday"}))
	execKey, opID := f.placeSteps(t, 10)
	op := f.awaitTerminal(t, opID)
	if op.Status != storage.OpCompleted || op.EffectsClaimed != 1 {
		t.Fatalf("operation = %s/%s with %d effects, want completed with the one read", op.Status, op.ErrorCode, op.EffectsClaimed)
	}
	f.model.mu.Lock()
	reqs := append([]modeldriver.Request(nil), f.model.reqs...)
	f.model.mu.Unlock()
	if len(reqs) != 3 {
		t.Fatalf("model asked %d times, want 3", len(reqs))
	}
	// A batched answer runs its first call and is told the rest did not run;
	// one cut off at its token limit is told it ran out of room.
	notes := []string{"only the first ran", "ran out of room before you chose an action"}
	for i, want := range notes {
		var text string
		for _, part := range reqs[i+1].Messages[0].Parts {
			text += part.Text
		}
		if !strings.Contains(text, want) {
			t.Fatalf("turn %d was not told what went wrong (%q):\n%s", i+2, want, text)
		}
	}
	run, err := f.store.GetBrowserRun(context.Background(), execKey)
	if err != nil {
		t.Fatal(err)
	}
	failures, err := f.store.ListBrowserTurnFailures(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var stops []string
	for _, f := range failures {
		stops = append(stops, f.StopReason)
	}
	if len(stops) != 1 || stops[0] != "max_tokens" {
		t.Fatalf("recorded failed turns = %v, want only the max_tokens one", stops)
	}
}

// TestPageLoopStopsAfterRepeatedSlips proves the retry is bounded: a model
// that keeps breaking the protocol still ends the run, having claimed nothing.
func TestPageLoopStopsAfterRepeatedSlips(t *testing.T) {
	pages := newFakePages(searchBox)
	prose := modeldriver.Completion{Text: "I will now read the page", StopReason: modeldriver.StopEndTurn}
	f := newPageFixture(t, pages, nil, prose, prose, prose)
	_, opID := f.placeSteps(t, 10)
	op := f.awaitTerminal(t, opID)
	if op.Status != storage.OpFailed || op.ErrorCode != browser.RunErrModelProtocol || op.EffectsClaimed != 0 {
		t.Fatalf("operation = %s/%s with %d effects, want failed model_protocol with none", op.Status, op.ErrorCode, op.EffectsClaimed)
	}
}

func TestPageLoopRefusesMismatchedTargetBeforeClaim(t *testing.T) {
	pages := newFakePages(placeOrder)
	wrong := click("e5", "button", "Cancel")
	f := newPageFixture(t, pages, nil, wrong, wrong, wrong)
	_, opID := f.placeSteps(t, 10)
	op := f.awaitTerminal(t, opID)
	if op.Status != storage.OpFailed || op.ErrorCode != browser.RunErrModelProtocol {
		t.Fatalf("operation = %s/%s, want failed model_protocol", op.Status, op.ErrorCode)
	}
	if op.EffectsClaimed != 0 {
		t.Fatalf("effects claimed = %d, want 0: a refused target claims nothing", op.EffectsClaimed)
	}
	if acts := pages.pageActs(); len(acts) != 0 {
		t.Fatalf("a mismatched target reached the page driver: %+v", acts)
	}
}

func TestPageLoopAcceptsCaseAndSpacingSlips(t *testing.T) {
	pages := newFakePages(nextLink)
	f := newPageFixture(t, pages, nil, click("e3", "Button", "  next "), toolCall("done", map[string]any{"summary": "ok"}))
	_, opID := f.placeSteps(t, 10)
	if op := f.awaitTerminal(t, opID); op.Status != storage.OpCompleted || op.EffectsClaimed != 1 {
		t.Fatalf("operation = %s with %d effects", op.Status, op.EffectsClaimed)
	}
}

func TestPageLoopRematchesSameControlUnderOneEffect(t *testing.T) {
	pages := newFakePages(nextLink)
	moved := nextLink
	moved.Ref, moved.Available, moved.FrameOrigin = "e9", true, "https://portal.example.com"
	pages.queue(browser.ActResult{
		Outcome: browser.OutcomeNotApplied, Code: browser.RefusedTargetChanged,
		Candidate: &browser.Candidate{SnapshotID: "s99", Element: moved},
	})
	f := newPageFixture(t, pages, nil, click("e3", "button", "Next"), toolCall("done", map[string]any{"summary": "ok"}))
	_, opID := f.placeSteps(t, 10)
	op := f.awaitTerminal(t, opID)
	if op.Status != storage.OpCompleted || op.EffectsClaimed != 1 {
		t.Fatalf("operation = %s with %d effects, want completed with 1", op.Status, op.EffectsClaimed)
	}
	acts := pages.pageActs()
	if len(acts) != 2 || acts[1].Ref != "e9" || acts[0].ActID != acts[1].ActID {
		t.Fatalf("acts = %+v, want the same act resent to e9 under one effect", acts)
	}
	pages.mu.Lock()
	snap := pages.snapshots[len(pages.snapshots)-1]
	pages.mu.Unlock()
	if snap != "s99" {
		t.Fatalf("resent under snapshot %q, want the candidate's", snap)
	}
}

func TestPageLoopRematchRefusesADifferentControl(t *testing.T) {
	pages := newFakePages(nextLink)
	other := browser.ElementInfo{Ref: "e9", Role: "button", Name: "Next", Href: "https://elsewhere.example/", Available: true, FrameOrigin: "https://portal.example.com"}
	pages.queue(browser.ActResult{
		Outcome: browser.OutcomeNotApplied, Code: browser.RefusedTargetChanged,
		Candidate: &browser.Candidate{SnapshotID: "s99", Element: other},
	})
	f := newPageFixture(t, pages, nil, click("e3", "button", "Next"), toolCall("done", map[string]any{"summary": "ok"}))
	_, opID := f.placeSteps(t, 10)
	f.awaitTerminal(t, opID)
	if acts := pages.pageActs(); len(acts) != 1 {
		t.Fatalf("acts = %+v, want no resend to a control that differs", acts)
	}
}

func TestPageLoopDialogAcceptRunsUnderTheApprovedTrigger(t *testing.T) {
	save := browser.ElementInfo{Ref: "e7", Role: "button", Name: "Save changes", Visible: true}
	pages := newFakePages(save)
	pages.dialogOn = map[string]string{"e7": "Are you sure?"}
	// Only reversible writes are authorized, and the mandate grants no
	// browser.run to cover anything else. An "Are you sure?" accept alone is
	// potentially consequential and would be denied; it is allowed only
	// because the approved "Save changes" opened it.
	guard := operation.NewGuard(fakeMandates{mandate: browserMandate("browser.run/reversible_write")}, testClock{now: time.Now().UTC()})
	f := newPageFixture(t, pages, guard,
		click("e7", "button", "Save changes"),
		toolCall(toolDialog, map[string]any{"action": "accept"}),
		toolCall("done", map[string]any{"summary": "saved"}),
	)
	_, opID := f.placeSteps(t, 10)
	op := f.awaitTerminal(t, opID)
	if op.Status != storage.OpCompleted {
		effs, _ := f.store.ListRecentOperationEffects(context.Background(), opID, 20)
		for _, e := range effs {
			t.Logf("effect %d %s %s %s %s", e.EffectIndex, e.Kind, e.Status, e.Resolution, e.Params)
		}
		t.Fatalf("operation = %s/%s (%s), want completed", op.Status, op.ErrorCode, op.ProgressSummary)
	}
	acts := pages.pageActs()
	if len(acts) != 2 || acts[1].Kind != browser.RefDialog || !acts[1].Accept {
		t.Fatalf("acts = %+v, want the click then the dialog accept", acts)
	}
}

func TestPageLoopGatesADialogNoApprovedStepOpened(t *testing.T) {
	pages := newFakePages(placeOrder)
	pages.dialog = &browser.Dialog{Type: "confirm", Message: "Are you sure?", TabID: "t1"}
	guard := operation.NewGuard(fakeMandates{mandate: browserMandate("browser.run/reversible_write")}, testClock{now: time.Now().UTC()})
	f := newPageFixture(t, pages, guard, toolCall(toolDialog, map[string]any{"action": "accept"}))
	_, opID := f.placeSteps(t, 10)
	op := f.awaitTerminal(t, opID)
	if op.Status != storage.OpFailed || op.ErrorCode != browser.RunErrActionUnauthorized {
		t.Fatalf("operation = %s/%s, want failed action_unauthorized", op.Status, op.ErrorCode)
	}
	for _, a := range pages.pageActs() {
		if a.Kind == browser.RefDialog {
			t.Fatal("an unapproved dialog accept reached the page driver")
		}
	}
}

func TestPageLoopGovernorStopsANoOpLoop(t *testing.T) {
	pages := newFakePages(nextLink)
	pages.static = true
	calls := make([]modeldriver.Completion, 0, 8)
	for range 8 {
		calls = append(calls, click("e3", "button", "Next"))
	}
	f := newPageFixture(t, pages, nil, calls...)
	_, opID := f.placeSteps(t, 10)
	op := f.awaitTerminal(t, opID)
	if op.Status != storage.OpFailed || op.ErrorCode != browser.RunErrNoProgress {
		t.Fatalf("operation = %s/%s, want failed no_progress", op.Status, op.ErrorCode)
	}
}

func TestPageLoopDetachesWhenTheRunEnds(t *testing.T) {
	pages := newFakePages(nextLink)
	f := newPageFixture(t, pages, nil, toolCall("done", map[string]any{"summary": "ok"}))
	_, opID := f.placeSteps(t, 10)
	f.awaitTerminal(t, opID)
	pages.mu.Lock()
	defer pages.mu.Unlock()
	if pages.attaches == 0 || pages.detaches == 0 {
		t.Fatalf("attaches = %d, detaches = %d; want the driver attached then detached", pages.attaches, pages.detaches)
	}
}

var cardField = browser.ElementInfo{
	Ref: "f1e3", Role: "textbox", Name: "Card number", Type: "text", Editable: true, Visible: true,
	FrameOrigin: "https://js.stripe.com",
}

func fillCard() modeldriver.Completion {
	return toolCall(toolProtectedFill, map[string]any{
		"alias": "card", "ref": "f1e3", "role": "textbox", "name": "Card number", "semantic": "card number",
	})
}

// cleanLeak passes every model request: the leak guard found nothing.
type cleanLeak struct{}

func (cleanLeak) CheckDurable(context.Context, string, []byte) error   { return nil }
func (cleanLeak) CheckModelRequest(context.Context, []string) error    { return nil }
func (cleanLeak) CheckModelCompletion(context.Context, []string) error { return nil }

func TestPageLoopProtectedFillIntoProcessorFrame(t *testing.T) {
	pages := newFakePages(cardField)
	disclosure := &fakeDisclosure{decision: runtimeadapt.DisclosureDecision{Outcome: runtimeadapt.DisclosureAuthorized, AuthorizationID: "pda_1"}}
	f := newPageFixtureWith(t, pages, pageDeps{disclosure: disclosure, leak: cleanLeak{}},
		fillCard(), toolCall("done", map[string]any{"summary": "card entered"}))
	execKey, opID := f.placeSteps(t, 10, "card")
	op := f.awaitTerminal(t, opID)
	if op.Status != storage.OpCompleted {
		t.Fatalf("operation = %s/%s, want completed", op.Status, op.ErrorCode)
	}
	pages.mu.Lock()
	fills, lens := pages.fills, pages.fillLens
	pages.mu.Unlock()
	if len(fills) != 1 || fills[0].Ref != "f1e3" || fills[0].Expect.FrameOrigin != "https://js.stripe.com" || lens[0] != len("test-secret") {
		t.Fatalf("fills = %+v (lens %v), want one verified fill of the materialized value", fills, lens)
	}
	disclosure.mu.Lock()
	materialized, delivered := disclosure.materializes, disclosure.delivered
	disclosure.mu.Unlock()
	if materialized != 1 || delivered != 1 {
		t.Fatalf("materialized %d, delivered %d; want 1 and 1", materialized, delivered)
	}
	run, err := f.store.GetBrowserRun(context.Background(), execKey)
	if err != nil || !run.Sensitive {
		t.Fatalf("run sensitive = %t, %v; want the durable bit set", run.Sensitive, err)
	}
}

func TestPageLoopProtectedFillWaitsForApproval(t *testing.T) {
	pages := newFakePages(cardField)
	disclosure := &fakeDisclosure{decision: runtimeadapt.DisclosureDecision{Outcome: runtimeadapt.DisclosureNeedsApproval, Reason: "consent_required"}}
	f := newPageFixtureWith(t, pages, pageDeps{disclosure: disclosure, leak: cleanLeak{}}, fillCard())
	_, opID := f.placeSteps(t, 10, "card")
	f.runner.Start()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = f.runner.Stop(ctx)
	})
	deadline := time.Now().Add(5 * time.Second)
	var op storage.Operation
	for time.Now().Before(deadline) {
		op, _ = f.store.GetOperation(context.Background(), opID)
		if op.Status == storage.OpWaitingInput {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if op.Status != storage.OpWaitingInput {
		t.Fatalf("operation = %s, want waiting_input", op.Status)
	}
	pages.mu.Lock()
	defer pages.mu.Unlock()
	disclosure.mu.Lock()
	defer disclosure.mu.Unlock()
	if len(pages.fills) != 0 || disclosure.materializes != 0 {
		t.Fatalf("fills %d, materializes %d; nothing may be disclosed before approval", len(pages.fills), disclosure.materializes)
	}
}

func TestPageLoopProtectedFillFailsClosed(t *testing.T) {
	opaque := cardField
	opaque.FrameOrigin = "null"
	cases := []struct {
		name       string
		field      browser.ElementInfo
		aliases    []string
		disclosure ProtectedDisclosure
	}{
		{name: "no broker", field: cardField, aliases: []string{"card"}},
		{name: "alias not allowed", field: cardField, aliases: []string{"ssn"}, disclosure: &fakeDisclosure{decision: runtimeadapt.DisclosureDecision{Outcome: runtimeadapt.DisclosureAuthorized}}},
		{name: "opaque frame", field: opaque, aliases: []string{"card"}, disclosure: &fakeDisclosure{decision: runtimeadapt.DisclosureDecision{Outcome: runtimeadapt.DisclosureAuthorized}}},
		{name: "broker denies", field: cardField, aliases: []string{"card"}, disclosure: &fakeDisclosure{decision: runtimeadapt.DisclosureDecision{Outcome: runtimeadapt.DisclosureDenied, Reason: "processor_not_allowed"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pages := newFakePages(tc.field)
			f := newPageFixtureWith(t, pages, pageDeps{disclosure: tc.disclosure, leak: cleanLeak{}},
				fillCard(), toolCall("done", map[string]any{"summary": "gave up"}))
			_, opID := f.placeSteps(t, 10, tc.aliases...)
			f.awaitTerminal(t, opID)
			pages.mu.Lock()
			defer pages.mu.Unlock()
			if len(pages.fills) != 0 {
				t.Fatalf("a protected value reached the page: %+v", pages.fills)
			}
		})
	}
}

func TestPageLoopWithholdsSensitivePageWithoutLeakGuard(t *testing.T) {
	pages := newFakePages(cardField)
	disclosure := &fakeDisclosure{decision: runtimeadapt.DisclosureDecision{Outcome: runtimeadapt.DisclosureAuthorized, AuthorizationID: "pda_1"}}
	f := newPageFixtureWith(t, pages, pageDeps{disclosure: disclosure},
		fillCard(), toolCall("done", map[string]any{"summary": "done"}))
	_, opID := f.placeSteps(t, 10, "card")
	f.awaitTerminal(t, opID)
	f.model.mu.Lock()
	defer f.model.mu.Unlock()
	if len(f.model.reqs) < 2 {
		t.Fatalf("model saw %d turns, want 2", len(f.model.reqs))
	}
	after := f.model.reqs[1].Messages[0].Parts[0].Text
	if strings.Contains(after, "<page_snapshot>") || !strings.Contains(after, "withheld") {
		t.Fatalf("turn after the fill should withhold the page:\n%s", after)
	}
}
