package browser

// DOMElement is one interactive node of a session's fresh DOM/accessibility
// snapshot. The runtime validates a protected fill against this record — the
// element must exist, be an editable visible input, live in the frame origin
// the disclosure was authorized for, and still look like the field the
// reasoner claimed — before any value is materialized.
type DOMElement struct {
	// Handle is the vendor's stable node reference, the identity the reasoner
	// proposes a fill against.
	Handle string
	// FrameOrigin is the origin (scheme://host) of the frame the node lives in.
	// A field inside a cross-origin iframe carries that iframe's origin, which
	// is the destination the disclosure must be authorized against.
	FrameOrigin string
	// Role and Name are the node's accessibility role and accessible name.
	Role string
	Name string
	// InputType is the input element's type attribute ("password", "text",
	// "hidden", ...), empty for non-inputs.
	InputType string
	// Editable reports whether the node accepts typed text right now.
	Editable bool
	// Visible reports whether the node is rendered in the layout.
	Visible bool
	// X, Y, W, H are the node's viewport bounds in pixels.
	X, Y, W, H int
}

// DOMSnapshot is one fresh DOM/accessibility observation of a live session.
type DOMSnapshot struct {
	// URL is the active page's URL. Raw — the caller sanitizes before it rests.
	URL string
	// Text is the page's visible text. In a sensitive run it is the evidence
	// the runtime checks for value-shaped content before any visual
	// observation resumes.
	Text string
	// Elements are the interactive nodes.
	Elements []DOMElement
}

// FindElement returns the snapshot element with the given handle.
func (s DOMSnapshot) FindElement(handle string) (DOMElement, bool) {
	for _, el := range s.Elements {
		if el.Handle == handle {
			return el, true
		}
	}
	return DOMElement{}, false
}
