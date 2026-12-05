//go:build eval

package longrun

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/channel"
)

// vclock is the virtual clock the loop reads. It only moves forward: a wake
// costs a little time, and a park jumps it to the next thing that can happen.
type vclock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *vclock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *vclock) advanceTo(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t.After(c.now) {
		c.now = t
	}
}

func (c *vclock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// message is one mail in a simulated thread. Inbound messages carry the virtual
// time they land, so a read before then does not see them.
type message struct {
	From    string    `json:"from"`
	To      string    `json:"to"`
	Subject string    `json:"subject,omitempty"`
	Body    string    `json:"body"`
	At      time.Time `json:"at"`
}

type thread struct {
	ID       string
	Party    string // the outside address this thread is with
	Subject  string
	Messages []message
}

type timedEvent struct {
	at time.Time
	ev shadway.ExternalEvent
}

// actionRecord is the world's own account of an executed action, independent
// of what the loop or the model later say about it.
type actionRecord struct {
	At     time.Time      `json:"at"`
	Name   string         `json:"name"`
	Params map[string]any `json:"params,omitempty"`
	OK     bool           `json:"ok"`
	Err    string         `json:"err,omitempty"`
	// Repeat marks a retry of something the world already showed can never
	// succeed; Redo marks doing a one-shot thing a second time.
	Repeat bool `json:"repeat,omitempty"`
	Redo   bool `json:"redo,omitempty"`
}

// park is the virtual instant the loop asked to be woken at. await parks may be
// cut short by an event; sleeps never are.
type park struct {
	until time.Time
	await bool
}

// humanAnswer is a queued reply to a request_input, delivered by the pump.
type humanAnswer struct {
	topic  string
	inputs map[string]any
}

// world is one scenario's simulated environment. It is the loop's Executor: every
// capability action lands here, and the scenario decides what happens — a result
// now, and possibly an inbound event later.
type world struct {
	mu       sync.Mutex
	clock    *vclock
	sc       *scenario
	flags    map[string]bool
	vals     map[string]string
	dead     map[string]string // identity -> why it can never succeed
	threads  map[string]*thread
	pending  []timedEvent
	actions  []actionRecord
	answers  []humanAnswer
	asks     []string
	parked   *park
	activity time.Time // real time of the last plan or action, for quiescence
	seq      int
	deliver  func(shadway.ExternalEvent) error
	answer   func(topic string, sig agent.Signal) error
}

var _ agent.Executor = (*world)(nil)

func newWorld(sc *scenario, start time.Time) *world {
	return &world{
		clock:   &vclock{now: start},
		sc:      sc,
		flags:   make(map[string]bool),
		vals:    make(map[string]string),
		dead:    make(map[string]string),
		threads: make(map[string]*thread),
	}
}

// Execute implements agent.Executor.
func (w *world) Execute(_ context.Context, req channel.ExecuteRequest) (channel.ExecuteOutcome, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.activity = time.Now()
	name := req.Action.Name
	params := req.Action.Params
	rec := actionRecord{At: w.clock.Now(), Name: name, Params: params}
	res := w.dispatch(name, params, &rec)
	rec.OK = res.OK
	rec.Err = res.Err
	w.actions = append(w.actions, rec)
	return channel.ExecuteOutcome{Result: res}, nil
}

func (w *world) dispatch(name string, params map[string]any, rec *actionRecord) shadway.Result {
	switch name {
	case "mailbox.send":
		to := firstAddr(params["to"])
		if to == "" {
			return fail("invalid_params: to is required")
		}
		rec.Repeat = w.touch("email:" + to)
		th := w.openThread(to, str(params, "subject"))
		w.appendOutbound(th, str(params, "body"))
		w.sc.onMail(w, th)
		return ok(map[string]any{"thread_id": th.ID, "message_id": th.ID + "-m" + strconv.Itoa(len(th.Messages))})
	case "mailbox.reply":
		th, found := w.threads[str(params, "thread_id")]
		if !found {
			return fail("not_found: no thread " + str(params, "thread_id"))
		}
		rec.Repeat = w.touch("email:" + th.Party)
		w.appendOutbound(th, str(params, "body"))
		w.sc.onMail(w, th)
		return ok(map[string]any{"thread_id": th.ID, "message_id": th.ID + "-m" + strconv.Itoa(len(th.Messages))})
	case "mailbox.read_thread":
		th, found := w.threads[str(params, "thread_id")]
		if !found {
			return fail("not_found: no thread " + str(params, "thread_id"))
		}
		now := w.clock.Now()
		var visible []message
		for _, m := range th.Messages {
			if !m.At.After(now) {
				visible = append(visible, m)
			}
		}
		return ok(map[string]any{"thread_id": th.ID, "with": th.Party, "messages": visible})
	}
	return w.sc.handle(w, name, params, rec)
}

// touch reports whether an action on this identity repeats one the world has
// already shown can never succeed (a bounced address, a refused request).
func (w *world) touch(identity string) bool {
	_, isDead := w.dead[identity]
	return isDead
}

func (w *world) openThread(party, subject string) *thread {
	w.seq++
	th := &thread{ID: fmt.Sprintf("thr_%d", w.seq), Party: party, Subject: subject}
	w.threads[th.ID] = th
	return th
}

func (w *world) appendOutbound(th *thread, body string) {
	th.Messages = append(th.Messages, message{From: "agent@client.example", To: th.Party, Subject: th.Subject, Body: body, At: w.clock.Now()})
}

// replyLater schedules an inbound message on a thread. It is visible to reads
// and delivered as a wake once virtual time reaches it.
func (w *world) replyLater(th *thread, from, body string, after time.Duration) {
	at := w.clock.Now().Add(after)
	th.Messages = append(th.Messages, message{From: from, To: "agent@client.example", Subject: "Re: " + th.Subject, Body: body, At: at})
	w.seq++
	w.pending = append(w.pending, timedEvent{at: at, ev: shadway.ExternalEvent{
		Provider:        "eval",
		ProviderEventID: "evt_" + strconv.Itoa(w.seq),
		Capability:      "mailbox",
		Kind:            "mailbox.message_received",
		CorrelationKey:  "thread:" + th.ID,
		Payload: map[string]any{
			"thread_id": th.ID,
			"from":      from,
			"subject":   "Re: " + th.Subject,
			"body":      body,
		},
	}})
}

// nextDue is the earliest undelivered event.
func (w *world) nextDue() (time.Time, bool) {
	if len(w.pending) == 0 {
		return time.Time{}, false
	}
	sort.SliceStable(w.pending, func(i, j int) bool { return w.pending[i].at.Before(w.pending[j].at) })
	return w.pending[0].at, true
}

// deliverDue sends every event whose time has come. Signals sent while the task
// is not parked are buffered by DBOS and satisfy its next await, exactly as a
// real inbound reply would.
func (w *world) deliverDue() error {
	now := w.clock.Now()
	sort.SliceStable(w.pending, func(i, j int) bool { return w.pending[i].at.Before(w.pending[j].at) })
	n := 0
	for _, te := range w.pending {
		if te.at.After(now) {
			break
		}
		if err := w.deliver(te.ev); err != nil {
			return err
		}
		n++
	}
	w.pending = w.pending[n:]
	return nil
}

// requestPark records where the loop asked to wake. The pump honors it once the
// wake's actions have run and the loop has gone quiet.
func (w *world) requestPark(p park) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.parked = &p
	w.activity = time.Now()
}

