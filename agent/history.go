package agent

import "github.com/shadwayhq/shadway-runtime"

// History bounds. State is checkpointed after every event, so a run that
// kept every event would rewrite a checkpoint that grows for the life of a
// job that runs for months. Trimming in batches keeps the checkpoint bounded
// without rewriting the slice on every event.
const (
	maxHistoryEvents  = 600
	keepHistoryEvents = 400
)

// TrimmedHistory is what State keeps of the events trimmed from History:
// their count, so e<n> handles stay stable, and the facts about the whole run
// that used to be read from every event.
type TrimmedHistory struct {
	// Count is how many events were dropped from the front of History. The
	// event at History[i] has the handle e<Count+i+1>.
	Count int `json:"count,omitempty"`
	// Untrusted records that a dropped event carried untrusted provider
	// output, so the prompt keeps warning about it.
	Untrusted bool `json:"untrusted,omitempty"`
	// MaxConsequence is the strongest consequence among dropped events.
	MaxConsequence shadway.ConsequenceLevel `json:"max_consequence,omitempty"`
}

// trimHistory drops the oldest events once History passes maxHistoryEvents.
// The working set (plan, attempts, facts, commitments) already carries what
// they established, and the Recorder keeps them for audit; only inspect of a
// step that old comes back empty. Pure over State, so replay trims the same.
func trimHistory(st *State) {
	if len(st.History) <= maxHistoryEvents {
		return
	}
	drop := len(st.History) - keepHistoryEvents
	for _, ev := range st.History[:drop] {
		if hasUntrustedOutput([]Event{ev}) {
			st.Trimmed.Untrusted = true
		}
		if ev.Consequence != nil && ev.Consequence.Level.AtLeast(st.Trimmed.MaxConsequence) {
			st.Trimmed.MaxConsequence = ev.Consequence.Level
		}
	}
	st.Trimmed.Count += drop
	st.History = append([]Event(nil), st.History[drop:]...)
}

// historyEvent resolves an e<n> handle. It reports false for a handle that
// was never issued or whose event has been trimmed.
func historyEvent(st State, n int) (Event, bool) {
	i := n - st.Trimmed.Count - 1
	if i < 0 || i >= len(st.History) {
		return Event{}, false
	}
	return st.History[i], true
}

// historyHandle is the e<n> number of History[i].
func historyHandle(st State, i int) int {
	return st.Trimmed.Count + i + 1
}
