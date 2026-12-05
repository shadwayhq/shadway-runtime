package inbound

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/ingress"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time { return c.now }

var now = time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)

type fakeStore struct {
	queue    []storage.ConversationMessage
	conv     storage.Conversation
	identity storage.ContactIdentity
	jobs     []storage.ConversationJob
	runs     map[string]string
	settled  map[string]storage.InboundOutcome
	consent  string
	linked   []string
}

func (f *fakeStore) ClaimInboundMessage(context.Context, string, time.Time, time.Time) (storage.ConversationMessage, error) {
	if len(f.queue) == 0 {
		return storage.ConversationMessage{}, storage.ErrNotFound
	}
	m := f.queue[0]
	f.queue = f.queue[1:]
	return m, nil
}

func (f *fakeStore) SettleInboundMessage(_ context.Context, id, _ string, out storage.InboundOutcome, _ time.Time) error {
	if f.settled == nil {
		f.settled = map[string]storage.InboundOutcome{}
	}
	f.settled[id] = out
	return nil
}

func (f *fakeStore) GetConversationByID(context.Context, string) (storage.Conversation, error) {
	return f.conv, nil
}

func (f *fakeStore) ConversationIdentity(context.Context, storage.Conversation) (storage.ContactIdentity, error) {
	return f.identity, nil
}

func (f *fakeStore) ListConversationJobs(context.Context, string) ([]storage.ConversationJob, error) {
	return f.jobs, nil
}

func (f *fakeStore) LinkConversationJob(_ context.Context, _ storage.Conversation, mandateID, _ string, _ time.Time) error {
	f.linked = append(f.linked, mandateID)
	return nil
}

func (f *fakeStore) SetConversationConsent(_ context.Context, _, consent string, _ time.Time) error {
	f.consent = consent
	return nil
}

func (f *fakeStore) LatestMandateRun(_ context.Context, mandateID string) (storage.MandateRun, error) {
	return storage.MandateRun{TaskID: f.runs[mandateID]}, nil
}

type fakeDeliverer struct {
	events []ingress.RawEvent
	err    error
}

func (d *fakeDeliverer) Route(_ context.Context, raw ingress.RawEvent) (ingress.Disposition, error) {
	if d.err != nil {
		return "", d.err
	}
	d.events = append(d.events, raw)
	return ingress.DispositionRouted, nil
}

type stepFunc func(Message) (Outcome, bool, error)

func (f stepFunc) Handle(_ context.Context, m Message) (Outcome, bool, error) { return f(m) }