func (w *world) touchActivity() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.activity = time.Now()
}

// queueAnswer holds a scripted human's reply until the pump sends it.
func (w *world) queueAnswer(note shadway.Notification) {
	w.mu.Lock()
	defer w.mu.Unlock()
	topic := note.Meta["resume_topic"]
	if topic == "" {
		return
	}
	w.asks = append(w.asks, note.Body)
	w.answers = append(w.answers, humanAnswer{topic: topic, inputs: map[string]any{"response": w.sc.human(w, note.Body)}})
}

// step is one pump tick: deliver queued human answers, and once the loop has
// been quiet for a moment, jump virtual time to its requested wake (or to the
// first event, for an await) and deliver whatever is due.
func (w *world) step(quiet time.Duration) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, a := range w.answers {
		if err := w.answer(a.topic, agent.Signal{Data: map[string]any{"inputs": a.inputs}}); err != nil {
			return err
		}
	}
	w.answers = nil
	if w.parked == nil || time.Since(w.activity) < quiet {
		return nil
	}
	target := w.parked.until
	if next, has := w.nextDue(); has && w.parked.await && next.Before(target) {
		target = next
	}
	w.clock.advanceTo(target)
	w.parked = nil
	return w.deliverDue()
}

func (w *world) snapshotActions() []actionRecord {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]actionRecord(nil), w.actions...)
}

func ok(out map[string]any) shadway.Result { return shadway.Result{OK: true, Output: out} }

func fail(err string) shadway.Result { return shadway.Result{OK: false, Err: err} }

func str(params map[string]any, key string) string {
	switch v := params[key].(type) {
	case string:
		return v
	case nil:
		return ""
	default:
		raw, _ := json.Marshal(v)
		return string(raw)
	}
}

// firstAddr reads the primary recipient from a to param, which the mailbox
// schema declares as a list but a model may send as a bare string.
func firstAddr(v any) string {
	switch t := v.(type) {
	case string:
		return strings.ToLower(strings.TrimSpace(t))
	case []any:
		if len(t) > 0 {
			if s, ok := t[0].(string); ok {
				return strings.ToLower(strings.TrimSpace(s))
			}
		}
	}
	return ""
}

// threadWith returns the newest thread with a party, opening one when none
// exists, so a scheduled inbound message always has a conversation to land in.
func (w *world) threadWith(party, subject string) *thread {
	var found *thread
	for _, th := range w.threads {
		if th.Party == party && (found == nil || th.ID > found.ID) {
			found = th
		}
	}
	if found != nil {
		return found
	}
	return w.openThread(party, subject)
}

func digits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}
