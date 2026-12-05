package threads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

const (
	// narrationBatch is how many due threads one pass considers.
	narrationBatch = 64
	// narrationPage is how many events one read returns while catching up.
	narrationPage = 100
	// narrationWorkers bounds concurrent narrations per process; each one
	// waits on the model, not on CPU or the database.
	narrationWorkers = 4
	// narrationTimeout bounds one narration, model call included.
	narrationTimeout = 45 * time.Second
)

// narrator tells each thread what its job did, whether or not anyone has the
// thread open. One runs per process. Processes share the work through a lease
// on the thread row, and a narration's write is guarded on the sequence it
// started from, so two processes never both narrate the same events.
type narrator struct {
	s *Service
	// pending debounces each due thread: a burst of events becomes one
	// narration once it has been quiet for NarrationQuiet, or NarrationMax
	// after it began, whichever comes first.
	pending  map[string]*pendingNarration
	slots    chan struct{}
	inflight sync.Map
	work     sync.WaitGroup
	// due lists threads with events to narrate; tests narrow it to their own.
	due func(ctx context.Context, limit int32) ([]storage.DueNarration, error)
}

type pendingNarration struct {
	first   time.Time
	changed time.Time
	head    int64
}

func newNarrator(s *Service) *narrator {
	return &narrator{
		s: s, pending: make(map[string]*pendingNarration), slots: make(chan struct{}, narrationWorkers),
		due: s.deps.Store.DueThreadNarrations,
	}
}

// run polls until stop closes, then waits for narrations in progress.
func (n *narrator) run(stop <-chan struct{}) {
	defer n.work.Wait()
	ticker := time.NewTicker(n.s.limits.NarrationPoll)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			n.pass()
		}
	}
}

// pass reads the due threads once and starts the narrations whose events have
// settled. The read and every claim are short statements; no connection is
// held while a model writes.
func (n *narrator) pass() {
	if !n.s.gate.Open() {
		return
	}
	ctx, cancel := context.WithTimeout(n.s.root, 5*time.Second)
	due, err := n.due(ctx, narrationBatch)
	cancel()
	if err != nil {
		if n.s.root.Err() == nil {
			n.s.log.Warn("threads: list due narrations", "error", err)
		}
		return
	}
	now := n.s.now()
	seen := make(map[string]bool, len(due))
	for _, d := range due {
		seen[d.ThreadID] = true
		if _, busy := n.inflight.Load(d.ThreadID); busy {
			continue
		}
		p, ok := n.pending[d.ThreadID]
		if !ok {
			p = &pendingNarration{first: now, changed: now, head: d.Head}
			n.pending[d.ThreadID] = p
		} else if p.head != d.Head {
			p.head, p.changed = d.Head, now
		}
		if now.Sub(p.changed) < n.s.limits.NarrationQuiet && now.Sub(p.first) < n.s.limits.NarrationMax {
			continue
		}
		select {
		case n.slots <- struct{}{}:
		default:
			continue // every worker is busy; the thread stays due for the next pass
		}
		delete(n.pending, d.ThreadID)
		n.inflight.Store(d.ThreadID, struct{}{})
		n.work.Add(1)
		go func(d storage.DueNarration) {
			defer n.work.Done()
			defer func() { <-n.slots }()
			defer n.inflight.Delete(d.ThreadID)
			if err := n.s.narrate(d); err != nil && n.s.root.Err() == nil {
				n.s.log.Warn("threads: narration failed", "thread_id", d.ThreadID, "mandate_id", d.MandateID, "error", err)
			}
		}(d)
	}
	// A thread no longer due was narrated elsewhere; forget its timer.
	for id := range n.pending {
		if !seen[id] {
			delete(n.pending, id)
		}
	}
}

// narrate tells one thread what happened in its job from its narrated
// sequence up to d.Head, if any of it matters to the person.
func (s *Service) narrate(d storage.DueNarration) error {
	ctx, cancel := context.WithTimeout(s.root, narrationTimeout)
	defer cancel()
	won, err := s.deps.Store.ClaimThreadNarration(ctx, d.ThreadID, d.NarratedSeq, s.limits.NarrationLease)
	if err != nil || !won {
		return err
	}
	thread, messages, err := s.deps.Store.GetThread(ctx, d.Scope, d.ThreadID)
	if err != nil {
		return err
	}
	if thread.WatchMandateID == nil || *thread.WatchMandateID != d.MandateID || thread.NarratedSeq != d.NarratedSeq {
		return nil
	}
	events, err := s.eventsThrough(ctx, d)
	if err != nil {
		return err
	}
	// A completion always reaches the model with what was said before, so it
	// can confirm that (and say SKIP) or correct it. Dropping it here once a
	// narration existed left a wrong earlier message standing as the result.
	changes, status := meaningfulChanges(events)
	// The header follows the job even when nothing is worth saying: a new
	// digest bumps the thread's version, which every open stream re-reads.
	job, digest, err := s.jobView(ctx, d.Scope.OrgID, d.Scope.Mode, d.MandateID)
	if err != nil {
		return err
	}
	if terminal(status) {
		// A finished job's result is what each step found: the same results
		// its details show, so what it's told and what it shows agree.
		changes = append(changes, stepResults(job)...)
	}
	text := ""
	if len(changes) > 0 {
		draft, err := decodeDraft(thread.Draft)
		if err != nil {
			return err
		}
		input := NarrationInput{
			ThreadID: d.ThreadID, Title: thread.Title, Objective: draft.Objective, Status: status,
			Previous: lastNarration(messages), Changes: changes,
		}
		// A reply that states something its input doesn't back gets one more
		// try, then nothing is posted: a narration is never worth a claim
		// nothing backs, and retrying forever would stall the thread's later
		// narrations behind this one.
		for attempt := 0; ; attempt++ {
			text, err = s.deps.Model.Narrate(ctx, input)
			if err == nil {
				break
			}
			if !errors.Is(err, ErrInvalidReply) {
				// The claim lapses on its own, and the next claim retries.
				return err
			}
			if attempt == 1 {
				text = ""
				break
			}
		}
		if text == narrateSkip {
			text = ""
		}
	}
	return s.finishNarration(d, text, digest, terminal(status))
}

