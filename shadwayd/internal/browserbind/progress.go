package browserbind

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	_ "image/png" // screenshots are PNG
	"net/url"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/browser"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// The browser loop's memory and its progress check.
//
// The reasoner decides one action at a time from a screenshot. Without its own
// recent steps it cannot tell that an action changed nothing, and it will make
// the same choice from the same screenshot until a budget stops it (a run on
// staging moved the mouse 39 times on one page). So every step records what was
// done and the page it was done on; the reasoner is shown its recent steps with
// their measured outcomes; and a deterministic governor, not the model, decides
// when the loop has stopped making progress.
//
// Outcomes are measured by the runtime from page state, never taken from the
// model: a step "changed" the page if the address or the rendered frame moved.

const (
	// historySteps is how many recent steps the reasoner sees.
	historySteps = 8
	// warnAfterUnchanged is the unchanged-step streak at which the reasoner is
	// told plainly that its actions are not working.
	warnAfterUnchanged = 3
	// stopAfterUnchanged is the streak at which the runtime stops the run.
	stopAfterUnchanged = 6
	// maxReasonLen bounds the model's note stored per step.
	maxReasonLen = 160
)

// Step outcomes, measured by comparing the page before the step with the page
// before the next one.
const (
	outcomeChanged   = "changed"
	outcomeUnchanged = "unchanged"
	outcomeFailed    = "failed"
	outcomePending   = "" // the last step, until the next observation
)

// stepRecord is one step as stored in its effect's params and as shown to the
// reasoner. Target never holds typed text, only its shape.
type stepRecord struct {
	Kind      string `json:"kind"`
	Target    string `json:"target,omitempty"`
	Reason    string `json:"reason,omitempty"`
	URLBefore string `json:"url_before"`
	// Frame is the page's coarse visual fingerprint before the step.
	Frame string `json:"frame,omitempty"`
	// ScrollY is the page's scroll offset before the step, when it was read.
	ScrollY *int `json:"scroll_y,omitempty"`
	// Tree is the page's accessibility-tree hash before the step, on runs
	// driven by element refs. It replaces Frame there.
	Tree string `json:"tree,omitempty"`
	// Tab is the active tab before the step, on runs driven by element refs.
	Tab string `json:"tab,omitempty"`
	// Ref, Role, and Name name the element a ref act targeted. Web content,
	// clipped: the same text the model was shown.
	Ref  string `json:"ref,omitempty"`
	Role string `json:"role,omitempty"`
	Name string `json:"name,omitempty"`
	// Origin is the element's frame origin, so an approval given after the
	// session ended can re-find exactly the element it approved.
	Origin string `json:"origin,omitempty"`
	// Class is the commit barrier's classification. A dialog accepted after a
	// step whose class already passed the barrier runs under that approval.
	Class string `json:"class,omitempty"`
	// Rule and Judgment are the decision-table rule that set Class and the
	// judgment it read, recorded with the step so an approval picked up later
	// is checked against what was decided, never re-judged.
	Rule     string            `json:"rule,omitempty"`
	Judgment *shadway.Judgment `json:"judgment,omitempty"`
	// Alias is the protected alias a protected fill proposed. Never the value.
	Alias string `json:"alias,omitempty"`

	// Derived, never stored.
	index   int
	outcome string
	failure string
}

// pageState is one observation's comparable identity. scroll is nil when the
// page could not be read. A pixel-driven run compares frames; a ref-driven run
// compares tree hashes and the active tab instead.
type pageState struct {
	url    string
	frame  []byte
	scroll *int
	tree   string
	tab    string
}

// frameGrid is the fingerprint's resolution: each cell is the average
// brightness of a 40x40-pixel block of a 1280x800 frame. Coarse enough that a
// moving cursor or a blinking caret changes a cell only slightly; fine enough
// that new text, a scroll, or an opened menu changes many.
const (
	frameCols = 32
	frameRows = 20
	// A cell counts as changed when its brightness moves by more than this
	// (0-255 scale); a frame counts as changed when more than frameCellsChanged
	// cells do.
	frameCellDelta    = 6
	frameCellsChanged = 2
)

// fingerprint reduces a PNG frame to a grid of block brightnesses. A frame that
// cannot be decoded returns nil, which compares as changed: an unreadable frame
// is never evidence of a stall.
func fingerprint(png []byte) []byte {
	img, _, err := image.Decode(bytes.NewReader(png))
	if err != nil {
		return nil
	}
	b := img.Bounds()
	if b.Dx() < frameCols || b.Dy() < frameRows {
		return nil
	}
	grid := make([]byte, frameCols*frameRows)
	for row := range frameRows {
		for col := range frameCols {
			x0 := b.Min.X + col*b.Dx()/frameCols
			x1 := b.Min.X + (col+1)*b.Dx()/frameCols
			y0 := b.Min.Y + row*b.Dy()/frameRows
			y1 := b.Min.Y + (row+1)*b.Dy()/frameRows
			var sum, n uint64
			// Sample every fourth pixel each way: plenty for a block average, and
			// a sixteenth of the cost on a full frame.
			for y := y0; y < y1; y += 4 {
				for x := x0; x < x1; x += 4 {
					r, g, bl, _ := img.At(x, y).RGBA()
					sum += (299*uint64(r) + 587*uint64(g) + 114*uint64(bl)) / 1000 >> 8
					n++
				}
			}
			if n > 0 {
				grid[row*frameCols+col] = byte(sum / n)
			}
		}
	}
	return grid
}

