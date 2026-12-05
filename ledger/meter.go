package ledger

import (
	"sort"
	"time"
)

// Default metering policy. A gap longer than DefaultIdleGap between two recorded
// actions is read as "the agent was parked on a durable Sleep or Await," not
// working, and is not billed. DefaultMinSession is the floor for any single burst
// of activity, so instantaneous work still meters as real time rather than zero.
const (
	DefaultIdleGap    = 5 * time.Minute
	DefaultMinSession = 1 * time.Minute
)

// Meter turns a task's ledger entries into billable active time.
//
// The problem it exists to solve: a long-lived task spends almost all of its
// life asleep or awaiting a human. Billing by wall clock — which can be weeks —
// would be both absurd and dishonest. So we bill only for the time the agent was
// actually working, derived from when actions were recorded.
//
// The model is activity SESSIONS: entries are grouped into maximal runs where no
// gap between consecutive entries exceeds [Meter.IdleGap]. A longer gap ends a
// session (the task was idle between them) and that span is excluded. Each
// session bills its own span — its last entry's time minus its first — floored at
// [Meter.MinSession] so a lone action, or a burst of near-simultaneous ones, is
// still counted as real work.
//
// The zero value is usable: a non-positive IdleGap or MinSession falls back to the
// package defaults, so Meter{} meters sensibly. Set the fields to choose a policy.
type Meter struct {
	// IdleGap: a gap between consecutive entries longer than this splits the
	// timeline into separate sessions. Non-positive uses [DefaultIdleGap].
	IdleGap time.Duration
	// MinSession: the minimum billable time for one session. Non-positive uses
	// [DefaultMinSession].
	MinSession time.Duration
}

// Session is one contiguous run of activity — the unit of billing. Exported so a
// caller can itemize a bill or show a work timeline, not just read a total.
type Session struct {
	Start   time.Time // time of the session's first entry
	End     time.Time // time of the session's last entry
	Entries int       // number of ledger entries in the session
	// Billable is the metered time for this session: max(End-Start, MinSession).
	Billable time.Duration
}

// Active is the total billable time across a task's entries — the number a bill is
// computed from. It is the sum of every session's Billable time.
func (m Meter) Active(entries []Entry) time.Duration {
	var total time.Duration
	for _, s := range m.Sessions(entries) {
		total += s.Billable
	}
	return total
}

// Sessions decomposes entries into billable activity sessions, in time order. It
// is a pure function: it copies and sorts its input (entries usually arrive in
// chronological Seq order, but sorting defensively means an unsorted slice still
// meters correctly) and never mutates the caller's slice.
func (m Meter) Sessions(entries []Entry) []Session {
	if len(entries) == 0 {
		return nil
	}
	idleGap, minSession := m.idleGap(), m.minSession()

	sorted := make([]Entry, len(entries))
	copy(sorted, entries)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].At.Before(sorted[j].At) })

	var sessions []Session
	start := sorted[0].At
	prev := sorted[0].At
	count := 1

	closeSession := func(end time.Time, n int) {
		billable := max(end.Sub(start), minSession)
		sessions = append(sessions, Session{Start: start, End: end, Entries: n, Billable: billable})
	}

	for i := 1; i < len(sorted); i++ {
		at := sorted[i].At
		if at.Sub(prev) > idleGap {
			// The agent was idle across this gap: end the current session and start a
			// fresh one at this entry.
			closeSession(prev, count)
			start = at
			count = 0
		}
		prev = at
		count++
	}
	closeSession(prev, count)
	return sessions
}

func (m Meter) idleGap() time.Duration {
	if m.IdleGap > 0 {
		return m.IdleGap
	}
	return DefaultIdleGap
}

func (m Meter) minSession() time.Duration {
	if m.MinSession > 0 {
		return m.MinSession
	}
	return DefaultMinSession
}