// stepResults lists each closed step's result, for a finished job's
// narration.
func stepResults(job *gen.ThreadJob) []string {
	if job == nil {
		return nil
	}
	var out []string
	for _, it := range job.Items {
		if it.Summary == nil || strings.TrimSpace(*it.Summary) == "" {
			continue
		}
		out = append(out, fmt.Sprintf("Step %q: %s", it.Title, *it.Summary))
	}
	return out
}

// eventsThrough reads the mandate's events after the narrated sequence, page
// by page, up to the head the narration covers. The bookmark is the event
// sequence, which only goes up, so a long backlog is read in full.
func (s *Service) eventsThrough(ctx context.Context, d storage.DueNarration) ([]runtimeEvent, error) {
	var out []runtimeEvent
	after := d.NarratedSeq
	for after < d.Head {
		page, err := s.deps.Events.MandateEventsAfter(ctx, d.Scope.OrgID, d.Scope.Mode, d.MandateID, after, narrationPage)
		if err != nil {
			return nil, err
		}
		for _, event := range page {
			if event.Sequence > d.Head {
				return out, nil
			}
			// A stored event's data is the public payload verbatim, so it
			// decodes straight into the fields narration reads.
			e := runtimeEvent{ID: event.ID, Type: event.Type, Sequence: event.Sequence}
			if err := json.Unmarshal(event.Data, &e.Data); err != nil {
				return nil, fmt.Errorf("threads: decode event %s: %w", event.ID, err)
			}
			out = append(out, e)
			after = event.Sequence
		}
		if len(page) < narrationPage {
			break
		}
	}
	return out, nil
}

// finishNarration records the narration and moves the bookmark, guarded on
// the sequence the narration started from. While a reply runs it steps aside
// and lets the claim go: the reply and the narration would otherwise
// interleave, and the events stay due for the next pass.
func (s *Service) finishNarration(d storage.DueNarration, text, jobDigest string, finished bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.root), 5*time.Second)
	defer cancel()
	var (
		added   *Event
		changed bool
	)
	err := s.deps.Store.UpdateThread(ctx, d.Scope, d.ThreadID, func(tx *storage.ThreadTx) error {
		t := tx.Thread()
		if t.NarratedSeq != d.NarratedSeq || t.WatchMandateID == nil || *t.WatchMandateID != d.MandateID {
			return nil
		}
		t.NarrationClaimedUntil = nil
		if replyRunning(t) {
			return tx.Save(t)
		}
		now := s.now()
		if text != "" {
			m, err := tx.Append(storage.ThreadMessage{
				ID: ids.Derived("msg", d.MandateID, int(d.Head)), Role: "assistant", Kind: "update", Body: text, CreatedAt: now,
			})
			if errors.Is(err, storage.ErrProtectedContent) {
				// A narration the boundary refuses is dropped, not retried:
				// the same events would produce the same refusal.
				s.log.Warn("threads: narration withheld by the protected-data boundary", "thread_id", d.ThreadID)
			} else if err != nil {
				return err
			} else {
				t.Narrations++
				t.Version++
				t.UpdatedAt = now
				added = &Event{Type: eventMessage, version: t.Version, Data: messageAdded{Message: messageView(m), Revision: t.Revision}}
			}
		}
		if jobDigest != "" && (t.JobDigest == nil || *t.JobDigest != jobDigest) {
			t.JobDigest = &jobDigest
			if added == nil {
				t.Version++
				t.UpdatedAt = now
			}
			changed = true
		}
		t.NarratedSeq = d.Head
		// Once the job has ended and its end is narrated, nothing more comes;
		// dropping the watch keeps the narrator's scan to live jobs.
		if finished {
			t.WatchMandateID = nil
		}
		return tx.Save(t)
	})
	if err != nil {
		return err
	}
	if added != nil {
		s.hub.publish(d.ThreadID, *added)
	}
	if changed {
		// Streams here hear it from the hub; streams elsewhere re-read on
		// the version bump.
		if view, version, err := s.get(ctx, d.Scope, d.ThreadID); err == nil {
			s.hub.publish(d.ThreadID, Event{Type: eventThread, Data: view, version: version})
		}
	}
	return nil
}

// terminal reports whether a mandate status is final.
func terminal(status string) bool {
	switch status {
	case "completed", "canceled", "failed", "expired":
		return true
	}
	return false
}

// lastNarration is what Shadway last said, so a narration does not repeat it.
func lastNarration(messages []storage.ThreadMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "assistant" {
			return messages[i].Body
		}
	}
	return ""
}