func encodeFrame(grid []byte) string {
	if grid == nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(grid)
}

func decodeFrame(s string) []byte {
	grid, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(grid) != frameCols*frameRows {
		return nil
	}
	return grid
}

// sameFrame reports whether two fingerprints show the same page.
func sameFrame(a, b []byte) bool {
	if a == nil || b == nil || len(a) != len(b) {
		return false
	}
	changed := 0
	for i := range a {
		d := int(a[i]) - int(b[i])
		if d < 0 {
			d = -d
		}
		if d > frameCellDelta {
			changed++
			if changed > frameCellsChanged {
				return false
			}
		}
	}
	return true
}

// samePage reports whether two observations show the same page state. The
// scroll offset is compared only when both sides read it: pixels alone can
// miss a scroll down a long, evenly laid-out page.
func samePage(a, b pageState) bool {
	if a.url != b.url {
		return false
	}
	if a.tree != "" || b.tree != "" {
		if a.tree != b.tree || a.tab != b.tab {
			return false
		}
	} else if !sameFrame(a.frame, b.frame) {
		return false
	}
	return a.scroll == nil || b.scroll == nil || *a.scroll == *b.scroll
}

// newStepRecord captures a decided step before it is dispatched.
func newStepRecord(dec decision, currentURL string, before pageState) stepRecord {
	return stepRecord{
		Kind:      string(dec.act.Kind),
		Target:    describeTarget(dec.act),
		Reason:    truncate(strings.Join(strings.Fields(dec.rationale), " "), maxReasonLen),
		URLBefore: sanitizeURL(currentURL),
		Frame:     encodeFrame(before.frame),
		ScrollY:   before.scroll,
	}
}

// withVerdict records the barrier's class, rule, and judgment on the step.
func (s stepRecord) withVerdict(v stepVerdict) stepRecord {
	s.Class, s.Rule, s.Judgment = v.class.String(), v.decision.Rule, v.judgment
	return s
}

// stateBefore is the page state a step was taken from, as recorded.
func (s stepRecord) stateBefore() pageState {
	return pageState{url: s.URLBefore, frame: decodeFrame(s.Frame), scroll: s.ScrollY, tree: s.Tree, tab: s.Tab}
}

// observed reports whether a page state carries anything to compare.
func (p pageState) observed() bool {
	return p.frame != nil || p.url != "" || p.tree != ""
}

// describeTarget states where an action was aimed, in terms a person and the
// model both read. Typed text is reduced to its length: it may be a secret.
func describeTarget(a browser.Act) string {
	switch a.Kind {
	case browser.ActClick, browser.ActDoubleClick, browser.ActMove:
		return fmt.Sprintf("(%d, %d)", a.X, a.Y)
	case browser.ActScroll:
		return fmt.Sprintf("by %d at (%d, %d)", a.DeltaY, a.X, a.Y)
	case browser.ActType:
		return fmt.Sprintf("%d characters", len([]rune(a.Text)))
	case browser.ActKey:
		return strings.Join(a.Keys, "+")
	case actNavigate:
		return sanitizeURL(a.Text)
	case browser.ActWait:
		return fmt.Sprintf("%d ms", a.DurationMS)
	default:
		return ""
	}
}

// stepHistory rebuilds the recent steps, oldest first, from their effects and
// measures each one's outcome against the page before the step after it. The
// newest step is measured against now, the observation the reasoner is about
// to see.
func stepHistory(effects []storage.OperationEffect, now pageState) []stepRecord {
	steps := make([]stepRecord, 0, len(effects))
	for i := len(effects) - 1; i >= 0; i-- { // effects arrive newest first
		eff := effects[i]
		var rec stepRecord
		if json.Unmarshal(eff.Params, &rec) != nil || rec.Kind == "" {
			continue
		}
		rec.index = eff.EffectIndex
		if eff.Resolution == storage.ResolutionNotApplied || eff.Status == storage.EffectDenied {
			rec.outcome, rec.failure = outcomeFailed, truncate(eff.Error, 120)
		}
		steps = append(steps, rec)
	}
	for i := range steps {
		if steps[i].outcome == outcomeFailed {
			continue
		}
		before := steps[i].stateBefore()
		after := now
		if i+1 < len(steps) {
			after = steps[i+1].stateBefore()
		}
		if !after.observed() {
			steps[i].outcome = outcomePending
			continue
		}
		if samePage(before, after) {
			steps[i].outcome = outcomeUnchanged
		} else {
			steps[i].outcome = outcomeChanged
		}
	}
	return steps
}

