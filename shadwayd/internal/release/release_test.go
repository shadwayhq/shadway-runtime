package release

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
)

const counterparty = "counterparty"

// fakeDeriver returns a scripted derivation so the gate's tiers are tested without a
// model.
type fakeDeriver struct {
	value      any
	sufficient bool
	err        error
	calls      int
	identity   admission.Identity
}

func (d *fakeDeriver) Derive(ctx context.Context, _ string, _ Purpose, _ map[string]any) (any, bool, error) {
	d.calls++
	d.identity, _ = admission.IdentityFrom(ctx)
	return d.value, d.sufficient, d.err
}

func TestDerivationUsesInvocationIdentity(t *testing.T) {
	d := &fakeDeriver{value: true, sufficient: true}
	g := New(Deps{Deriver: d})
	request := req(map[string]any{"private": "yes"},
		map[string]shadway.SecurityLabel{"private": restrictedTo("owner")},
		Purpose{Question: "Is it true?", Expect: ShapeBoolean})
	request.OrgID, request.Mode, request.TaskID, request.InvocationID = "org", "live", "task", "invocation"
	if _, err := g.Release(context.Background(), request, Options{AllowDerivation: true}); err != nil {
		t.Fatal(err)
	}
	if d.identity.OrgID != "org" || d.identity.Mode != "live" || d.identity.OperationID != "inference:release:invocation" {
		t.Fatalf("identity=%+v", d.identity)
	}
}

// fakeProjection applies a fixed deterministic projection when enabled.
type fakeProjection struct {
	fact map[string]any
	ok   bool
}

func (p fakeProjection) Project(string, protecteddata.Sink, map[string]any) (map[string]any, bool) {
	return p.fact, p.ok
}

// fakeRecorder captures the decisions the gate journals.
type fakeRecorder struct {
	decisions []Decision
	err       error
}

func (r *fakeRecorder) Record(_ context.Context, _ Request, d Decision) error {
	if r.err != nil {
		return r.err
	}
	r.decisions = append(r.decisions, d)
	return nil
}

func publicLabel() shadway.SecurityLabel {
	return shadway.SecurityLabel{Confidentiality: shadway.ConfidentialityPublic}
}

func restrictedTo(readers ...string) shadway.SecurityLabel {
	return shadway.SecurityLabel{Confidentiality: shadway.ConfidentialityRestricted, Readers: readers}
}

func req(source map[string]any, labels map[string]shadway.SecurityLabel, p Purpose) Request {
	return Request{
		Capability: "email", Source: source, SourceLabels: labels,
		Audience: []string{counterparty}, Sink: protecteddata.SinkPhoneCounterparty, Purpose: p,
	}
}

// TestReleaseDirectPassthrough proves a result whose every field the counterparty may
// read is released unchanged, with no derivation.
func TestReleaseDirectPassthrough(t *testing.T) {
	d := &fakeDeriver{}
	g := New(Deps{Deriver: d})
	got, err := g.Release(context.Background(), req(
		map[string]any{"hours": "9 to 5"},
		map[string]shadway.SecurityLabel{"hours": publicLabel()},
		Purpose{},
	), Options{AllowDerivation: true})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if got.Outcome != OutcomeReleased || got.Tier != TierDirect {
		t.Fatalf("outcome=%q tier=%q, want released/direct", got.Outcome, got.Tier)
	}
	if got.Fact["hours"] != "9 to 5" {
		t.Fatalf("fact = %v, want the public field passed through", got.Fact)
	}
	if d.calls != 0 {
		t.Fatal("a directly-releasable result must not call the deriver")
	}
}

// TestReleaseRestrictedToCounterparty proves a restricted field naming the
// counterparty as a reader passes through directly.
func TestReleaseRestrictedToCounterparty(t *testing.T) {
	g := New(Deps{})
	got, err := g.Release(context.Background(), req(
		map[string]any{"case": "open"},
		map[string]shadway.SecurityLabel{"case": restrictedTo(counterparty)},
		Purpose{},
	), Options{})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if got.Outcome != OutcomeReleased || got.Tier != TierDirect {
		t.Fatalf("outcome=%q tier=%q, want released/direct", got.Outcome, got.Tier)
	}
}

