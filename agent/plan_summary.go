package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// PlanSummary is what a person sees of a task's work plan: how much is done,
// what is happening now, and why it is stuck. Hosts store it beside the
// checkpoint so a page reads it in one row instead of decoding the agent's
// state, and only rewrite it when Digest changes.
type PlanSummary struct {
	Total   int `json:"total"`
	Done    int `json:"done"`
	Blocked int `json:"blocked"`
	// Active is the title of the item being worked on, if any.
	Active string `json:"active,omitempty"`
	// BlockedReason is the first blocked item's reason, in the planner's
	// words.
	BlockedReason string            `json:"blocked_reason,omitempty"`
	Items         []PlanSummaryItem `json:"items"`
	// Digest changes exactly when anything above does.
	Digest string `json:"-"`
}

// PlanSummaryItem is one item as a person sees it.
type PlanSummaryItem struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	// Status is pending, active, waiting, blocked or done.
	Status  string `json:"status"`
	Summary string `json:"summary,omitempty"`
}

// SummarizePlan projects a task's work plan for people. Dropped items are left
// out: the person never asked for them. An item counts as done only when the
// runtime accepted its evidence, the same bar the finish check uses, so the
// count never runs ahead of what is established.
func SummarizePlan(st State) PlanSummary {
	s := PlanSummary{Items: make([]PlanSummaryItem, 0, len(st.Plan.Items))}
	for _, it := range st.Plan.Items {
		if it.Status == WorkDropped {
			continue
		}
		item := PlanSummaryItem{ID: it.ID, Title: it.Title, Summary: it.Summary}
		switch {
		case it.Status == WorkDone && it.Closure != ClosureUnconfirmed:
			item.Status = "done"
			s.Done++
		case it.Status == WorkDone:
			// Sent but not yet confirmed: the email went, the reply hasn't.
			item.Status = "waiting"
		case it.Status == WorkBlocked:
			item.Status = "blocked"
			s.Blocked++
			if s.BlockedReason == "" {
				s.BlockedReason = strings.TrimSpace(it.BlockedOn)
			}
		case len(itemWaits(st, it.ID)) > 0:
			item.Status = "waiting"
		case it.ID == st.Plan.ActiveID || it.Status == WorkActive:
			item.Status = "active"
			if s.Active == "" {
				s.Active = it.Title
			}
		default:
			item.Status = "pending"
		}
		s.Items = append(s.Items, item)
	}
	s.Total = len(s.Items)
	raw, _ := json.Marshal(s)
	sum := sha256.Sum256(raw)
	s.Digest = hex.EncodeToString(sum[:])
	return s
}
