package browser

import "context"

// ElementInfo is the accessibility view of the control an act targets, read at the
// act's point or, for the page driver, from the element its ref names. The commit barrier classifies an act's consequence from it: a control
// named "Place order" that submits a POST form is financial, one named "Next" that
// submits nothing is navigation. Available is false when no backend could inspect
// the point; the classifier then leans on the act kind, the URL, and any typed text,
// and treats an ambiguous act as consequential rather than guessing it safe.
type ElementInfo struct {
	// Role is the control's accessibility role (button, link, textbox, checkbox).
	Role string
	// Name is its accessible name or visible label.
	Name string
	// Type is an input's type attribute, when it is an input.
	Type string
	// Href is a link's resolved address, when the control is a link.
	Href string
	// NearbyText is the visible text around the control, for a label the name misses.
	NearbyText string
	// InForm reports whether the control sits inside a form.
	InForm bool
	// FormMethod is the enclosing form's method (GET or POST), when known.
	FormMethod string
	// FormAction is the enclosing form's action URL, when known.
	FormAction string
	// SubmitsForm reports whether activating the control submits its form.
	SubmitsForm bool
	// Available reports whether inspection actually resolved the point. A zero value
	// with Available false means "could not inspect", not "an empty control".
	Available bool
	// Ref is the element's ref in the snapshot it was described from. Set only
	// by the page driver.
	Ref string
	// FrameOrigin is the origin of the frame the element lives in: the page's
	// own origin, or a payment processor's for a card field in its iframe.
	FrameOrigin string
	// Editable reports whether the element accepts typed text.
	Editable bool
	// Visible reports whether the element is rendered and not hidden.
	Visible bool
}

// Inspector is an optional capability a Sessions backend may implement: reading the
// control at a point so the commit barrier can classify an act by what it does
// rather than by the pixels around it. It is separate from Sessions because not
// every backend can inspect the DOM. A backend that cannot inspect simply does not
// implement it, and the barrier falls back to act-kind, URL, and typed-text signals.
type Inspector interface {
	Inspect(ctx context.Context, sessionID string, x, y int) (ElementInfo, error)
}
