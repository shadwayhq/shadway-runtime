package threads

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestFinishedJob(t *testing.T) {
	for status, want := range map[string]bool{
		"completed": true, "canceled": true, "failed": true, "expired": true,
		"created": false, "working": false, "waiting_external": false, "needs_approval": false, "paused": false,
	} {
		raw := json.RawMessage(fmt.Sprintf(`{"status":%q,"objective":"o","current_state":{"summary":"s"},"metadata":{"title":"t"}}`, status))
		job, got := finishedJob(raw)
		if got != want {
			t.Errorf("finishedJob(%s) = %v, want %v", status, got, want)
		}
		if got && (job.Title != "t" || job.Objective != "o" || job.Result != "s" || job.Status != status) {
			t.Errorf("finishedJob(%s) = %+v", status, job)
		}
	}
	if _, ok := finishedJob(json.RawMessage(`not json`)); ok {
		t.Error("finishedJob accepted malformed JSON")
	}
}

func TestFollowUpContextCarriesTheResult(t *testing.T) {
	got := followUpContext("Earlier summary.", previousJob{
		Title: "Top post on Hacker News", Objective: "Report the top post.", Status: "completed",
		Result: `The top post is "F-Droid 2.0" from f-droid.org.`,
	})
	for _, want := range []string{"Earlier summary.", "(completed)", "Top post on Hacker News", "Report the top post.", "F-Droid 2.0"} {
		if !strings.Contains(got, want) {
			t.Errorf("followUpContext() = %q, missing %q", got, want)
		}
	}
	long := followUpContext("", previousJob{Status: "completed", Result: strings.Repeat("x", maxPreviousResult*2)})
	if len(long) > maxPreviousResult+200 {
		t.Errorf("followUpContext() did not bound the result: %d bytes", len(long))
	}
}
