package shadway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
)

// A Judge answers narrow, typed questions about a piece of state: which of these
// options, is this true, which level. It exists so the runtime can ask a fast
// decision model "is this click a payment?" instead of matching words, while
// keeping the model's role strictly advisory.
//
// The invariant a Judge must never break: a judgment can only RAISE the risk of
// an action, never lower it. Callers feed the answers into a deterministic
// decision table that starts from the action's declared facts (its effect, its
// consequence floor, its audience) and may add reasons to ask — never remove
// them. A Judge that errs, times out, or is unsure therefore costs a question to
// a person, never an unchecked effect. The gateway still disposes.
//
// The port is vendor-neutral. A deployment injects one implementation (or a
// composite with fallbacks); the core names capabilities, never vendors. State
// sent to a Judge is page text or message text the runtime already holds; a
// credential or a protected value must never be placed in it.
type Judge interface {
	// Judge answers every question in req about req.State. It returns an error
	// when it could not answer at all; a caller treats that as "ask a person".
	// A returned Judgment must answer exactly the questions asked
	// ([Judgment.Check] proves it).
	Judge(ctx context.Context, req JudgeRequest) (Judgment, error)
}

// ErrJudgeNotConfigured reports a Judge with no backing model (no credential
// configured). It is distinct from an outage so an operator can tell "we never
// turned this on" from "it is failing", but a caller handles both the same way:
// the deterministic table decides alone.
var ErrJudgeNotConfigured = errors.New("shadway: judge not configured")

// QuestionKind is the closed set of typed questions a Judge answers.
type QuestionKind string

const (
	// QuestionChoice selects one option from a named, unordered set.
	QuestionChoice QuestionKind = "choice"
	// QuestionYesNo returns the probability that a statement is true.
	QuestionYesNo QuestionKind = "yes_no"
	// QuestionScore places the state on an ordered set of levels.
	QuestionScore QuestionKind = "score"
)

// maxChoiceOptions bounds a choice question. Decision models accept a bounded
// option set; a caller with more candidates narrows them in code first, so the
// model never picks from a list it was not fully shown.
const maxChoiceOptions = 255

// Option is one choice option or one score level. Name is the stable key the
// answer comes back under; Description tells the model what it means.
type Option struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// Question is one typed judgment to make about a state.
type Question struct {
	// ID is the caller's snake_case key for the answer. It is never shown to the
	// model, so Prompt must carry the complete question.
	ID string `json:"id"`
	// Kind picks the answer shape.
	Kind QuestionKind `json:"kind"`
	// Prompt is the question, written for the model.
	Prompt string `json:"prompt"`
	// Options are the choice options (unordered) or score levels (lowest
	// first). A yes/no question takes none.
	Options []Option `json:"options,omitempty"`
}

// Validate checks the question is well formed before it is sent anywhere, so a
// malformed question fails at the call site, not as a confusing model answer.
func (q Question) Validate() error {
	if !isSnakeCase(q.ID) {
		return fmt.Errorf("shadway: question id %q is not snake_case", q.ID)
	}
	if q.Prompt == "" {
		return fmt.Errorf("shadway: question %q: empty prompt", q.ID)
	}
	switch q.Kind {
	case QuestionYesNo:
		if len(q.Options) > 0 {
			return fmt.Errorf("shadway: question %q: yes/no takes no options", q.ID)
		}
		return nil
	case QuestionChoice, QuestionScore:
	default:
		return fmt.Errorf("shadway: question %q: unknown kind %q", q.ID, q.Kind)
	}
	if len(q.Options) < 2 || len(q.Options) > maxChoiceOptions {
		return fmt.Errorf("shadway: question %q: needs 2 to %d options, has %d", q.ID, maxChoiceOptions, len(q.Options))
	}
	seen := make(map[string]bool, len(q.Options))
	for _, o := range q.Options {
		if o.Name == "" || seen[o.Name] {
			return fmt.Errorf("shadway: question %q: option names must be unique and non-empty", q.ID)
		}
		seen[o.Name] = true
	}
	return nil
}

// JudgeRequest is one batched call: one state and every question about it.
// Batching matters for latency: a decision model answers all questions from
// one read of the state.
type JudgeRequest struct {
	// State is the text or JSON object the questions are about. It is JSON so a
	// structured state (element, page, form) keeps its shape; plain text is a
	// JSON string (see [TextState]).
	State json.RawMessage `json:"state"`
	// Questions are answered independently against State.
	Questions []Question `json:"questions"`
}

// TextState encodes plain text as a JSON string state.
func TextState(text string) json.RawMessage {
	raw, _ := json.Marshal(text) // a Go string always marshals
	return raw
}

// Validate checks every question and that IDs are unique.
func (r JudgeRequest) Validate() error {
	if len(r.State) == 0 || !json.Valid(r.State) {
		return errors.New("shadway: judge request state must be valid JSON")
	}
	if len(r.Questions) == 0 {
		return errors.New("shadway: judge request has no questions")
	}
	seen := make(map[string]bool, len(r.Questions))
	for _, q := range r.Questions {
		if err := q.Validate(); err != nil {
			return err
		}
		if seen[q.ID] {
			return fmt.Errorf("shadway: duplicate question id %q", q.ID)
		}
		seen[q.ID] = true
	}
	return nil
}

