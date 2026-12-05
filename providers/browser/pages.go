package browser

import (
	"context"
	"time"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
)

// Pages is the element-ref page driver: the model picks an element by ref
// from an accessibility snapshot, and every act carries the digest of the
// element the commit barrier classified. The driver refuses to act when the
// ref no longer names that element, so the classified element and the acted-on
// element are the same.
//
// Sessions still owns the session lifecycle (Start, Get, Release) and the
// viewer. Pages drives what happens inside the page.
//
// The retry contract matches Sessions: Observe, Describe, and ReadText are
// retry-safe reads; Perform and FillProtected are at-most-once, and an
// [OutcomeIndeterminate] result is settled by re-observation, never by
// resending.
type Pages interface {
	// Attach connects the driver to a started session under lease. A new
	// lease supersedes the previous holder's, whose calls then fail
	// [IsLeaseLost].
	Attach(ctx context.Context, lease Lease) error
	// Detach disconnects without closing the browser. Call it when the lease
	// is lost or released, so a stale connection never answers the next
	// holder's dialogs and popups.
	Detach(ctx context.Context, lease Lease) error
	Observe(ctx context.Context, lease Lease, spec ObserveSpec) (Observation, error)
	// Describe reads one ref from the live snapshot: the evidence the commit
	// barrier classifies.
	Describe(ctx context.Context, lease Lease, snapshotID, ref string) (ElementInfo, error)
	Perform(ctx context.Context, lease Lease, snapshotID string, act RefAct, sensitive bool) (ActResult, error)
	// ReadText returns the page's visible text, or one ref's. Refused on a
	// sensitive run.
	ReadText(ctx context.Context, lease Lease, snapshotID, ref string) (string, error)
	// FillProtected writes a broker-materialized value into target. The
	// driver verifies the target first and never rematches a re-rendered one:
	// a changed target goes back through authorization.
	FillProtected(ctx context.Context, lease Lease, target Target, value protecteddata.Plaintext) (ActResult, error)
	// Frame takes the picture a replay keeps: the viewport as a JPEG, with
	// fields marked before a protected fill painted over. Retry-safe. Fails
	// [IsDialogOpen] while a dialog has the page paused.
	Frame(ctx context.Context, lease Lease) (Frame, error)
	// KeepAlive sends one cheap browser-level command so neither the vendor
	// nor the driver treats a waiting session as idle. It works while a
	// dialog has the page paused.
	KeepAlive(ctx context.Context, lease Lease) error
}

// Frame is one stored-replay picture of the page. URL and Title are web
// content: untrusted.
type Frame struct {
	JPEG   []byte
	Width  int
	Height int
	URL    string
	Title  string
}

// Lease names the session and the operation lease driving it.
type Lease struct {
	SessionID string
	Token     string
}

// ObserveSpec configures one observation.
type ObserveSpec struct {
	// Screenshot adds a PNG, for vision models that asked to look.
	Screenshot bool
	// Sensitive redacts every editable field's value and withholds the
	// screenshot, after the run has handled a protected value.
	Sensitive bool
}

// Observation is one look at the active page. The tree, title, text, and
// dialog message are all web content: untrusted.
type Observation struct {
	// SnapshotID names the only snapshot whose refs are live. Empty while a
	// dialog is open: the page's JavaScript is paused and no refs are live.
	SnapshotID string
	URL        string
	Title      string
	Tabs       []Tab
	// Tree is the viewport-scoped accessibility tree, one element per line:
	// - button "Place order" [ref=e14].
	Tree string
	// TreeHash fingerprints the page for the progress governor. Focus, hover,
	// live regions, and peripheral loose text are excluded.
	TreeHash string
	ScrollY  int
	// Omitted counts interactive elements scoped out of Tree.
	Omitted   int
	Truncated bool
	// Dialog is the held dialog, when one is open.
	Dialog *Dialog
	// PopupFollowed reports that the last act opened a tab and the driver
	// switched to it.
	PopupFollowed bool
	Screenshot    []byte
	// Settled reports whether the page went quiet before it was observed.
	Settled bool
	Settle  time.Duration
}

// Tab is one open page.
type Tab struct {
	ID     string
	Title  string
	URL    string
	Active bool
}

// Dialog is a held alert, confirm, prompt, or beforeunload.
type Dialog struct {
	Type    string
	Message string
	TabID   string
	// ActID is the act that was in flight when the dialog opened, so an
	// accept can run under the approval that act already holds.
	ActID string
}

// ElementDigest is what the guard classified and the driver re-verifies.
type ElementDigest struct {
	Role        string
	Name        string
	FrameOrigin string
}

// Target is a verified element in a snapshot.
type Target struct {
	SnapshotID string
	Ref        string
	Expect     ElementDigest
}

// RefActKind is one act the page driver performs.
type RefActKind string

// Page-driver act kinds.
const (
	RefClick       RefActKind = "click"
	RefDoubleClick RefActKind = "double_click"
	RefType        RefActKind = "type"
	RefSelect      RefActKind = "select"
	RefPress       RefActKind = "press"
	RefScroll      RefActKind = "scroll"
	RefNavigate    RefActKind = "navigate"
	RefBack        RefActKind = "back"
	RefSwitchTab   RefActKind = "switch_tab"
	RefDialog      RefActKind = "dialog"
	RefWait        RefActKind = "wait"
)

// RefAct is one page-driver act. Only the fields for its Kind are read.
type RefAct struct {
	Kind RefActKind
	// ActID ties a dialog the act opens back to the act's effect.
	ActID string
	// Ref and Expect target click, double_click, type, and select, and
	// optionally press and scroll.
	Ref    string
	Expect ElementDigest
	Text   string
	// Submit presses Enter after typing.
	Submit bool
	Keys   []string
	URL    string
	Values []string
	TabID  string
	// Accept answers a dialog act; false dismisses.
	Accept     bool
	DialogText string
	// Direction is up, down, left, or right; Amount is in viewports.
	Direction string
	Amount    float64
	WaitText  string
	Wait      time.Duration
}

// Outcome is what an act did.
type Outcome int

// Act outcomes.
const (
	// OutcomeApplied means the act reached the page.
	OutcomeApplied Outcome = iota + 1
	// OutcomeNotApplied means nothing reached the page: safe to decide again.
	OutcomeNotApplied
	// OutcomeIndeterminate means the act may have landed. Reconcile by
	// observing; never resend.
	OutcomeIndeterminate
)

// Refusal codes on an [OutcomeNotApplied] result.
const (
	RefusedStaleSnapshot = "stale_snapshot"
	RefusedTargetChanged = "target_changed"
	RefusedNotActionable = "not_actionable"
	RefusedDialogOpen    = "dialog_open"
	RefusedNoDialog      = "no_dialog"
	RefusedNavigation    = "navigation_failed"
	RefusedUnreachable   = "driver_unreachable"
)

// ActResult is an act's outcome and the observation after it.
type ActResult struct {
	Outcome Outcome
	// Code explains a non-applied outcome (see the Refused constants).
	Code    string
	Message string
	// Candidate is set when the target re-rendered into exactly one element
	// with the same role, name, and frame origin. Nothing was dispatched; the
	// caller re-classifies it and may resend under the same claim.
	Candidate   *Candidate
	Observation *Observation
}

// Candidate is a rematched element in a fresh snapshot.
type Candidate struct {
	SnapshotID string
	Element    ElementInfo
}
