package agent

import (
	"fmt"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
)

// EpistemicCompiler renders the DefaultCompiler prompt and appends a case
// brief: what the case is trying to learn (issues and their state), what it
// currently believes and how strongly (assertions with their runtime-computed
// status), and what it still needs to find out (open needs). It exists so a
// multi-week case reasons from its understanding, not from a replayed
// transcript.
//
// It wraps DefaultCompiler rather than replacing it, so the base prompt stays
// byte-identical and only the brief is new. The brief is rendered from the
// per-wake Staging the reader loaded — the canonical issues/assertions/needs
// live in Postgres and the reader stages the working set each wake — so this
// stays a pure function of State, exactly like every compiler.
type EpistemicCompiler struct{}

var _ ContextCompiler = EpistemicCompiler{}

// Compile implements [ContextCompiler].
func (EpistemicCompiler) Compile(task Task, st State, trigger Trigger) (shadway.Prompt, error) {
	prompt, err := DefaultCompiler{}.Compile(task, st, trigger)
	if err != nil {
		return shadway.Prompt{}, err
	}
	if brief := renderCaseBrief(st); brief != "" {
		prompt.System += "\n" + brief
	}
	return prompt, nil
}

// renderCaseBrief renders the epistemic layer into the prompt. It returns the
// empty string when the case has no epistemic state, so a task that never uses
// the resolver gets exactly the DefaultCompiler prompt. Rendering walks the
// staged slices in order and reads no maps, so it is replay-deterministic.
func renderCaseBrief(st State) string {
	stg := st.Staging
	if len(stg.Issues) == 0 && len(stg.Assertions) == 0 && len(stg.Needs) == 0 && len(stg.Excerpts) == 0 && st.Epistemic.Summary == "" {
		return ""
	}

	var b strings.Builder
	b.WriteString("Case understanding:\n")

	if len(stg.Issues) > 0 {
		b.WriteString("\nOpen questions:\n")
		for _, iss := range stg.Issues {
			state := iss.State
			if state == "" {
				state = IssueOpen
			}
			asked := ""
			if iss.AskedOf != "" {
				asked = fmt.Sprintf(" (asked of %s)", iss.AskedOf)
			}
			fmt.Fprintf(&b, "- [%s] %s: %q%s\n", iss.ID, state, iss.Question, asked)
			// The wrong-issue detector: a reply arrived but did not answer the
			// question. Foreground it so the model does not mistake an
			// acknowledgement for an answer and close the issue prematurely.
			if state == IssueResponseReceived {
				fmt.Fprintf(&b, "  ! %s replied but has not answered this question\n", iss.AskedOf)
			}
		}
	}

	if len(stg.Assertions) > 0 {
		b.WriteString("\nWhat is believed, and how strongly:\n")
		for _, a := range stg.Assertions {
			status := a.Status
			if status == "" {
				status = StatusUnsupported
			}
			class := ""
			if a.Class != "" {
				class = fmt.Sprintf(" [%s]", a.Class)
			}
			// The id is what the grounding sidecar's basis cites; without it the
			// model can read a belief but never point at it.
			id := ""
			if a.ID != "" {
				id = "[" + a.ID + "] "
			}
			fmt.Fprintf(&b, "- %s(%s) %s%s\n", id, status, a.Statement, class)
		}
	}

	if len(stg.Needs) > 0 {
		b.WriteString("\nStill to find out:\n")
		for _, n := range stg.Needs {
			if n.Status != NeedOpen && n.Status != "" {
				continue
			}
			tag := ""
			if n.Disconfirming {
				tag = " (looking for evidence against a current belief)"
			}
			fmt.Fprintf(&b, "- %s%s\n", n.Question, tag)
		}
	}

	if len(stg.Excerpts) > 0 {
		b.WriteString("\nEvidence you inspected:\n")
		for _, e := range stg.Excerpts {
			fmt.Fprintf(&b, "- artifact %s:\n%s\n", e.ArtifactID, e.Text)
		}
	}

	if st.Epistemic.Summary != "" {
		fmt.Fprintf(&b, "\nSummary: %s\n", st.Epistemic.Summary)
	}
	return b.String()
}
