package threads

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMeaningfulChangesKeepsResultsAndDropsPolling(t *testing.T) {
	raw := `[
	 {"id":"e1","type":"capability.execution_completed","data":{"execution":{"capability":"browser.get_run"}}},
	 {"id":"e2","type":"mandate.progress","data":{"mandate":{"status":"working","current_state":{"summary":"Ran a browser task."}}}},
	 {"id":"e3","type":"task_signal.received","data":{"task_signal":{"type":"browser.run_completed","payload":{"result_summary":"Top post: Show HN: Foo"}}}},
	 {"id":"e4","type":"mandate.status_changed","data":{"mandate":{"status":"completed","current_state":{"summary":"Reported the top post."}}}}
	]`
	var events []runtimeEvent
	if err := json.Unmarshal([]byte(raw), &events); err != nil {
		t.Fatal(err)
	}
	changes, status := meaningfulChanges(events)
	if status != "completed" {
		t.Fatalf("status = %q, want completed", status)
	}
	if len(changes) != 2 || !strings.Contains(changes[0], "Show HN: Foo") || !strings.Contains(changes[1], "complete") {
		t.Fatalf("changes = %q", changes)
	}
}

// TestMeaningfulChangesSaysWhatAFailureMeans proves a failure inside
// Shadway's machinery reaches the narrator as what it means for the job, not
// in internal words it would guess from, and that a failure about the work
// itself keeps the agent's own reason.
func TestMeaningfulChangesSaysWhatAFailureMeans(t *testing.T) {
	raw := `[
	 {"id":"e1","type":"task_signal.received","data":{"task_signal":{"type":"operation.failed","payload":{"error_code":"model_protocol","summary":"expected exactly one tool call"}}}},
	 {"id":"e2","type":"task_signal.received","data":{"task_signal":{"type":"operation.failed","payload":{"error_code":"agent_failed","summary":"The portal says the account is locked."}}}}
	]`
	var events []runtimeEvent
	if err := json.Unmarshal([]byte(raw), &events); err != nil {
		t.Fatal(err)
	}
	changes, _ := meaningfulChanges(events)
	if len(changes) != 2 {
		t.Fatalf("changes = %q", changes)
	}
	if strings.Contains(changes[0], "tool call") || !strings.Contains(changes[0], "still stands") {
		t.Fatalf("internal failure = %q, want it said plainly", changes[0])
	}
	if !strings.Contains(changes[1], "account is locked") {
		t.Fatalf("work failure = %q, want the agent's reason", changes[1])
	}
}
