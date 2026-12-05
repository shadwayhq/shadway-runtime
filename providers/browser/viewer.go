package browser

import (
	"context"
	"errors"
)

// ErrNotLive reports that a session has ended, so it has no live view.
var ErrNotLive = errors.New("browser: session is not live")

// ErrNoRecording reports that the vendor holds no recording for a session.
var ErrNoRecording = errors.New("browser: no recording for session")

// Viewer is an optional capability a Sessions backend may implement: letting a
// person watch a session live, and play it back afterwards.
//
// Both return bearer material. A live view URL lets whoever holds it watch the
// session, and on some vendors take control of it, until the session ends; a
// recording's segment URLs are pre-signed. The caller hands them only to a
// principal already allowed to steer the run, and never stores or logs them.
type Viewer interface {
	// LiveView returns a watch-only view of a live session.
	LiveView(ctx context.Context, sessionID string) (LiveView, error)
	// Recording returns a finished session's recording as an HLS playlist.
	Recording(ctx context.Context, sessionID string) (Recording, error)
}

// LiveView is an embeddable, watch-only view of a live session.
type LiveView struct {
	// URL is the page to embed. Unauthenticated at the vendor: holding it is
	// access.
	URL string
}

// Recording is a session's recording as an HLS media playlist whose segment
// URLs are absolute and pre-signed, so a player needs no vendor credential.
type Recording struct {
	Playlist []byte
}
