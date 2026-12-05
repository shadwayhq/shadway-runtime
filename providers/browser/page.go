package browser

import "context"

// PageReader is an optional capability a Sessions backend may implement:
// reading the active page's address, title, and visible text directly from the
// browser. The runtime uses it for two things a screenshot cannot give
// reliably: the page's address when the vendor's session view omits it, and
// text the reasoner can quote exactly instead of reading it off pixels.
type PageReader interface {
	// ReadPage returns the active page. An unavailable page (no single active
	// tab) returns a zero Page and a nil error.
	ReadPage(ctx context.Context, sessionID string) (Page, error)
}

// Page is a read of the active page. Every field is web content and untrusted:
// the page chose its own title and text.
type Page struct {
	URL string
	// ScrollY is the page's vertical scroll offset in CSS pixels. A scroll
	// moves it even when the pixels look alike, as on a long, even page.
	ScrollY int
	Title   string
	Text    string
	// Read reports whether the page was read at all; a zero Page from a
	// backend that could not read it has Read false.
	Read bool
}
