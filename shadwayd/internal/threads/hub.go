package threads

import (
	"strconv"
	"strings"
	"sync"
	"time"
)

// Stream event types, as the contract names them.
const (
	eventThread  = "thread"
	eventText    = "text"
	eventStatus  = "status"
	eventReset   = "reset"
	eventMessage = "message"
	eventDone    = "done"
	eventError   = "error"
)

const (
	// subscriberBuffer is how far a stream may fall behind before it is cut
	// off. A cut stream reconnects with Last-Event-ID and resumes from the
	// thread's history, so a slow reader costs itself a reconnect, never the
	// reply or other readers.
	subscriberBuffer = 256
	// threadHistory is how many recent events a thread keeps for resume. A
	// resume point older than that falls back to a fresh snapshot.
	threadHistory = 1024
	// idleHubTTL is how long a thread with no reply and no reader keeps its
	// history, which is the window a dropped connection has to resume.
	idleHubTTL = 2 * time.Minute
)

// Event is one thread stream event.
type Event struct {
	// ID is "<boot>.<n>": n orders events within this process, and the boot
	// prefix makes an ID from another process (or an earlier life of this
	// one) unresumable rather than wrongly resumable.
	ID   string
	Type string
	Data any

	seq     uint64
	replyID string
	// version is the thread version the event reflects, zero when it does
	// not reflect a saved change (a text delta, say).
	version int64
	// remote marks an event another process published and relayed here. It
	// is never relayed again.
	remote bool
}

// final reports whether e ends the reply replyID.
func (e Event) final(replyID string) bool {
	return (e.Type == eventDone || e.Type == eventError) && e.replyID == replyID
}

// hub fans each thread's events out to its open streams and remembers enough
// to serve a late or reconnecting reader: the text of the reply in progress
// and a bounded history of recent events.
type hub struct {
	boot string
	now  func() time.Time
	// relay, when set, receives every locally published event that crosses
	// processes. It runs with the hub locked and must not block.
	relay func(threadID string, e Event)

	mu      sync.Mutex
	seq     uint64
	threads map[string]*threadHub
}

type threadHub struct {
	subs  map[*subscription]struct{}
	reply *replyBuffer
	// remote is the text so far of a reply another process is running, kept
	// from relayed events so a reader joining here mid-reply gets catch-up.
	// It is never consulted for "is this reply running here".
	remote   *replyBuffer
	remoteAt time.Time
	// history holds recent events oldest first; evicted is the sequence of the
	// newest event dropped from it, below which resume is impossible.
	history []Event
	evicted uint64
	touched time.Time
}

// replyBuffer is the reply this process is running for a thread and what it
// has said so far, which a reader joining mid-reply receives as catch-up.
type replyBuffer struct {
	id     string
	text   strings.Builder
	status string
}

// subscription is one stream's view of a thread.
type subscription struct {
	hub      *hub
	threadID string
	ch       chan Event
	closed   bool
}

func newHub(boot string, now func() time.Time) *hub {
	return &hub{boot: boot, now: now, threads: make(map[string]*threadHub)}
}

// Events delivers the thread's events in order. The channel closes when the
// subscription is closed or falls too far behind.
func (s *subscription) Events() <-chan Event { return s.ch }

// Close ends the subscription. Safe to call more than once.
func (s *subscription) Close() {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	s.hub.dropLocked(s)
}

func (h *hub) thread(threadID string) *threadHub {
	t, ok := h.threads[threadID]
	if !ok {
		t = &threadHub{subs: make(map[*subscription]struct{})}
		h.threads[threadID] = t
	}
	t.touched = h.now()
	return t
}

// begin records that this process runs replyID for the thread. The caller
// does it before committing the row that names the reply, so a resend racing
// the commit on this process finds the reply running instead of stale.
func (h *hub) begin(threadID, replyID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.thread(threadID).reply = &replyBuffer{id: replyID}
}

// running reports whether this process runs replyID for the thread.
func (h *hub) running(threadID, replyID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	t, ok := h.threads[threadID]
	return ok && t.reply != nil && t.reply.id == replyID
}

// abort forgets a reply that never started, such as when its row failed to
// commit.
func (h *hub) abort(threadID, replyID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t, ok := h.threads[threadID]; ok && t.reply != nil && t.reply.id == replyID {
		t.reply = nil
	}
}

// publish assigns e its ID and delivers it to every stream on the thread.
func (h *hub) publish(threadID string, e Event) Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.publishLocked(threadID, e)
}

// finish publishes the reply's final event and forgets the reply in one step,
// so a reader sees either the reply's buffer or its end, never neither.
func (h *hub) finish(threadID, replyID string, e Event) Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	e = h.publishLocked(threadID, e)
	if t := h.threads[threadID]; t.reply != nil && t.reply.id == replyID {
		t.reply = nil
	}
	return e
}

func (h *hub) publishLocked(threadID string, e Event) Event {
	t := h.thread(threadID)
	if r := t.reply; r != nil && r.id == e.replyID {
		r.apply(e)
	}
	e = h.appendLocked(t, e)
	if h.relay != nil && !e.remote && relayed(e.Type) {
		h.relay(threadID, e)
	}
	return e
}

