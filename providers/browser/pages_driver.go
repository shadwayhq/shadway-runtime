package browser

import (
	"context"
	"encoding/base64"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
	"github.com/shadwayhq/shadway-runtime/providers/browser/internal/browserd"
	"github.com/shadwayhq/shadway-runtime/providers/browser/internal/steel"
)

// pages adapts browserd to the [Pages] port. Steel supplies the CDP endpoint;
// browserd holds the Playwright connection to it.
type pages struct {
	steel  *steel.Client
	driver *browserd.Client
}

var _ Pages = (*pages)(nil)

// IsLeaseLost reports whether another lease now holds the session's driver
// connection. The caller must stop driving and detach nothing: the new holder
// owns it.
func IsLeaseLost(err error) bool { return browserd.Code(err) == browserd.CodeLeaseMismatch }

// IsDetached reports whether the driver has no connection for the session (a
// sidecar restart or an idle drop). Attach again and observe afresh.
func IsDetached(err error) bool { return browserd.Code(err) == browserd.CodeSessionUnknown }

// IsStaleSnapshot reports whether a read named a snapshot that is no longer
// the live one. Observe again.
func IsStaleSnapshot(err error) bool { return browserd.Code(err) == browserd.CodeStaleSnapshot }

// IsUnknownRef reports whether a ref is not in the named snapshot at all.
func IsUnknownRef(err error) bool { return browserd.Code(err) == browserd.CodeUnknownRef }

// IsTargetGone reports whether a ref's element is no longer attached.
func IsTargetGone(err error) bool { return browserd.Code(err) == browserd.CodeTargetGone }

// IsSlow reports that the driver gave up waiting on the page, not that the
// page refused: the element may be there and simply slow to answer.
func IsSlow(err error) bool { return browserd.Code(err) == browserd.CodeTimeout }

// IsActIndeterminate reports whether a Perform or FillProtected error leaves
// the act's effect unknown: the request may have reached the browser and no
// answer came back. Settle by re-observing; never resend.
func IsActIndeterminate(err error) bool { return browserd.IsIndeterminate(err) }

// IsDialogOpen reports whether a read was refused because a dialog is open.
func IsDialogOpen(err error) bool { return browserd.Code(err) == browserd.CodeDialogOpen }

func (p *pages) Attach(ctx context.Context, lease Lease) error {
	return p.driver.Attach(ctx, lease.SessionID, lease.Token, p.steel.CDPURL(lease.SessionID))
}

func (p *pages) Detach(ctx context.Context, lease Lease) error {
	return p.driver.Detach(ctx, lease.SessionID, lease.Token)
}

func (p *pages) Observe(ctx context.Context, lease Lease, spec ObserveSpec) (Observation, error) {
	o, err := p.driver.Observe(ctx, lease.SessionID, lease.Token, spec.Screenshot, spec.Sensitive)
	if err != nil {
		return Observation{}, err
	}
	return observation(o)
}

func (p *pages) Describe(ctx context.Context, lease Lease, snapshotID, ref string) (ElementInfo, error) {
	el, err := p.driver.Describe(ctx, lease.SessionID, lease.Token, snapshotID, ref)
	if err != nil {
		return ElementInfo{}, err
	}
	return elementInfo(el), nil
}

func (p *pages) Perform(ctx context.Context, lease Lease, snapshotID string, act RefAct, sensitive bool) (ActResult, error) {
	res, err := p.driver.Act(ctx, lease.SessionID, lease.Token, snapshotID, wireAction(act), sensitive)
	if browserd.IsUnreachable(err) {
		// The sidecar never received the act, so it did not happen.
		return ActResult{Outcome: OutcomeNotApplied, Code: RefusedUnreachable, Message: err.Error()}, nil
	}
	if err != nil {
		return ActResult{}, err
	}
	return actResult(res)
}

func (p *pages) KeepAlive(ctx context.Context, lease Lease) error {
	return p.driver.KeepAlive(ctx, lease.SessionID, lease.Token)
}

func (p *pages) Frame(ctx context.Context, lease Lease) (Frame, error) {
	f, err := p.driver.Frame(ctx, lease.SessionID, lease.Token)
	if err != nil {
		return Frame{}, err
	}
	return Frame{JPEG: f.Image, Width: f.Width, Height: f.Height, URL: f.URL, Title: f.Title}, nil
}

func (p *pages) ReadText(ctx context.Context, lease Lease, snapshotID, ref string) (string, error) {
	return p.driver.ReadText(ctx, lease.SessionID, lease.Token, snapshotID, ref)
}

