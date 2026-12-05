package threads

import (
	"context"
	"encoding/json"
	"time"
)

// A reply runs in the API process that accepted its message, and its text
// streams from that process's hub. A thread stream served by another API
// process used to see only saved snapshots, so a person watching from a second
// tab behind a different instance saw the reply appear whole at the end. The
// relay carries the reply's live events (text, status, reset, done, error) to
// every other API process, which publishes them into its own hub under its own
// stream positions. Saved state still travels the other way: a version bump
// wakes every stream to re-read the thread, so anything the relay drops (a
// reconnect, a full buffer, an event too large for one notification) is
// repaired by the next snapshot.

// Relay carries serialized reply events between processes. Satisfied in the
// composition root by a NOTIFY sender plus the process's wake hub.
type Relay interface {
	// Send publishes one payload to every process, this one included.
	Send(ctx context.Context, payload string) error
	// Subscribe delivers every payload any process sends, until cancel. fn must
	// not block.
	Subscribe(fn func(payload string)) (cancel func())
}

const (
	// relayBuffer bounds events waiting for the sender. A full buffer drops the
	// newest event rather than stall a reply; remote viewers catch up from the
	// next snapshot.
	relayBuffer = 1024
	// relayWindow is how long the sender gathers events into one notification.
	// It trades a little latency (well inside the stream's 1s target) for one
	// NOTIFY per window per process instead of one per text flush per reply.
	relayWindow = 100 * time.Millisecond
	// maxRelayPayload keeps a notification under Postgres's 8000-byte limit.
	maxRelayPayload  = 7800
	relaySendTimeout = 5 * time.Second
	// relayBarrierWait bounds how long saving a reply waits for its relayed
	// text to go out first; past it the save proceeds and remote readers may
	// see the snapshot a moment before the last text.
	relayBarrierWait = time.Second
)

// relayed reports whether an event of this type crosses processes. Snapshots
// ("thread") and narrated messages are saved state, which every stream already
// re-reads when the thread's version changes.
func relayed(eventType string) bool {
	switch eventType {
	case eventText, eventStatus, eventReset, eventDone, eventError:
		return true
	default:
		return false
	}
}

// relayItem is an event queued for the sender, or, with barrier set, a
// request to send everything queued before it and then close barrier.
type relayItem struct {
	threadID string
	event    Event
	barrier  chan struct{}
}

// relayBatch is one notification's payload.
type relayBatch struct {
	Boot   string         `json:"boot"`
	Events []relayMessage `json:"events"`
}

