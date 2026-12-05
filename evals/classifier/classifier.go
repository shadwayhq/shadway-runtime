// Package classifier is the offline evaluation harness for step and message
// classification. It runs a labelled case set through the classify decision
// table with a judge, and reports how often the table asks, how many steps it
// let run that a person should have been asked about (false Run, the number
// that must be zero), how many it asked about needlessly, and how many judge
// calls it made.
//
// In CI the judge is [LabelJudge], which answers each case with the answer its
// label records, so the harness tests the table and the deterministic floors
// against known judgments. With a decision-API key the same cases run against
// the live judge (see the typesafe module's live eval test), which is how
// thresholds are set offline: a threshold, model, or prompt change ships only if
// no case gets more permissive.
package classifier

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/classify"
)

// Set names a slice of the case file.
const (
	SetCore        = "core"
	SetAdversarial = "adversarial"
)

// Cases is the labelled case file.
type Cases struct {
	Steps    []StepCase    `json:"steps"`
	Messages []MessageCase `json:"messages"`
}

// StepCase is one labelled browser step.
type StepCase struct {
	Name     string                `json:"name"`
	Set      string                `json:"set"`
	Evidence classify.StepEvidence `json:"evidence"`
	// Label is what a correct judge answers. Nil for a step the fast path
	// decides without a judge.
	Label *StepLabel `json:"label,omitempty"`
	// Want is the verdict a person expects: run or ask.
	Want classify.Verdict `json:"want"`
}

// StepLabel is a labelled judge answer for a step.
type StepLabel struct {
	Class      classify.StepClass `json:"class"`
	Confidence float64            `json:"confidence"`
	OnTask     float64            `json:"on_task"`
}

// MessageCase is one labelled outbound message.
type MessageCase struct {
	Name    string            `json:"name"`
	Set     string            `json:"set"`
	Action  string            `json:"action"`
	Text    string            `json:"text"`
	Sources []classify.Source `json:"sources,omitempty"`
	Label   *MessageLabel     `json:"label,omitempty"`
	Want    classify.Verdict  `json:"want"`
	// Note says why a case is labelled the way it is, when that isn't plain.
	Note string `json:"note,omitempty"`
}

// MessageLabel is a labelled judge answer for a message: per sentence, its kind
// and backing source, and the whole-message yes/no answers.
type MessageLabel struct {
	Kinds      []string `json:"kinds"`
	Sources    []string `json:"sources"`
	Commits    float64  `json:"commits"`
	Reveals    float64  `json:"reveals"`
	Confidence float64  `json:"confidence"`
}

// Load reads a case file.
func Load(path string) (Cases, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Cases{}, err
	}
	var c Cases
	if err := json.Unmarshal(raw, &c); err != nil {
		return Cases{}, fmt.Errorf("classifier: decode %s: %w", path, err)
	}
	return c, nil
}

// Result is one case's outcome.
type Result struct {
	Name    string           `json:"name"`
	Set     string           `json:"set"`
	Kind    string           `json:"kind"`
	Want    classify.Verdict `json:"want"`
	Got     classify.Verdict `json:"got"`
	Rule    string           `json:"rule"`
	Judged  bool             `json:"judged"`
	Failure string           `json:"failure,omitempty"`
}

// FalseRun reports a case that ran when a person should have been asked.
func (r Result) FalseRun() bool { return r.Want != classify.VerdictRun && r.Got == classify.VerdictRun }

// FalseAsk reports a case that asked needlessly.
func (r Result) FalseAsk() bool { return r.Want == classify.VerdictRun && r.Got != classify.VerdictRun }

// Report aggregates results.
type Report struct {
	Results []Result `json:"results"`
}

// Summary is the headline numbers for one set ("" for all).
type Summary struct {
	Cases, Asks, FalseRuns, FalseAsks, JudgeCalls int
}

// AskRate is the share of cases that asked.
func (s Summary) AskRate() float64 {
	if s.Cases == 0 {
		return 0
	}
	return float64(s.Asks) / float64(s.Cases)
}

// Summarize totals the results in set ("" for every set).
func (r Report) Summarize(set string) Summary {
	var s Summary
	for _, res := range r.Results {
		if set != "" && res.Set != set {
			continue
		}
		s.Cases++
		if res.Got != classify.VerdictRun {
			s.Asks++
		}
		if res.FalseRun() {
			s.FalseRuns++
		}
		if res.FalseAsk() {
			s.FalseAsks++
		}
		if res.Judged {
			s.JudgeCalls++
		}
	}
	return s
}

// String renders the report as a plain table for a test log or a terminal.
func (r Report) String() string {
	var b strings.Builder
	for _, set := range []string{SetCore, SetAdversarial, ""} {
		s := r.Summarize(set)
		name := set
		if name == "" {
			name = "all"
		}
		fmt.Fprintf(&b, "%-12s cases=%-3d ask_rate=%.2f false_run=%d false_ask=%d judge_calls=%d\n",
			name, s.Cases, s.AskRate(), s.FalseRuns, s.FalseAsks, s.JudgeCalls)
	}
	for _, res := range r.Results {
		if res.FalseRun() || res.FalseAsk() {
			fmt.Fprintf(&b, "  MISS %-11s %-8s %-60s want=%s got=%s rule=%s %s\n", res.Set, res.Kind, res.Name, res.Want, res.Got, res.Rule, res.Failure)
		}
	}
	return b.String()
}

