package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
	"github.com/shadwayhq/shadway-runtime/providers/browser/internal/steel"
)

// sessions adapts the vendor client to the [Sessions] port. Pure translation:
// the retry semantics live in the port's contract and the caller's discipline,
// not here.
type sessions struct {
	client *steel.Client
	// maxMinutes is the vendor plan's limit on one session.
	maxMinutes int
}

var (
	_ Sessions   = (*sessions)(nil)
	_ Inspector  = (*sessions)(nil)
	_ Viewer     = (*sessions)(nil)
	_ PageReader = (*sessions)(nil)
)

// ReadPage reads the active page over CDP.
func (s *sessions) ReadPage(ctx context.Context, sessionID string) (Page, error) {
	page, ok, err := s.client.ReadPage(ctx, sessionID)
	if err != nil || !ok {
		return Page{}, err
	}
	return Page{URL: page.URL, ScrollY: page.ScrollY, Title: page.Title, Text: page.Text, Read: true}, nil
}

// LiveView returns Steel's live player for the session, pinned watch-only. The
// pin is advisory: the player URL itself grants control to whoever edits the
// query, which is why the port documents it as bearer material.
func (s *sessions) LiveView(ctx context.Context, sessionID string) (LiveView, error) {
	sess, err := s.client.GetSession(ctx, sessionID)
	if err != nil {
		if steel.Status(err) == http.StatusNotFound {
			return LiveView{}, ErrNotLive
		}
		return LiveView{}, err
	}
	if sess.Status != "live" || sess.DebugURL == "" {
		return LiveView{}, ErrNotLive
	}
	u, err := url.Parse(sess.DebugURL)
	if err != nil || u.Scheme != "https" {
		return LiveView{}, fmt.Errorf("browser: unusable live view address")
	}
	q := u.Query()
	q.Set("interactive", "false")
	u.RawQuery = q.Encode()
	return LiveView{URL: u.String()}, nil
}

// Recording returns the session's recording playlist.
func (s *sessions) Recording(ctx context.Context, sessionID string) (Recording, error) {
	playlist, err := s.client.Recording(ctx, sessionID)
	if err != nil {
		if steel.Status(err) == http.StatusNotFound {
			return Recording{}, ErrNoRecording
		}
		return Recording{}, err
	}
	return Recording{Playlist: playlist}, nil
}

// Inspect reads the control at a point over CDP. A point the page could not
// resolve (empty, inside a frame, ambiguous tab) returns an unavailable
// ElementInfo, which the caller classifies as unknown rather than harmless.
func (s *sessions) Inspect(ctx context.Context, sessionID string, x, y int) (ElementInfo, error) {
	el, ok, err := s.client.InspectPoint(ctx, sessionID, x, y)
	if err != nil || !ok {
		return ElementInfo{}, err
	}
	return ElementInfo{
		Role: el.Role, Name: el.Name, Type: el.Type, Href: el.Href, NearbyText: el.NearbyText,
		InForm: el.InForm, FormMethod: el.FormMethod, FormAction: el.FormAction,
		SubmitsForm: el.SubmitsForm, Available: true,
	}, nil
}

func (s *sessions) Start(ctx context.Context, spec StartSpec) (SessionState, error) {
	if spec.SessionID == "" {
		return SessionState{}, errors.New("browser: StartSpec.SessionID is required")
	}
	headless := false
	minutes := spec.TimeoutMinutes
	if s.maxMinutes > 0 && (minutes <= 0 || minutes > s.maxMinutes) {
		minutes = s.maxMinutes
	}
	req := steel.CreateSessionRequest{
		SessionID:      spec.SessionID,
		TimeoutMS:      minutes * 60 * 1000,
		ProxyURL:       spec.ProxyURL,
		Headless:       &headless,
		Fullscreen:     spec.Fullscreen,
		SessionContext: spec.Context,
	}
	if spec.ViewportWidth > 0 && spec.ViewportHeight > 0 && !spec.Fullscreen {
		req.Dimensions = &steel.Dimensions{Width: spec.ViewportWidth, Height: spec.ViewportHeight}
	}
	sess, err := s.client.CreateSession(ctx, req)
	if err != nil {
		return SessionState{}, err
	}
	return sessionState(sess, ""), nil
}