func (p *pages) FillProtected(ctx context.Context, lease Lease, target Target, value protecteddata.Plaintext) (ActResult, error) {
	res, err := p.driver.ProtectedFill(ctx, lease.SessionID, lease.Token, target.SnapshotID, target.Ref, expect(target.Expect), value.Bytes())
	if browserd.IsUnreachable(err) {
		return ActResult{Outcome: OutcomeNotApplied, Code: RefusedUnreachable, Message: "driver unreachable"}, nil
	}
	if err != nil {
		return ActResult{}, err
	}
	return actResult(res)
}

func expect(d ElementDigest) browserd.Expect {
	return browserd.Expect{Role: d.Role, Name: d.Name, FrameOrigin: d.FrameOrigin}
}

func wireAction(a RefAct) browserd.Action {
	w := browserd.Action{
		Kind:      string(a.Kind),
		ActID:     a.ActID,
		Ref:       a.Ref,
		Text:      a.Text,
		Submit:    a.Submit,
		Keys:      a.Keys,
		URL:       a.URL,
		Values:    a.Values,
		TabID:     a.TabID,
		Direction: a.Direction,
		Amount:    a.Amount,
		WaitText:  a.WaitText,
		MS:        int(a.Wait / time.Millisecond),
	}
	if a.Ref != "" {
		e := expect(a.Expect)
		w.Expect = &e
	}
	if a.Kind == RefDialog {
		answer := browserd.DialogAnswer{Action: "dismiss"}
		if a.Accept {
			answer = browserd.DialogAnswer{Action: "accept", Text: a.DialogText}
		}
		w.Dialog = &answer
	}
	return w
}

func actResult(r browserd.Result) (ActResult, error) {
	out := ActResult{Code: r.ErrorCode, Message: r.Message}
	switch r.Outcome {
	case "applied":
		out.Outcome = OutcomeApplied
	case "not_applied":
		out.Outcome = OutcomeNotApplied
	case "indeterminate":
		out.Outcome = OutcomeIndeterminate
	default:
		// An outcome the runtime does not understand may have landed.
		out.Outcome = OutcomeIndeterminate
		out.Message = fmt.Sprintf("unknown outcome %q", r.Outcome)
	}
	if r.Candidate != nil {
		out.Candidate = &Candidate{SnapshotID: r.Candidate.SnapshotID, Element: elementInfo(r.Candidate.Element)}
	}
	if r.Observation != nil {
		o, err := observation(*r.Observation)
		if err != nil {
			return ActResult{}, err
		}
		out.Observation = &o
	}
	return out, nil
}

func observation(o browserd.Observation) (Observation, error) {
	out := Observation{
		SnapshotID:    o.SnapshotID,
		URL:           o.URL,
		Title:         o.Title,
		Tree:          o.Tree,
		TreeHash:      o.TreeHash,
		ScrollY:       o.ScrollY,
		Omitted:       o.Omitted,
		Truncated:     o.Truncated,
		PopupFollowed: o.PopupFollowed,
		Settled:       o.Settled,
		Settle:        time.Duration(o.SettleMS) * time.Millisecond,
	}
	if len(o.Tabs) > 0 {
		out.Tabs = make([]Tab, 0, len(o.Tabs))
		for _, t := range o.Tabs {
			out.Tabs = append(out.Tabs, Tab{ID: t.TabID, Title: t.Title, URL: t.URL, Active: t.Active})
		}
	}
	if o.Dialog != nil {
		out.Dialog = &Dialog{Type: o.Dialog.Type, Message: o.Dialog.Message, TabID: o.Dialog.TabID, ActID: o.Dialog.ActID}
	}
	if o.Screenshot != "" {
		png, err := base64.StdEncoding.DecodeString(o.Screenshot)
		if err != nil {
			return Observation{}, fmt.Errorf("browser: decode screenshot: %w", err)
		}
		out.Screenshot = png
	}
	return out, nil
}

func elementInfo(el browserd.Element) ElementInfo {
	return ElementInfo{
		Role:        el.Role,
		Name:        el.Name,
		Type:        el.Type,
		Href:        el.Href,
		NearbyText:  el.Nearby,
		InForm:      el.InForm,
		FormMethod:  el.Method,
		FormAction:  el.Action,
		SubmitsForm: el.Submits,
		Available:   true,
		Ref:         el.Ref,
		FrameOrigin: el.FrameOrigin,
		Editable:    el.Editable,
		Visible:     el.Visible,
	}
}