func newTestRouter(t *testing.T, store *fakeStore, d *fakeDeliverer, steps ...Step) *Router {
	t.Helper()
	r, err := New(Config{Store: store, Deliverer: d, Steps: steps, Clock: fixedClock{now: now},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func inboundMessage(body, keyword string) storage.ConversationMessage {
	return storage.ConversationMessage{
		ID: "cmsg_1", ConversationID: "cnv_1", Direction: storage.DirectionInbound,
		ProviderMessageID: "msg_1", Body: body, Keyword: keyword, OccurredAt: now, Attempts: 1,
	}
}

func TestConsentKeywordNeverReachesAJob(t *testing.T) {
	store := &fakeStore{
		queue: []storage.ConversationMessage{inboundMessage("STOP", "stop")},
		conv:  storage.Conversation{ID: "cnv_1"},
		jobs:  []storage.ConversationJob{{MandateID: "mnd_1", Status: "waiting_external"}},
	}
	d := &fakeDeliverer{}
	newTestRouter(t, store, d).Drain(context.Background())

	if store.consent != storage.ConsentOptedOut {
		t.Errorf("consent = %q, want opted_out", store.consent)
	}
	if len(d.events) != 0 {
		t.Errorf("STOP was delivered to a job: %+v", d.events)
	}
	if got := store.settled["cmsg_1"]; got.Status != storage.RouteRouted || got.Disposition != DispositionConsent {
		t.Errorf("settled = %+v", got)
	}
}

func TestActiveJobReceivesTheText(t *testing.T) {
	store := &fakeStore{
		queue:    []storage.ConversationMessage{inboundMessage("Is Tuesday ok?", "")},
		conv:     storage.Conversation{ID: "cnv_1", ContactAddress: "+14155552671", WorkspaceAddress: "+14155550199"},
		identity: storage.ContactIdentity{Status: storage.IdentityClaimed},
		jobs: []storage.ConversationJob{
			{MandateID: "mnd_done", Status: "completed"},
			{MandateID: "mnd_live", Status: "waiting_external"},
		},
		runs: map[string]string{"mnd_live": "mnd_live/r2"},
	}
	d := &fakeDeliverer{}
	newTestRouter(t, store, d).Drain(context.Background())

	if len(d.events) != 1 {
		t.Fatalf("delivered %d events, want 1", len(d.events))
	}
	ev := d.events[0]
	if len(ev.CorrelationKeys) != 1 || ev.CorrelationKeys[0] != "task:mnd_live/r2" {
		t.Errorf("keys = %v, want the latest run of the live job", ev.CorrelationKeys)
	}
	if ev.ProviderEventID != "msg_1" || ev.Payload["body"] != "Is Tuesday ok?" || ev.Payload["sender_verified"] != false {
		t.Errorf("event = %+v", ev)
	}
	if got := store.settled["cmsg_1"]; got.Disposition != DispositionDelivered || got.MandateID != "mnd_live" {
		t.Errorf("settled = %+v", got)
	}
}

func TestStepsRunInOrderWhenNoJobIsActive(t *testing.T) {
	store := &fakeStore{
		queue: []storage.ConversationMessage{inboundMessage("hello", "")},
		conv:  storage.Conversation{ID: "cnv_1"},
		jobs:  []storage.ConversationJob{{MandateID: "mnd_done", Status: "completed"}},
		runs:  map[string]string{"mnd_done": "mnd_done/r2"},
	}
	var order []string
	pass := stepFunc(func(Message) (Outcome, bool, error) { order = append(order, "pass"); return Outcome{}, false, nil })
	reopen := stepFunc(func(Message) (Outcome, bool, error) {
		order = append(order, "reopen")
		return Outcome{Disposition: "reopened", MandateID: "mnd_done", Deliver: true}, true, nil
	})
	never := stepFunc(func(Message) (Outcome, bool, error) { order = append(order, "never"); return Outcome{}, true, nil })
	d := &fakeDeliverer{}
	newTestRouter(t, store, d, pass, reopen, never).Drain(context.Background())

	if len(order) != 2 || order[0] != "pass" || order[1] != "reopen" {
		t.Errorf("steps ran %v, want pass then reopen", order)
	}
	if len(d.events) != 1 || d.events[0].CorrelationKeys[0] != "task:mnd_done/r2" {
		t.Errorf("events = %+v, want delivery to the reopened run", d.events)
	}
	if got := store.settled["cmsg_1"]; got.Disposition != "reopened" || got.MandateID != "mnd_done" {
		t.Errorf("settled = %+v", got)
	}
}

func TestUnhandledWhenNothingTakesIt(t *testing.T) {
	store := &fakeStore{queue: []storage.ConversationMessage{inboundMessage("hello", "")}, conv: storage.Conversation{ID: "cnv_1"}}
	newTestRouter(t, store, &fakeDeliverer{}).Drain(context.Background())
	if got := store.settled["cmsg_1"]; got.Status != storage.RouteRouted || got.Disposition != DispositionUnhandled {
		t.Errorf("settled = %+v", got)
	}
}

func TestDeliveryFailureRetries(t *testing.T) {
	store := &fakeStore{
		queue: []storage.ConversationMessage{inboundMessage("hi", "")},
		conv:  storage.Conversation{ID: "cnv_1"},
		jobs:  []storage.ConversationJob{{MandateID: "mnd_live", Status: "working"}},
		runs:  map[string]string{"mnd_live": "mnd_live"},
	}
	newTestRouter(t, store, &fakeDeliverer{err: errors.New("db down")}).Drain(context.Background())
	got := store.settled["cmsg_1"]
	if got.Status != storage.RoutePending || got.NextAttemptAt == nil || !got.NextAttemptAt.After(now) {
		t.Errorf("settled = %+v, want a scheduled retry", got)
	}
}

func TestRetryGivesUp(t *testing.T) {
	out := retryOutcome(maxAttempts, errors.New("still down"), now)
	if out.Status != storage.RouteFailed {
		t.Errorf("after %d attempts status = %q, want failed", maxAttempts, out.Status)
	}
}

type fakeMedia struct{ fail bool }

func (f fakeMedia) Fetch(_ context.Context, url, _ string) ([]byte, string, error) {
	if f.fail {
		return nil, "", errors.New("expired")
	}
	return []byte("bytes of " + url), "image/jpeg", nil
}

// TestDeliveryCarriesMedia proves an MMS reaches the job with its
// attachments as artifacts, and that a failed download still delivers the
// text.
func TestDeliveryCarriesMedia(t *testing.T) {
	for name, tc := range map[string]struct {
		fail bool
		want int
	}{"downloaded": {want: 2}, "download failed": {fail: true, want: 0}} {
		t.Run(name, func(t *testing.T) {
			msg := inboundMessage("see photos", "")
			msg.Media = []byte(`[{"url":"https://m/1","content_type":"image/jpeg"},{"url":"https://m/2"}]`)
			store := &fakeStore{
				queue: []storage.ConversationMessage{msg}, conv: storage.Conversation{ID: "cnv_1"},
				jobs: []storage.ConversationJob{{MandateID: "mnd_live", Status: "working"}},
				runs: map[string]string{"mnd_live": "mnd_live"},
			}
			d := &fakeDeliverer{}
			r, err := New(Config{Store: store, Deliverer: d, Media: fakeMedia{fail: tc.fail}, Clock: fixedClock{now: now},
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			if err != nil {
				t.Fatal(err)
			}
			r.Drain(context.Background())
			if len(d.events) != 1 {
				t.Fatalf("delivered %d events, want the text regardless", len(d.events))
			}
			ev := d.events[0]
			if len(ev.Artifacts) != tc.want || ev.Payload["media_count"] != 2 {
				t.Errorf("artifacts = %d media_count = %v, want %d and 2", len(ev.Artifacts), ev.Payload["media_count"], tc.want)
			}
			for _, a := range ev.Artifacts {
				if err := a.Validate(); err != nil {
					t.Errorf("artifact invalid: %v", err)
				}
			}
		})
	}
}