// ExportContext hands over a live session's cookies and storage.
func (s *sessions) ExportContext(ctx context.Context, sessionID string) (json.RawMessage, error) {
	return s.client.GetSessionContext(ctx, sessionID)
}

func (s *sessions) Get(ctx context.Context, sessionID string) (SessionState, error) {
	sess, err := s.client.GetSession(ctx, sessionID)
	if err != nil {
		return SessionState{}, err
	}
	state := sessionState(sess, "")
	if !state.Live {
		return state, nil
	}
	// The current URL lives on the live view; best-effort — a session can die
	// between the two reads, and the state is still useful without a URL.
	if details, err := s.client.GetLiveDetails(ctx, sessionID); err == nil && len(details.Pages) > 0 {
		state.CurrentURL = details.Pages[0].URL
	}
	return state, nil
}

func (s *sessions) Screenshot(ctx context.Context, sessionID string) (Screenshot, error) {
	png, err := s.client.TakeScreenshot(ctx, sessionID)
	if err != nil {
		return Screenshot{}, err
	}
	return Screenshot{PNG: png}, nil
}

func (s *sessions) DOMSnapshot(ctx context.Context, sessionID string) (DOMSnapshot, error) {
	snap, err := s.client.DOMSnapshot(ctx, sessionID)
	if err != nil {
		return DOMSnapshot{}, err
	}
	elements := make([]DOMElement, 0, len(snap.Elements))
	for _, el := range snap.Elements {
		elements = append(elements, DOMElement{
			Handle: el.Handle, FrameOrigin: el.FrameOrigin,
			Role: el.Role, Name: el.Name, InputType: el.InputType,
			Editable: el.Editable, Visible: el.Visible,
			X: int(el.X), Y: int(el.Y), W: int(el.Width), H: int(el.Height),
		})
	}
	return DOMSnapshot{URL: snap.URL, Text: snap.Text, Elements: elements}, nil
}

func (s *sessions) Act(ctx context.Context, sessionID string, act Act) error {
	action, err := encodeAct(act)
	if err != nil {
		return err
	}
	return s.client.Computer(ctx, sessionID, action)
}

func (s *sessions) ProtectedFill(ctx context.Context, sessionID string, value protecteddata.Plaintext) error {
	return s.client.ProtectedType(ctx, sessionID, value.Bytes())
}

func (s *sessions) Release(ctx context.Context, sessionID string) error {
	return s.client.ReleaseSession(ctx, sessionID)
}

// encodeAct maps the vendor-neutral act onto Steel's computer-action union. An
// unknown kind is refused, never silently dropped.
func encodeAct(act Act) (steel.ComputerAction, error) {
	xy := []float64{float64(act.X), float64(act.Y)}
	switch act.Kind {
	case ActClick:
		return steel.ComputerAction{Action: steel.ActionClickMouse, Coordinates: xy}, nil
	case ActDoubleClick:
		return steel.ComputerAction{Action: steel.ActionClickMouse, Coordinates: xy, NumClicks: 2}, nil
	case ActMove:
		return steel.ComputerAction{Action: steel.ActionMoveMouse, Coordinates: xy}, nil
	case ActScroll:
		return steel.ComputerAction{
			Action: steel.ActionScroll, Coordinates: xy,
			DeltaX: float64(act.DeltaX), DeltaY: float64(act.DeltaY),
		}, nil
	case ActKey:
		return steel.ComputerAction{Action: steel.ActionPressKey, Keys: act.Keys}, nil
	case ActType:
		return steel.ComputerAction{Action: steel.ActionTypeText, Text: act.Text}, nil
	case ActWait:
		return steel.ComputerAction{Action: steel.ActionWait, Duration: float64(act.DurationMS) / 1000}, nil
	default:
		return steel.ComputerAction{}, fmt.Errorf("browser: unknown act kind %q", act.Kind)
	}
}

// sessionState maps the vendor session onto the neutral state.
func sessionState(sess steel.Session, currentURL string) SessionState {
	return SessionState{
		ID:         sess.ID,
		Live:       sess.Status == "live",
		CurrentURL: currentURL,
		ReplayRef:  sess.SessionViewerURL,
	}
}