// TestReleaseBlocksRestrictedWithoutQuestion proves restricted data with no question
// to derive against is blocked, never passed through.
func TestReleaseBlocksRestrictedWithoutQuestion(t *testing.T) {
	g := New(Deps{Deriver: &fakeDeriver{value: true, sufficient: true}})
	got, err := g.Release(context.Background(), req(
		map[string]any{"balance": "$4,210"},
		map[string]shadway.SecurityLabel{"balance": restrictedTo("owner")},
		Purpose{},
	), Options{AllowDerivation: true})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if got.Outcome != OutcomeBlocked || got.Reason != "no_safe_projection" {
		t.Fatalf("got %q/%q, want blocked/no_safe_projection", got.Outcome, got.Reason)
	}
	if len(got.Fact) != 0 {
		t.Fatalf("blocked release leaked a fact: %v", got.Fact)
	}
}

// TestReleaseDerivesBoundedFact proves restricted data plus a bounded question yields
// only the derived answer, labeled restricted to the counterparty, never the source.
func TestReleaseDerivesBoundedFact(t *testing.T) {
	g := New(Deps{Deriver: &fakeDeriver{value: true, sufficient: true}})
	got, err := g.Release(context.Background(), req(
		map[string]any{"tuesday": "free 2-5", "wednesday": "investor call"},
		map[string]shadway.SecurityLabel{"tuesday": restrictedTo("owner"), "wednesday": restrictedTo("owner")},
		Purpose{Question: "Is Tuesday at 2pm free?", Expect: ShapeBoolean},
	), Options{AllowDerivation: true})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if got.Outcome != OutcomeReleased || got.Tier != TierDerivation {
		t.Fatalf("outcome=%q tier=%q, want released/derivation", got.Outcome, got.Tier)
	}
	if got.Fact["answer"] != true {
		t.Fatalf("fact = %v, want {answer:true}", got.Fact)
	}
	if _, ok := got.Fact["tuesday"]; ok {
		t.Fatal("derivation leaked a raw source field")
	}
	if got.Label.Confidentiality != shadway.ConfidentialityRestricted {
		t.Fatalf("released label = %q, want restricted (declassified to the counterparty, not public)", got.Label.Confidentiality)
	}
}

// TestReleaseDefersWhenDerivationDisallowed proves a latency-bounded caller that
// cannot run the inference gets a deferral, not a block, so the async path can derive.
func TestReleaseDefersWhenDerivationDisallowed(t *testing.T) {
	d := &fakeDeriver{value: true, sufficient: true}
	g := New(Deps{Deriver: d})
	got, err := g.Release(context.Background(), req(
		map[string]any{"balance": "$4,210"},
		map[string]shadway.SecurityLabel{"balance": restrictedTo("owner")},
		Purpose{Question: "Are there sufficient funds for $400?", Expect: ShapeBoolean},
	), Options{AllowDerivation: false})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if got.Outcome != OutcomeDeferred {
		t.Fatalf("outcome = %q, want deferred", got.Outcome)
	}
	if d.calls != 0 {
		t.Fatal("a deferred release must not run the deriver")
	}
}

// TestReleaseBlocksInsufficientDerivation proves an answer the source could not
// support is blocked rather than guessed.
func TestReleaseBlocksInsufficientDerivation(t *testing.T) {
	g := New(Deps{Deriver: &fakeDeriver{sufficient: false}})
	got, err := g.Release(context.Background(), req(
		map[string]any{"threads": "unrelated"},
		map[string]shadway.SecurityLabel{"threads": restrictedTo("owner")},
		Purpose{Question: "What is the policy number?", Expect: ShapeShortID},
	), Options{AllowDerivation: true})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if got.Outcome != OutcomeBlocked || got.Reason != "not_derivable" {
		t.Fatalf("got %q/%q, want blocked/not_derivable", got.Outcome, got.Reason)
	}
}

// TestReleaseBlocksUnboundedAnswer proves a derived value that will not coerce to the
// declared bounded shape is blocked: the shape, not the model, decides what crosses.
func TestReleaseBlocksUnboundedAnswer(t *testing.T) {
	g := New(Deps{Deriver: &fakeDeriver{value: "well, it depends on several factors...", sufficient: true}})
	got, err := g.Release(context.Background(), req(
		map[string]any{"threads": "..."},
		map[string]shadway.SecurityLabel{"threads": restrictedTo("owner")},
		Purpose{Question: "Did they approve it?", Expect: ShapeBoolean},
	), Options{AllowDerivation: true})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if got.Outcome != OutcomeBlocked || got.Reason != "unbounded_answer" {
		t.Fatalf("got %q/%q, want blocked/unbounded_answer", got.Outcome, got.Reason)
	}
}