// Answer is a Judge's typed answer to one question.
type Answer struct {
	// QuestionID is the [Question.ID] this answers.
	QuestionID string       `json:"question_id"`
	Kind       QuestionKind `json:"kind"`
	// Choice is the selected option name (choice) or the most probable level
	// (score). Empty for yes/no.
	Choice string `json:"choice,omitempty"`
	// Yes is the probability the statement is true (yes/no only).
	Yes float64 `json:"yes,omitempty"`
	// Score is the probability-weighted level index, 0 for the first level
	// (score only). It may fall between levels.
	Score float64 `json:"score,omitempty"`
	// Probabilities is the distribution over option names (choice, score).
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
	// Confidence in [0,1] is how concentrated the distribution is. A yes/no
	// answer carries none from a decision model, so it is derived from Yes by
	// [YesNoConfidence].
	Confidence float64 `json:"confidence"`
}

// YesNoConfidence derives a confidence for a yes/no probability: 0 at a coin
// flip, 1 at certainty either way. It is the distance from 0.5, doubled, so it
// shares the [0,1] scale of choice confidence and one threshold serves both.
func YesNoConfidence(yes float64) float64 {
	return math.Abs(yes-0.5) * 2
}

// JudgmentSource says who produced a judgment, for the ledger and the eval
// harness. It is never a policy input on its own: a rules-only judgment is
// weaker, not stronger, evidence.
type JudgmentSource string

const (
	// JudgmentModel: the primary decision model answered.
	JudgmentModel JudgmentSource = "model"
	// JudgmentFallback: the primary was unsure or unavailable and the fallback
	// model answered.
	JudgmentFallback JudgmentSource = "fallback"
	// JudgmentRules: no model was asked; deterministic rules decided (a fast
	// path, or no judge configured).
	JudgmentRules JudgmentSource = "rules"
)

// Judgment is the recorded outcome of one Judge call. It rides on the [Action]
// it judged so a durable workflow body reads the recorded value on replay and
// never calls the model again.
type Judgment struct {
	// Source is who answered.
	Source JudgmentSource `json:"source"`
	// Model is the answering model's own version string, part of every cache
	// key so a model change never serves a stale verdict. Empty for rules.
	Model string `json:"model,omitempty"`
	// Answers are sorted by QuestionID for a stable encoding.
	Answers []Answer `json:"answers,omitempty"`
	// Failure, when set, is a stable code for why no model answered
	// ("not_configured", "unavailable", "low_confidence", "non_english"). A
	// judgment with a failure is advisory-empty: every rule that needed an
	// answer asks a person.
	Failure string `json:"failure,omitempty"`
}

// Answer returns the answer to question id.
func (j Judgment) Answer(id string) (Answer, bool) {
	i := sort.Search(len(j.Answers), func(i int) bool { return j.Answers[i].QuestionID >= id })
	if i < len(j.Answers) && j.Answers[i].QuestionID == id {
		return j.Answers[i], true
	}
	return Answer{}, false
}

// Normalize sorts answers by question id and fills derived confidence, so two
// judges that agree encode identically.
func (j Judgment) Normalize() Judgment {
	j.Answers = slices.Clone(j.Answers)
	for i := range j.Answers {
		if j.Answers[i].Kind == QuestionYesNo {
			j.Answers[i].Confidence = YesNoConfidence(j.Answers[i].Yes)
		}
	}
	sort.Slice(j.Answers, func(a, b int) bool { return j.Answers[a].QuestionID < j.Answers[b].QuestionID })
	return j
}

// Check proves a judgment answers exactly the questions asked, in range. A
// judge's output is untrusted input: a choice outside the options, a
// probability outside [0,1], or a missing answer is rejected here so the
// decision table never reads a value it cannot interpret.
func (j Judgment) Check(questions []Question) error {
	if len(j.Answers) != len(questions) {
		return fmt.Errorf("shadway: judgment has %d answers for %d questions", len(j.Answers), len(questions))
	}
	for _, q := range questions {
		a, ok := j.Answer(q.ID)
		if !ok {
			return fmt.Errorf("shadway: judgment missing answer %q", q.ID)
		}
		if a.Kind != q.Kind {
			return fmt.Errorf("shadway: answer %q: kind %q, asked %q", q.ID, a.Kind, q.Kind)
		}
		if !unit(a.Confidence) {
			return fmt.Errorf("shadway: answer %q: confidence out of range", q.ID)
		}
		switch q.Kind {
		case QuestionYesNo:
			if !unit(a.Yes) {
				return fmt.Errorf("shadway: answer %q: probability out of range", q.ID)
			}
		case QuestionChoice, QuestionScore:
			if !slices.ContainsFunc(q.Options, func(o Option) bool { return o.Name == a.Choice }) {
				return fmt.Errorf("shadway: answer %q: %q is not an option", q.ID, a.Choice)
			}
			for name, p := range a.Probabilities {
				if !unit(p) || !slices.ContainsFunc(q.Options, func(o Option) bool { return o.Name == name }) {
					return fmt.Errorf("shadway: answer %q: bad probability for %q", q.ID, name)
				}
			}
			if q.Kind == QuestionScore && (a.Score < 0 || a.Score > float64(len(q.Options)-1) || math.IsNaN(a.Score)) {
				return fmt.Errorf("shadway: answer %q: score out of range", q.ID)
			}
		}
	}
	return nil
}

// unit reports whether p is a probability.
func unit(p float64) bool { return p >= 0 && p <= 1 && !math.IsNaN(p) }
