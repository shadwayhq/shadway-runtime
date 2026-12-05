package threads

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/actionwords"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// NarrationInput is the job and only the changes worth telling a person.
type NarrationInput struct {
	// ThreadID routes to the provider session holding this thread's cache.
	// It is not part of the prompt.
	ThreadID  string   `json:"-"`
	Title     string   `json:"job"`
	Objective string   `json:"objective"`
	Status    string   `json:"status"`
	Previous  string   `json:"previousNarration,omitempty"`
	Changes   []string `json:"changes"`
}

const narrateSkip = "SKIP"

const narratePrompt = `You narrate a job Shadway is doing for the person who delegated it.
Given what changed since you last spoke, write one or two short plain sentences about it,
in the first person as Shadway ("I started ...", "I found ...").
State only facts written in changes. Never infer, guess or fill in an outcome, an answer,
a name, a time, a date, an amount or a number that changes do not contain: the objective
says what was asked for, never what happened. A step that has started is not finished:
if changes say something is still in progress, say it is in progress and nothing more.
If the job is done, lead with the result changes give: the answer, the confirmation, the number.
If something failed, say what; say what happens next only if changes say it. If the person
must act, say what.
Never mention tools, capabilities, runs, ids, polling, or approvals mechanics, and never
mention "changes", your input, or what you were or weren't given: speak about the job.
A step failing later does not undo what an earlier step found: never take back or cast
doubt on a fact previousNarration gave because a step failed after it. Start with
"Correction:" only when changes state that a fact previousNarration gave was wrong, and
say plainly what is true. Otherwise never restate a fact previousNarration already gave,
and if the changes only confirm it, reply with exactly SKIP. Never use em dashes.
If none of the changes would matter to the person, reply with exactly SKIP.`

// Narrate writes one or two sentences on what changed, or narrateSkip.
func (m *Model) Narrate(ctx context.Context, input NarrationInput) (string, error) {
	body, err := json.Marshal(input)
	if err != nil {
		return "", fmt.Errorf("threads: encode narration: %w", err)
	}
	if len(body) > contextByteLimit {
		return "", ErrInvalidInput
	}
	driver, model, err := m.registry.Resolve(m.model)
	if err != nil {
		return "", err
	}
	completion, err := m.plan(ctx, driver, modeldriver.Request{
		Model: model, System: narratePrompt, ReasoningEffort: "none", MaxTokens: 400, SessionID: input.ThreadID,
		Messages: []modeldriver.Message{{Role: modeldriver.RoleUser, Content: string(body)}},
	})
	if err != nil {
		return "", fmt.Errorf("threads: narrate: %w", err)
	}
	text := strings.TrimSpace(completion.Text)
	if text == "" || len(text) > 2000 {
		return "", ErrInvalidReply
	}
	if text != narrateSkip {
		if missing := ungrounded(text, string(body)); len(missing) > 0 {
			// A narration speaks as Shadway, so a value its input doesn't hold
			// is a claim nothing backs. Say nothing rather than say it.
			return "", fmt.Errorf("%w: narration states %s, which its input does not", ErrInvalidReply, strings.Join(missing, ", "))
		}
	}
	return text, nil
}

