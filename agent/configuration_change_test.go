package agent

import (
	"strings"
	"testing"
)

// TestGuidanceReachesTheContract proves the person's instructions, including
// one added while the task ran, are in the prompt the planner sees. Prod: a
// steer was saved to the job and never shown to the planner.
func TestGuidanceReachesTheContract(t *testing.T) {
	task := Task{Goal: "Report the top post.", Guidance: []string{
		"The plan the person saw: open the front page.",
		"  ",
		"Also read the top comments and report a few.",
	}}
	contract := renderContract(task)
	for _, want := range []string{"Instructions from the person", "- The plan the person saw: open the front page.", "- Also read the top comments and report a few."} {
		if !strings.Contains(contract, want) {
			t.Fatalf("contract is missing %q:\n%s", want, contract)
		}
	}
	if strings.Contains(contract, "-   \n") {
		t.Fatalf("a blank instruction was rendered:\n%s", contract)
	}
}

func TestGuidanceKeepsTheNewest(t *testing.T) {
	var lines []string
	for i := range maxGuidanceLines + 5 {
		lines = append(lines, strings.Repeat("x", i+1))
	}
	contract := renderContract(Task{Guidance: lines})
	if strings.Contains(contract, "- x\n") {
		t.Fatal("the oldest instruction was kept over the newest")
	}
	if !strings.Contains(contract, "- "+lines[len(lines)-1]+"\n") {
		t.Fatal("the newest instruction was dropped")
	}
}

func TestConfigurationChangeIsPointedOut(t *testing.T) {
	var st State
	noteConfigurationChange(&st, Task{ConfigVersion: 1})
	if len(st.Progress.Notices) != 0 || st.ConfigVersion != 1 {
		t.Fatalf("first wake: notices %v, version %d; want none and 1", st.Progress.Notices, st.ConfigVersion)
	}
	noteConfigurationChange(&st, Task{ConfigVersion: 1})
	if len(st.Progress.Notices) != 0 {
		t.Fatalf("unchanged configuration noted: %v", st.Progress.Notices)
	}
	st.Progress.RejectedFinishes = 2
	noteConfigurationChange(&st, Task{ConfigVersion: 2})
	if len(st.Progress.Notices) != 1 || !strings.Contains(st.Progress.Notices[0], "changed this task's instructions") {
		t.Fatalf("change not pointed out: %v", st.Progress.Notices)
	}
	if st.ConfigVersion != 2 || st.Progress.RejectedFinishes != 0 {
		t.Fatalf("version %d, rejected finishes %d; want 2 and a fresh budget", st.ConfigVersion, st.Progress.RejectedFinishes)
	}
}

func TestConfigurationChangedDetectsInstructions(t *testing.T) {
	if !configurationChanged(Task{ConfigVersion: 3}, Task{ConfigVersion: 2}) {
		t.Fatal("a new configuration version was not a change")
	}
	if configurationChanged(Task{ConfigVersion: 2}, Task{ConfigVersion: 2}) {
		t.Fatal("the same configuration was a change")
	}
}

// TestConfigurationWakeAnswersNoWait proves the wake for changed instructions
// leaves what the task waits on open: a reply it awaits has not come.
func TestConfigurationWakeAnswersNoWait(t *testing.T) {
	st := &State{
		Continuations: []Continuation{{ID: "cont:a", Kind: ContinuationExternalReply, Status: ContinuationOpen}},
		ParkedOn:      []string{"cont:a"},
	}
	satisfyBound(st, Signal{Data: map[string]any{"kind": SignalConfigurationChanged}})
	if st.Continuations[0].Status != ContinuationOpen {
		t.Fatalf("wait = %s, want still open", st.Continuations[0].Status)
	}
	satisfyBound(st, Signal{Data: map[string]any{"kind": "email.received"}})
	if st.Continuations[0].Status != ContinuationSatisfied {
		t.Fatalf("a reply did not satisfy the wait: %s", st.Continuations[0].Status)
	}
}