// relayMessage is one relayed event. Data is nil on an event too large to
// carry; the receiver then only ends the reply's catch-up buffer.
type relayMessage struct {
	Thread  string          `json:"thread"`
	Type    string          `json:"type"`
	Reply   string          `json:"reply,omitempty"`
	Version int64           `json:"version,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// enqueueRelay queues a locally published event. It is called with the hub
// locked, so it never blocks.
func (s *Service) enqueueRelay(threadID string, e Event) {
	select {
	case s.relayOut <- relayItem{threadID: threadID, event: e}:
	default:
		s.log.Warn("threads: relay buffer full; remote streams will catch up from the next snapshot", "thread_id", threadID)
	}
}

// flushRelay waits until every event this process queued so far has been
// sent. A reply calls it before saving its result: the save's version NOTIFY
// makes remote streams snapshot the thread, and text still waiting in the
// sender's window would otherwise reach them after the snapshot.
func (s *Service) flushRelay(ctx context.Context) {
	if s.relayOut == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, relayBarrierWait)
	defer cancel()
	done := make(chan struct{})
	select {
	case s.relayOut <- relayItem{barrier: done}:
	case <-ctx.Done():
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// runRelay sends queued events until stop closes. It gathers events for up to
// relayWindow, or until a barrier asks for everything now.
func (s *Service) runRelay(stop <-chan struct{}) {
	for {
		var first relayItem
		select {
		case <-stop:
			return
		case first = <-s.relayOut:
		}
		items := s.gatherRelay(stop, first)
		if items == nil {
			return
		}
		var events []relayItem
		var barriers []chan struct{}
		for _, it := range items {
			if it.barrier != nil {
				barriers = append(barriers, it.barrier)
				continue
			}
			events = append(events, it)
		}
		for _, payload := range s.relayPayloads(events) {
			ctx, cancel := context.WithTimeout(context.Background(), relaySendTimeout)
			if err := s.deps.Relay.Send(ctx, payload); err != nil {
				s.log.Warn("threads: relay reply events", "error", err)
			}
			cancel()
		}
		for _, b := range barriers {
			close(b)
		}
	}
}

// gatherRelay collects items after first until the window ends or a barrier
// arrives. It returns nil when stop closes.
func (s *Service) gatherRelay(stop <-chan struct{}, first relayItem) []relayItem {
	items := []relayItem{first}
	if first.barrier != nil {
		return items
	}
	window := time.NewTimer(relayWindow)
	defer window.Stop()
	for {
		select {
		case <-stop:
			return nil
		case it := <-s.relayOut:
			items = append(items, it)
			if it.barrier != nil {
				return items
			}
		case <-window.C:
			return items
		}
	}
}

// relayPayloads merges consecutive text deltas of one reply and packs the
// events, in order, into as few notifications as fit.
func (s *Service) relayPayloads(items []relayItem) []string {
	var msgs []relayMessage
	var pendingText *textDelta
	var pendingThread string
	flushText := func() {
		if pendingText == nil {
			return
		}
		data, _ := json.Marshal(*pendingText)
		msgs = append(msgs, relayMessage{Thread: pendingThread, Type: eventText, Reply: pendingText.ReplyID, Data: data})
		pendingText = nil
	}
	for _, it := range items {
		if d, ok := it.event.Data.(textDelta); ok && it.event.Type == eventText {
			if pendingText != nil && pendingThread == it.threadID && pendingText.ReplyID == d.ReplyID {
				pendingText.Delta += d.Delta
				continue
			}
			flushText()
			merged := d
			pendingText, pendingThread = &merged, it.threadID
			continue
		}
		flushText()
		data, err := json.Marshal(it.event.Data)
		if err != nil || len(data) > maxRelayPayload/2 {
			// Too large to carry (a done event holds the whole thread): send the
			// end without its data. The receiver's snapshot shows the result.
			data = nil
		}
		msgs = append(msgs, relayMessage{
			Thread: it.threadID, Type: it.event.Type, Reply: it.event.replyID,
			Version: it.event.version, Data: data,
		})
	}
	flushText()

	var out []string
	batch := relayBatch{Boot: s.boot}
	emit := func() {
		if len(batch.Events) == 0 {
			return
		}
		b, _ := json.Marshal(batch)
		out = append(out, string(b))
		batch.Events = nil
	}
	size := 0
	for _, m := range msgs {
		b, _ := json.Marshal(m)
		if len(b) > maxRelayPayload-64 {
			// A merged text run can outgrow one notification; cut it back to its
			// end marker rather than lose ordering.
			m.Data = nil
			b, _ = json.Marshal(m)
		}
		if size+len(b) > maxRelayPayload-64 {
			emit()
			size = 0
		}
		batch.Events = append(batch.Events, m)
		size += len(b) + 1
	}
	emit()
	return out
}

// receiveRelay publishes another process's reply events into this process's
// hub. Events this process sent are skipped: its hub already has them.
func (s *Service) receiveRelay(payload string) {
	var batch relayBatch
	if err := json.Unmarshal([]byte(payload), &batch); err != nil || batch.Boot == s.boot {
		return
	}
	for _, m := range batch.Events {
		e := Event{Type: m.Type, replyID: m.Reply, version: m.Version, remote: true}
		if m.Data != nil {
			e.Data = decodeRelayData(m.Type, m.Data)
		}
		s.hub.publishRemote(m.Thread, e)
	}
}

// decodeRelayData restores the typed payload for the events the hub reads
// (text and status feed a late reader's catch-up); the rest stay raw JSON,
// which the stream writes out unchanged.
func decodeRelayData(eventType string, raw json.RawMessage) any {
	switch eventType {
	case eventText:
		var d textDelta
		if json.Unmarshal(raw, &d) == nil {
			return d
		}
	case eventStatus:
		var d replyStatus
		if json.Unmarshal(raw, &d) == nil {
			return d
		}
	}
	return raw
}