// TestReleaseFreeFormNeverAutoReleases proves a text-shaped question never derives a
// releasable fact: free-form prose is not a bounded shape.
func TestReleaseFreeFormNeverAutoReleases(t *testing.T) {
	d := &fakeDeriver{value: "a long summary", sufficient: true}
	g := New(Deps{Deriver: d})
	got, err := g.Release(context.Background(), req(
		map[string]any{"email": "..."},
		map[string]shadway.SecurityLabel{"email": restrictedTo("owner")},
		Purpose{Question: "Summarize the email", Expect: ShapeText},
	), Options{AllowDerivation: true})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if got.Outcome != OutcomeBlocked || got.Reason != "no_safe_projection" {
		t.Fatalf("got %q/%q, want blocked/no_safe_projection", got.Outcome, got.Reason)
	}
	if d.calls != 0 {
		t.Fatal("free-form must not even call the deriver")
	}
}

// TestReleaseDeterministicProjectionPreferred proves a registered projection resolves
// restricted data without a model call.
func TestReleaseDeterministicProjectionPreferred(t *testing.T) {
	d := &fakeDeriver{value: true, sufficient: true}
	g := New(Deps{
		Deriver:     d,
		Projections: fakeProjection{fact: map[string]any{"available": true}, ok: true},
	})
	got, err := g.Release(context.Background(), req(
		map[string]any{"slots": "..."},
		map[string]shadway.SecurityLabel{"slots": restrictedTo("owner")},
		Purpose{Question: "free tuesday?", Expect: ShapeBoolean},
	), Options{AllowDerivation: true})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if got.Outcome != OutcomeReleased || got.Tier != TierProjection {
		t.Fatalf("outcome=%q tier=%q, want released/projection", got.Outcome, got.Tier)
	}
	if d.calls != 0 {
		t.Fatal("a deterministic projection must not call the deriver")
	}
}

// TestReleaseRecordsSettledDecisions proves released and blocked decisions are
// journaled but a deferral is not, and that a failed audit write fails closed.
func TestReleaseRecordsSettledDecisions(t *testing.T) {
	rec := &fakeRecorder{}
	g := New(Deps{Deriver: &fakeDeriver{value: true, sufficient: true}, Recorder: rec})

	// Released: recorded.
	if _, err := g.Release(context.Background(), req(
		map[string]any{"x": "y"}, map[string]shadway.SecurityLabel{"x": publicLabel()}, Purpose{},
	), Options{}); err != nil {
		t.Fatalf("release: %v", err)
	}
	// Deferred: not recorded.
	if _, err := g.Release(context.Background(), req(
		map[string]any{"b": "1"}, map[string]shadway.SecurityLabel{"b": restrictedTo("owner")},
		Purpose{Question: "enough?", Expect: ShapeBoolean},
	), Options{AllowDerivation: false}); err != nil {
		t.Fatalf("release: %v", err)
	}
	if len(rec.decisions) != 1 || rec.decisions[0].Outcome != OutcomeReleased {
		t.Fatalf("recorded %d decisions, want only the released one", len(rec.decisions))
	}

	// A recorder failure fails closed to a block.
	rec.err = errors.New("db down")
	got, err := g.Release(context.Background(), req(
		map[string]any{"x": "y"}, map[string]shadway.SecurityLabel{"x": publicLabel()}, Purpose{},
	), Options{})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if got.Outcome != OutcomeBlocked || got.Reason != "audit_unavailable" {
		t.Fatalf("got %q/%q, want blocked/audit_unavailable when the audit write fails", got.Outcome, got.Reason)
	}
}

// TestReleaseUnlabeledFieldBlocks proves a field with no label is treated as
// unreleasable (not directly passed), so a provider that forgets to label leaks
// nothing.
func TestReleaseUnlabeledFieldBlocks(t *testing.T) {
	g := New(Deps{})
	got, err := g.Release(context.Background(), req(
		map[string]any{"note": "secret"}, map[string]shadway.SecurityLabel{}, Purpose{},
	), Options{})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if got.Outcome != OutcomeBlocked {
		t.Fatalf("outcome = %q, want blocked for an unlabeled field", got.Outcome)
	}
}
