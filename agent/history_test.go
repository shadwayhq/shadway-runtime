package agent

import (
	"strconv"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

func TestTrimHistoryKeepsHandlesAndRunFacts(t *testing.T) {
	var st State
	for i := range maxHistoryEvents + 1 {
		ev := Event{ID: "ev" + strconv.Itoa(i), Kind: EventLoopNote, Wake: i}
		switch i {
		case 3:
			// Untrusted output and a high-consequence action, both trimmed.
			ev.Result = &shadway.Result{OK: true, Output: map[string]any{"body": "reply"}}
			ev.Consequence = &shadway.Consequence{Level: shadway.ConsequenceHigh}
		case maxHistoryEvents:
			ev.Consequence = &shadway.Consequence{Level: shadway.ConsequenceLow}
		}
		st.History = append(st.History, ev)
		trimHistory(&st)
	}

	if len(st.History) != keepHistoryEvents {
		t.Fatalf("history = %d events, want %d", len(st.History), keepHistoryEvents)
	}
	if want := maxHistoryEvents + 1 - keepHistoryEvents; st.Trimmed.Count != want {
		t.Fatalf("trimmed = %d, want %d", st.Trimmed.Count, want)
	}
	// e<n> handles name the same events before and after a trim.
	last := maxHistoryEvents + 1
	if ev, ok := historyEvent(st, last); !ok || ev.ID != "ev"+strconv.Itoa(last-1) {
		t.Fatalf("e%d = %+v, %v", last, ev, ok)
	}
	if got := historyHandle(st, len(st.History)-1); got != last {
		t.Fatalf("handle of the newest event = e%d, want e%d", got, last)
	}
	if _, ok := historyEvent(st, 4); ok {
		t.Fatal("e4 was trimmed but still resolves")
	}
	if !st.Trimmed.Untrusted {
		t.Fatal("the run still read untrusted output; the trim forgot it")
	}
	sig := Signals(st)
	if sig[SignalMaxConsequence] != string(shadway.ConsequenceHigh) {
		t.Fatalf("max consequence = %v, want high from a trimmed event", sig[SignalMaxConsequence])
	}
}