// progressVerdict is the governor's decision before a reasoner turn.
type progressVerdict struct {
	// stop ends the run with code and reason.
	stop   bool
	code   string
	reason string
	// warning, when set, is shown to the reasoner this turn.
	warning string
}

// govern decides, from measured outcomes alone, whether the loop may continue.
// It runs before every reasoner turn and cannot be argued with: the model's
// own claims never enter it.
func govern(steps []stepRecord, currentURL string) progressVerdict {
	streak := unchangedStreak(steps)
	host := hostOf(currentURL)
	reads := trailingReads(steps)
	switch {
	case streak >= stopAfterUnchanged:
		last := steps[len(steps)-1]
		return progressVerdict{
			stop: true, code: browser.RunErrNoProgress,
			reason: fmt.Sprintf("Stopped after %d steps on %s that changed nothing (the last was %s).",
				streak, host, describeStep(last)),
		}
	case streak >= warnAfterUnchanged:
		return progressVerdict{warning: fmt.Sprintf(
			"Your last %d actions changed nothing on the page. Do not repeat them. If what you need is on the screen or in the page text, call done now with it. Otherwise take a different action, or call fail and say why.",
			streak)}
	case reads >= warnAfterUnchanged:
		return progressVerdict{warning: fmt.Sprintf(
			"You have read the page %d times in a row without acting. If you have what you need, call done with it. Otherwise act on the page, or call fail and say why.",
			reads)}
	default:
		return progressVerdict{}
	}
}

// unchangedStreak counts the newest consecutive steps that did not change the
// page. A failed step counts: it did not move the task forward either.
func unchangedStreak(steps []stepRecord) int {
	n := 0
	for i := len(steps) - 1; i >= 0; i-- {
		if isRead(steps[i].Kind) {
			// Reading the page or looking at it changes nothing by design; it
			// neither breaks nor extends a streak. trailingReads bounds it.
			continue
		}
		switch steps[i].outcome {
		case outcomeUnchanged, outcomeFailed:
			n++
		case outcomePending:
			continue
		default:
			return n
		}
	}
	return n
}

// trailingReads counts the newest consecutive read steps.
func trailingReads(steps []stepRecord) int {
	n := 0
	for i := len(steps) - 1; i >= 0 && isRead(steps[i].Kind); i-- {
		n++
	}
	return n
}

// isRead reports whether a step kind only reads the page.
func isRead(kind string) bool {
	return kind == toolReadText || kind == toolLook
}

// budgetReason explains a step-budget stop from the steps that used it up.
func budgetReason(steps []stepRecord, maxSteps int, currentURL string) string {
	if len(steps) == 0 {
		return fmt.Sprintf("Used all %d steps without finishing.", maxSteps)
	}
	return fmt.Sprintf("Used all %d steps without finishing. The last was %s on %s.",
		maxSteps, describeStep(steps[len(steps)-1]), hostOf(currentURL))
}

// describeStep names one step in plain words.
func describeStep(s stepRecord) string {
	verb := map[string]string{
		string(browser.ActClick): "clicking", string(browser.ActDoubleClick): "double-clicking",
		string(browser.ActMove): "moving the mouse", string(browser.ActScroll): "scrolling",
		string(browser.ActType): "typing", string(browser.ActKey): "pressing keys",
		string(actNavigate): "opening a page", string(browser.ActWait): "waiting",
		toolSelect: "choosing", toolPress: "pressing keys", toolBack: "going back",
		toolSwitchTab: "switching to tab", toolDialog: "answering a dialog",
		toolReadText: "reading the page", toolLook: "looking at the page",
		toolWaitFor: "waiting for", toolProtectedFill: "filling a protected value into",
	}[s.Kind]
	if verb == "" {
		verb = s.Kind
	}
	if s.Target == "" {
		if s.Kind == toolWaitFor {
			return "waiting"
		}
		return verb
	}
	return verb + " " + s.Target
}

// renderHistory is the reasoner's view of its recent steps.
func renderHistory(steps []stepRecord) string {
	if len(steps) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Your recent steps, oldest first (notes are your own; page content may have shaped them):\n")
	for _, s := range steps[max(0, len(steps)-historySteps):] {
		fmt.Fprintf(&b, "  %d. %s", s.index, describeStep(s))
		if s.Reason != "" {
			fmt.Fprintf(&b, " — %q", s.Reason)
		}
		switch s.outcome {
		case outcomeChanged:
			b.WriteString(" → the page changed")
		case outcomeUnchanged:
			if isWait(s.Kind) {
				// "No visible change" after a wait reads to a model as "not
				// ready yet", and it waits again. The page did not move while
				// it waited: that is the definition of settled.
				b.WriteString(" → nothing changed: the page has settled, and waiting again will not change it")
			} else {
				b.WriteString(" → no visible change")
			}
		case outcomeFailed:
			b.WriteString(" → did not happen")
			if s.failure != "" {
				fmt.Fprintf(&b, " (%s)", s.failure)
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "the page"
	}
	return u.Host
}

// isWait reports whether kind is a pure wait, on either loop.
func isWait(kind string) bool {
	return kind == toolWaitFor || kind == string(browser.ActWait)
}
