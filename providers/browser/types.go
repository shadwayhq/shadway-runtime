package browser

import (
	"context"
	"encoding/json"
)

// ActKind is one primitive computer action the browser-compute surface
// executes. The set is deliberately tiny — mouse, keyboard, scroll, wait —
// with no script evaluation, no CDP, and no navigation primitive: navigation
// is a runtime-owned macro over the address bar (focus, type, enter), so the
// whole surface stays on the vendor's computer API.
type ActKind string

const (
	ActClick       ActKind = "click"
	ActDoubleClick ActKind = "double_click"
	ActMove        ActKind = "move"
	ActScroll      ActKind = "scroll"
	ActKey         ActKind = "key"
	ActType        ActKind = "type"
	ActWait        ActKind = "wait"
)

// Act is one computer action. Only the fields for its Kind are read: X/Y for
// click, double_click, and move (and the scroll origin); DeltaX/DeltaY for
// scroll; Keys for key; Text for type; DurationMS for wait.
type Act struct {
	Kind       ActKind
	X          int
	Y          int
	DeltaX     int
	DeltaY     int
	Keys       []string
	Text       string
	DurationMS int
}

// Screenshot is one observed frame, PNG-encoded at the session's viewport.
type Screenshot struct {
	PNG []byte
}

// SessionState is the vendor-neutral view of one browser session's lifecycle.
type SessionState struct {
	// ID is the session's identity — the one the caller chose in StartSpec.
	ID string
	// Live reports whether the session is still driveable. A released or failed
	// session is dead; its acts and screenshots will not succeed.
	Live bool
	// CurrentURL is the URL of the session's active page, when the session is
	// live and the vendor reports one. Raw — the caller sanitizes before it
	// rests anywhere.
	CurrentURL string
	// ReplayRef is the vendor's replay/viewer reference. Internal evidence with
	// vendor retention semantics: recorded, never surfaced raw to any public
	// output.
	ReplayRef string
}

// StartSpec configures one session. Every field is runtime-owned; nothing here
// is model-authored.
type StartSpec struct {
	// SessionID is the caller-chosen session identity (a UUID). Choosing it
	// client-side is what makes an ambiguous create adoptable: after a timeout,
	// probe Get with the same id — found means the create landed.
	SessionID string
	// TimeoutMinutes caps the session's life at the vendor, so an orphaned
	// session self-cleans. Zero uses the vendor default.
	TimeoutMinutes int
	// ViewportWidth/ViewportHeight fix the browser dimensions. Coordinate
	// actions are meaningless unless the model and the browser agree on a
	// stable viewport, so the runtime pins these and snapshots them on the run.
	ViewportWidth  int
	ViewportHeight int
	// ProxyURL routes the session's traffic through a caller-controlled egress
	// proxy (http(s)://user:pass@host:port). Empty uses the vendor's default
	// egress. This is how a domain allowlist becomes enforcement.
	ProxyURL string
	// Fullscreen shows the page alone, with no browser window around it, at
	// the vendor's fixed size (Steel: 1920x1080; Viewport* are then ignored).
	// The live view and the vendor's recording are video of the whole
	// screen, so without it the browser's own address bar shows full URLs,
	// query strings included, where page masking cannot reach. Only a
	// driver that acts by element (not by coordinate) can use it.
	Fullscreen bool
	// Context is an earlier session's cookies and storage, from
	// ContextExporter, so a replacement session stays signed in. It holds
	// live credentials: kept in memory only, never logged or stored.
	Context json.RawMessage
}

// ContextExporter is implemented by sessions that can hand over their cookies
// and storage, so a fresh session can pick up where an expiring one stopped.
type ContextExporter interface {
	ExportContext(ctx context.Context, sessionID string) (json.RawMessage, error)
}
