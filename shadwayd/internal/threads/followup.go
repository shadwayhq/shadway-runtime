package threads

import (
	"encoding/json"
	"strings"
)

// A thread outlives its first job. Once that job finishes, a follow-up ("tell
// me more about that page") starts a new job in the same conversation, with
// the earlier result as its context. A job that is still running is steered
// instead (act.go).

// previousJob is what a follow-up needs to know about the job before it.
type previousJob struct {
	Title     string
	Objective string
	Status    string
	Result    string
}

// finishedJob reads a runtime mandate and reports whether it has reached a
// terminal status, with the details a follow-up draft builds on.
func finishedJob(raw json.RawMessage) (previousJob, bool) {
	var mandate struct {
		Objective    string `json:"objective"`
		Status       string `json:"status"`
		CurrentState struct {
			Summary string `json:"summary"`
		} `json:"current_state"`
		Metadata map[string]string `json:"metadata"`
	}
	if json.Unmarshal(raw, &mandate) != nil {
		return previousJob{}, false
	}
	switch mandate.Status {
	case "completed", "canceled", "failed", "expired":
		return previousJob{
			Title: mandate.Metadata["title"], Objective: mandate.Objective,
			Status: mandate.Status, Result: mandate.CurrentState.Summary,
		}, true
	default:
		return previousJob{}, false
	}
}

// maxPreviousResult bounds the earlier result carried into the draft context;
// the narrated result is also in the recent messages.
const maxPreviousResult = 4000

// followUpContext adds the finished job to the conversation summary the
// drafting model reads, so it can answer from the result or build on it.
func followUpContext(summary string, job previousJob) string {
	result := job.Result
	if len(result) > maxPreviousResult {
		result = result[:maxPreviousResult]
	}
	var b strings.Builder
	if summary != "" {
		b.WriteString(summary)
		b.WriteString("\n\n")
	}
	b.WriteString("Previous job in this conversation (")
	b.WriteString(job.Status)
	b.WriteString("): ")
	if job.Title != "" {
		b.WriteString(job.Title)
		b.WriteString(". ")
	}
	b.WriteString("Objective: ")
	b.WriteString(job.Objective)
	if result != "" {
		b.WriteString("\nWhat it found or reported: ")
		b.WriteString(result)
	}
	return b.String()
}