// runtimeEvent is the subset of a public event narration reads.
type runtimeEvent struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Sequence int64  `json:"sequence"`
	Data     struct {
		Mandate *struct {
			Status       string `json:"status"`
			CurrentState struct {
				Summary string `json:"summary"`
			} `json:"current_state"`
		} `json:"mandate"`
		Execution *struct {
			Capability string `json:"capability"`
			Error      *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"execution"`
		TaskSignal *struct {
			Type    string         `json:"type"`
			Payload map[string]any `json:"payload"`
		} `json:"task_signal"`
		Evidence *struct {
			Title   string `json:"title"`
			Excerpt string `json:"excerpt"`
		} `json:"evidence"`
		Approval *struct {
			Action struct {
				Capability string `json:"capability"`
			} `json:"action"`
		} `json:"approval"`
		Commitment *struct {
			Description string `json:"description"`
		} `json:"commitment"`
		ExternalEvent *struct {
			Type    string         `json:"type"`
			Payload map[string]any `json:"payload"`
		} `json:"external_event"`
	} `json:"data"`
}

// meaningfulChanges keeps what a person would want told: results, failures,
// evidence, outward actions, and status the person can act on. Read-backs,
// repeated progress notes, and bookkeeping never reach the model.
func meaningfulChanges(events []runtimeEvent) ([]string, string) {
	var changes []string
	status := ""
	for _, event := range events {
		data := event.Data
		switch event.Type {
		case "task_signal.received":
			if data.TaskSignal == nil {
				continue
			}
			payload := data.TaskSignal.Payload
			summary, _ := payload["result_summary"].(string)
			if summary == "" {
				summary, _ = payload["summary"].(string)
			}
			switch data.TaskSignal.Type {
			case "operation.completed":
				changes = append(changes, "Finished a step. Result: "+summary)
			case "operation.failed":
				code, _ := payload["error_code"].(string)
				changes = append(changes, "A step failed: "+failureText(code, summary))
			case "operation.approval_required":
				changes = append(changes, "Paused and waiting for the person to approve, with everything held in place: "+summary)
			case "operation.input_required":
				changes = append(changes, "Paused and waiting for the person to provide something: "+summary)
			case "browser.run_completed":
				changes = append(changes, "Finished browsing. Result: "+summary)
			case "browser.run_failed", "browser.run_unknown":
				changes = append(changes, "Browsing failed: "+summary)
			case "browser.input_required":
				changes = append(changes, "The website needs input from the person to continue: "+summary)
			}
		case "capability.execution_completed":
			switch {
			case data.Execution == nil || contains(quietActions, data.Execution.Capability):
			case data.Execution.Capability == "phone.call":
				// Placing a call starts it; its outcome arrives when it ends.
				changes = append(changes, "Started a phone call. It is still in progress: there is no outcome yet.")
			default:
				changes = append(changes, "Did: "+actionPhrase(data.Execution.Capability))
			}
		case "external_event.received":
			if change := callChange(data.ExternalEvent); change != "" {
				changes = append(changes, change)
			}
		case "capability.execution_failed":
			if data.Execution != nil && data.Execution.Capability != "browser.get_run" {
				reason := ""
				if data.Execution.Error != nil {
					reason = data.Execution.Error.Message
				}
				changes = append(changes, "Could not "+strings.ToLower(actionPhrase(data.Execution.Capability))+": "+reason)
			}
		case "evidence.created":
			if data.Evidence != nil {
				changes = append(changes, "Saved evidence: "+data.Evidence.Title+". "+data.Evidence.Excerpt)
			}
		case "commitment.created":
			if data.Commitment != nil {
				changes = append(changes, "Commitment: "+data.Commitment.Description)
			}
		case "mandate.approval_requested":
			if data.Approval != nil {
				changes = append(changes, "Needs the person's approval to "+strings.ToLower(actionPhrase(data.Approval.Action.Capability)))
			}
		case "mandate.status_changed":
			if data.Mandate == nil {
				continue
			}
			status = data.Mandate.Status
			switch status {
			case "completed":
				changes = append(changes, "The job is complete. Final state: "+data.Mandate.CurrentState.Summary)
			case "failed":
				changes = append(changes, "The job stopped: "+data.Mandate.CurrentState.Summary)
			}
		}
	}
	return changes, status
}

// actionPhrase names one capability in a narration change. Read-back
// capabilities have no card phrase, so they fall back to the humanized id
// rather than to nothing.
func actionPhrase(capability string) string {
	if list := capabilityList([]string{capability}); len(list) > 0 {
		return list[0]
	}
	return actionwords.Humanize(capability)
}

// callChange tells what a finished call actually was, from the call's own
// record: its summary once the call is analyzed, or that it never connected.
// Narration has no other source for a call's outcome.
func callChange(ev *struct {
	Type    string         `json:"type"`
	Payload map[string]any `json:"payload"`
}) string {
	if ev == nil {
		return ""
	}
	status, _ := ev.Payload["status"].(string)
	switch ev.Type {
	case "phone.call_analyzed":
		summary, _ := ev.Payload["summary"].(string)
		if strings.TrimSpace(summary) == "" {
			return "A phone call ended. Its record has no summary of what was said."
		}
		return "A phone call ended. The call record's summary of what was said: " + summary
	case "phone.call_ended":
		if status == "not_connected" || status == "error" {
			return "A phone call ended without connecting to anyone."
		}
	}
	return ""
}

// failureText says what a failed step means for the job. A failure inside
// Shadway's own machinery (the browser, the model) reported in its internal
// words ("expected exactly one tool call") told the narrator nothing, so it
// guessed, and retracted results an earlier step had found. Those codes are
// said plainly instead, with the fact that matters: nothing earlier is lost.
// A failure about the work itself keeps the agent's own words.
func failureText(code, summary string) string {
	switch code {
	case "model_protocol", "model_error", "session_failed", "session_start_unknown", "resume_unavailable":
		return "it stopped partway because of a problem inside Shadway, not because of anything about the job. It found nothing new, and anything earlier steps found still stands."
	case "max_steps_exceeded", "max_minutes_exceeded", "no_progress":
		return "it ran out of time before finishing. Anything earlier steps found still stands."
	default:
		return summary
	}
}