// publishRemote publishes an event relayed from the process running the
// reply. It keeps that reply's catch-up text, and an end without data (too
// large to relay) only ends the catch-up: the saved snapshot follows.
func (h *hub) publishRemote(threadID string, e Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.thread(threadID)
	switch e.Type {
	case eventDone, eventError:
		if t.remote != nil && t.remote.id == e.replyID {
			t.remote = nil
		}
	default:
		if t.remote == nil || t.remote.id != e.replyID {
			t.remote = &replyBuffer{id: e.replyID}
		}
		t.remote.apply(e)
		t.remoteAt = h.now()
	}
	if e.Data == nil {
		return
	}
	h.appendLocked(t, e)
}

// apply folds a reply event into the reply's catch-up state.
func (r *replyBuffer) apply(e Event) {
	switch e.Type {
	case eventText:
		if d, ok := e.Data.(textDelta); ok {
			r.text.WriteString(d.Delta)
		}
	case eventStatus:
		if d, ok := e.Data.(replyStatus); ok {
			r.status = d.Status
		}
	case eventReset:
		r.text.Reset()
		r.status = ""
	}
}

// appendLocked assigns e this process's next position, records it in the
// thread's history and delivers it to every stream on the thread.
func (h *hub) appendLocked(t *threadHub, e Event) Event {
	h.seq++
	e.seq = h.seq
	e.ID = h.boot + "." + strconv.FormatUint(h.seq, 10)
	t.history = append(t.history, e)
	// Trim in batches so a long reply does not copy the history per delta.
	if len(t.history) > 2*threadHistory {
		over := len(t.history) - threadHistory
		t.evicted = t.history[over-1].seq
		t.history = append(t.history[:0:0], t.history[over:]...)
	}
	for s := range t.subs {
		select {
		case s.ch <- e:
		default:
			// Too far behind: end this stream so it resumes from history
			// rather than holding the publisher.
			h.dropLocked(s)
		}
	}
	return e
}

// subscribe opens a stream on the thread. When lastEventID names a point this
// process still has history after, replay holds the events since then and
// resumed is true. Otherwise the caller sends a fresh snapshot, followed by
// catchUp: the text so far of a reply in progress. position is the stream
// position the snapshot stands for.
func (h *hub) subscribe(threadID, lastEventID string) (sub *subscription, position string, replay []Event, resumed bool, catchUp []Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	t := h.thread(threadID)
	sub = &subscription{hub: h, threadID: threadID, ch: make(chan Event, subscriberBuffer)}
	t.subs[sub] = struct{}{}
	position = h.boot + "." + strconv.FormatUint(h.seq, 10)

	if after, ok := h.resumePoint(lastEventID); ok && after >= t.evicted {
		for _, e := range t.history {
			if e.seq > after {
				replay = append(replay, e)
			}
		}
		return sub, position, replay, true, nil
	}
	r := t.reply
	if r == nil {
		r = t.remote
	}
	if r != nil {
		if r.status != "" && r.text.Len() == 0 {
			catchUp = append(catchUp, Event{ID: position, Type: eventStatus, Data: replyStatus{ReplyID: r.id, Status: r.status}, replyID: r.id})
		}
		if r.text.Len() > 0 {
			catchUp = append(catchUp, Event{ID: position, Type: eventText, Data: textDelta{ReplyID: r.id, Delta: r.text.String()}, replyID: r.id})
		}
	}
	return sub, position, nil, false, catchUp
}

// position is the stream position of everything published so far, for an
// event that stands for current state rather than a published change.
func (h *hub) position() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.boot + "." + strconv.FormatUint(h.seq, 10)
}

// resumePoint parses a Last-Event-ID this process issued.
func (h *hub) resumePoint(id string) (uint64, bool) {
	boot, n, ok := strings.Cut(id, ".")
	if !ok || boot != h.boot {
		return 0, false
	}
	seq, err := strconv.ParseUint(n, 10, 64)
	if err != nil || seq > h.seq {
		return 0, false
	}
	return seq, true
}

func (h *hub) dropLocked(s *subscription) {
	if s.closed {
		return
	}
	s.closed = true
	close(s.ch)
	if t, ok := h.threads[s.threadID]; ok {
		delete(t.subs, s)
		t.touched = h.now()
	}
}

// sweep forgets threads with no reply and no reader for idleHubTTL.
func (h *hub) sweep() {
	h.mu.Lock()
	defer h.mu.Unlock()
	cutoff := h.now().Add(-idleHubTTL)
	for id, t := range h.threads {
		// A relayed reply whose end never arrived (its process died) stops
		// feeding catch-up once it has been quiet this long.
		if t.remote != nil && t.remoteAt.Before(cutoff) {
			t.remote = nil
		}
		if t.reply == nil && t.remote == nil && len(t.subs) == 0 && t.touched.Before(cutoff) {
			delete(h.threads, id)
		}
	}
}

// closeAll ends every open subscription, for shutdown.
func (h *hub) closeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, t := range h.threads {
		for s := range t.subs {
			h.dropLocked(s)
		}
	}
}