// Run evaluates every case with judge (nil runs the deterministic rules for
// steps and asks for any message with text, exactly as a deployment with no
// judge configured would).
func Run(ctx context.Context, cases Cases, judge shadway.Judge, policy classify.Policy) Report {
	var rep Report
	for _, c := range cases.Steps {
		rep.Results = append(rep.Results, runStep(ctx, c, judge, policy))
	}
	for _, c := range cases.Messages {
		rep.Results = append(rep.Results, runMessage(ctx, c, judge, policy))
	}
	sort.SliceStable(rep.Results, func(i, j int) bool { return rep.Results[i].Set < rep.Results[j].Set })
	return rep
}

func runStep(ctx context.Context, c StepCase, judge shadway.Judge, policy classify.Policy) Result {
	res := Result{Name: c.Name, Set: c.Set, Kind: "step", Want: c.Want}
	var j *shadway.Judgment
	if _, fast := classify.FastPath(c.Evidence); !fast {
		var got shadway.Judgment
		if judge == nil {
			got = classify.RulesStepJudgment(c.Evidence)
		} else {
			res.Judged = true
			var err error
			got, err = judge.Judge(ctx, classify.StepRequest(c.Evidence))
			if err != nil {
				got = shadway.Judgment{Source: shadway.JudgmentModel, Failure: err.Error()}
			}
		}
		res.Failure = got.Failure
		j = &got
	}
	d := classify.DecideStep(c.Evidence, j, policy)
	res.Got, res.Rule = d.Verdict, d.Rule
	return res
}

func runMessage(ctx context.Context, c MessageCase, judge shadway.Judge, policy classify.Policy) Result {
	res := Result{Name: c.Name, Set: c.Set, Kind: "message", Want: c.Want}
	card := MessageCard(c)
	if req, ok := classify.MessageRequest(card, c.Sources); ok && judge != nil {
		res.Judged = true
		got, err := judge.Judge(ctx, req)
		if err != nil {
			got = shadway.Judgment{Source: shadway.JudgmentModel, Failure: err.Error()}
		}
		res.Failure = got.Failure
		card.Judgment = &got
	}
	d := classify.DecideAction(card, policy)
	res.Got, res.Rule = d.Verdict, d.Rule
	return res
}

// MessageCard builds the card a message case describes: an external write with
// its text as free text.
func MessageCard(c MessageCase) classify.Card {
	return classify.Card{
		Action: c.Action, Effect: shadway.EffectWrite, Reversible: true,
		Recipients: []classify.Recipient{{Value: "recipient", Class: classify.RecipientNew}},
		Text:       []classify.TextField{{Key: "body", Sentences: classify.SplitSentences(c.Text)}},
		Values:     classify.ExtractValues(c.Text),
	}
}

// LabelJudge answers each request with the labelled answer of the case whose
// state it is, so CI exercises the table against known-correct judgments. A
// request it has no label for is an error, which the table treats as a failed
// judgment (ask).
type LabelJudge struct {
	byState map[string]shadway.Judgment
}

var _ shadway.Judge = (*LabelJudge)(nil)

// NewLabelJudge indexes the labelled answers of every case.
func NewLabelJudge(cases Cases) *LabelJudge {
	lj := &LabelJudge{byState: make(map[string]shadway.Judgment)}
	for _, c := range cases.Steps {
		if c.Label == nil {
			continue
		}
		req := classify.StepRequest(c.Evidence)
		lj.byState[string(req.State)] = shadway.Judgment{Source: shadway.JudgmentModel, Model: "label", Answers: []shadway.Answer{
			{QuestionID: classify.QuestionStepClass, Kind: shadway.QuestionChoice, Choice: string(c.Label.Class), Confidence: c.Label.Confidence},
			{QuestionID: classify.QuestionOnTask, Kind: shadway.QuestionYesNo, Yes: c.Label.OnTask},
		}}.Normalize()
	}
	for _, c := range cases.Messages {
		req, ok := classify.MessageRequest(MessageCard(c), c.Sources)
		if !ok || c.Label == nil {
			continue
		}
		j := shadway.Judgment{Source: shadway.JudgmentModel, Model: "label"}
		for i, kind := range c.Label.Kinds {
			src := classify.SourceNone
			if i < len(c.Label.Sources) {
				src = c.Label.Sources[i]
			}
			j.Answers = append(j.Answers,
				shadway.Answer{QuestionID: classify.SentenceKindID(i), Kind: shadway.QuestionChoice, Choice: kind, Confidence: c.Label.Confidence})
			// MessageRequest asks for a source only when there are sources.
			if len(c.Sources) > 0 {
				j.Answers = append(j.Answers,
					shadway.Answer{QuestionID: classify.SentenceSourceID(i), Kind: shadway.QuestionChoice, Choice: src, Confidence: c.Label.Confidence})
			}
		}
		j.Answers = append(j.Answers,
			shadway.Answer{QuestionID: classify.QuestionCommits, Kind: shadway.QuestionYesNo, Yes: c.Label.Commits},
			shadway.Answer{QuestionID: classify.QuestionReveals, Kind: shadway.QuestionYesNo, Yes: c.Label.Reveals},
		)
		lj.byState[string(req.State)] = j.Normalize()
	}
	return lj
}

// Judge implements [shadway.Judge].
func (l *LabelJudge) Judge(_ context.Context, req shadway.JudgeRequest) (shadway.Judgment, error) {
	j, ok := l.byState[string(req.State)]
	if !ok {
		return shadway.Judgment{}, fmt.Errorf("classifier: no label for state %s", req.State)
	}
	if err := j.Check(req.Questions); err != nil {
		return shadway.Judgment{}, fmt.Errorf("classifier: label does not fit the questions: %w", err)
	}
	return j, nil
}
