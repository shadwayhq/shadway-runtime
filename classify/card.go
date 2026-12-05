package classify

import (
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/shadwayhq/shadway-runtime"
)

// RecipientClass is how well the organization knows who an action reaches.
type RecipientClass string

const (
	// RecipientInternal is inside the organization (its own domain or number).
	RecipientInternal RecipientClass = "internal"
	// RecipientKnown is an outside party reached before on a verified channel.
	RecipientKnown RecipientClass = "known"
	// RecipientNew is anyone else, including anything the caller could not
	// place. Unknown is new: familiarity is never assumed.
	RecipientNew RecipientClass = "new"
)

// Recipient is one audience member on a card.
type Recipient struct {
	Value string         `json:"value"`
	Kind  Destination    `json:"kind,omitempty"`
	Class RecipientClass `json:"class"`
}

// TextField is one free-text param, split into sentences by code.
type TextField struct {
	Key       string   `json:"key"`
	Sentences []string `json:"sentences"`
}

// Values are the typed values code found inside an action's free text.
type Values struct {
	Emails []string    `json:"emails,omitempty"`
	Phones []string    `json:"phones,omitempty"`
	URLs   []string    `json:"urls,omitempty"`
	Money  []Money     `json:"money,omitempty"`
	Dates  []time.Time `json:"dates,omitempty"`
}

// Card is everything the decision table knows about one proposed action: the
// facts its registered spec declares, the values deterministic parsers read out
// of its params, who it reaches, and the judgment a model recorded about its
// text. It is built by code; the model never authors any field of it.
type Card struct {
	Action string `json:"action"`
	// Declared facts, from the ActionSpec.
	Effect              shadway.ActionEffect     `json:"effect,omitempty"`
	Reversible          bool                     `json:"reversible"`
	ConsequenceFloor    shadway.ConsequenceLevel `json:"consequence_floor,omitempty"`
	MaterialAmountMinor int64                    `json:"material_amount_minor,omitempty"`
	Impacts             []string                 `json:"impacts,omitempty"`
	// Parsed values.
	AmountMinor int64       `json:"amount_minor,omitempty"`
	Currency    string      `json:"currency,omitempty"`
	Recipients  []Recipient `json:"recipients,omitempty"`
	Text        []TextField `json:"text,omitempty"`
	Values      Values      `json:"values"`
	// Judgment is the recorded answer to [MessageRequest], when one was asked.
	Judgment *shadway.Judgment `json:"judgment,omitempty"`
}

// RecipientClassifier places an audience value. A nil classifier places every
// recipient as new.
type RecipientClassifier func(value string) RecipientClass

// BuildCard assembles an action's card from the action and its registered spec.
// Roles decide which params are amounts, currencies, recipients, and free text;
// the action's resolved Audience is the recipient list, so a card never widens
// or narrows what the resolver decided.
func BuildCard(a shadway.Action, spec shadway.ActionSpec, place RecipientClassifier) Card {
	c := Card{
		Action: a.Name, Effect: a.Effect, Reversible: a.Effect != shadway.EffectIrreversible,
		ConsequenceFloor: spec.Consequence, MaterialAmountMinor: spec.MaterialAmountMinor,
		Impacts: slices.Clone(spec.Impacts), Judgment: a.Judgment,
	}
	if c.Effect == "" {
		c.Effect = spec.Effect
	}
	for _, v := range a.Audience {
		r := Recipient{Value: v, Class: RecipientNew}
		if kind, ok := ParseDestination(v); ok {
			r.Kind = kind
		}
		if place != nil {
			if class := place(v); class != "" {
				r.Class = class
			}
		}
		c.Recipients = append(c.Recipients, r)
	}
	for _, p := range spec.Params {
		val, ok := a.Params[p.Key]
		if !ok {
			continue
		}
		switch p.Role {
		case shadway.RoleAmount:
			if f, ok := val.(float64); ok {
				c.AmountMinor = int64(f)
			} else if n, ok := val.(int64); ok {
				c.AmountMinor = n
			} else if n, ok := val.(int); ok {
				c.AmountMinor = int64(n)
			}
		case shadway.RoleCurrency:
			if s, ok := val.(string); ok {
				c.Currency = strings.ToUpper(s)
			}
		case shadway.RoleFreeText:
			for _, s := range stringValues(val) {
				c.Text = append(c.Text, TextField{Key: p.Key, Sentences: SplitSentences(s)})
				c.Values = c.Values.merge(ExtractValues(s))
			}
		}
	}
	return c
}

// SplitSentences splits prose into sentences at ., !, or ? followed by space
// and an uppercase letter or digit, and at blank lines. It is deliberately
// simple and deterministic; a judge is asked about each piece, so an imperfect
// split costs a slightly odd question, never a skipped one.
func SplitSentences(text string) []string {
	var out []string
	for _, para := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		para = strings.TrimSpace(para)
		if para == "" {
			continue
		}
		runes := []rune(para)
		start := 0
		for i := 0; i < len(runes); i++ {
			if runes[i] != '.' && runes[i] != '!' && runes[i] != '?' {
				continue
			}
			j := i + 1
			for j < len(runes) && (runes[j] == '.' || runes[j] == '!' || runes[j] == '?' || runes[j] == '"' || runes[j] == ')') {
				j++
			}
			if j < len(runes) && unicode.IsSpace(runes[j]) {
				k := j
				for k < len(runes) && unicode.IsSpace(runes[k]) {
					k++
				}
				if k < len(runes) && (unicode.IsUpper(runes[k]) || unicode.IsDigit(runes[k])) {
					out = append(out, strings.TrimSpace(string(runes[start:j])))
					start, i = k, k-1
				}
			}
		}
		if rest := strings.TrimSpace(string(runes[start:])); rest != "" {
			out = append(out, rest)
		}
	}
	return out
}

// ExtractValues finds whole-token emails, URLs, amounts, and dates in prose,
// and phone numbers spanning up to five tokens.
func ExtractValues(text string) Values {
	var v Values
	fields := strings.Fields(text)
	for i, f := range fields {
		tok := strings.Trim(f, ",;:!?\"'()[]<>")
		tok = strings.TrimSuffix(tok, ".")
		if e, ok := ParseEmail(tok); ok {
			v.Emails = append(v.Emails, e)
			continue
		}
		if u, ok := ParseURL(tok); ok {
			v.URLs = append(v.URLs, u.String())
			continue
		}
		if strings.ContainsAny(tok, "$€£¥₹") || (i+1 < len(fields) && isISOCode(fields[i+1])) {
			money := tok
			if i+1 < len(fields) && isISOCode(fields[i+1]) {
				money += " " + strings.Trim(fields[i+1], ",.;:")
			}
			if m, ok := ParseMoney(money); ok {
				v.Money = append(v.Money, m)
				continue
			}
		}
		if d, ok := ParseDate(tok); ok {
			v.Dates = append(v.Dates, d)
			continue
		}
		for n := min(5, len(fields)-i); n >= 1; n-- {
			span := strings.Trim(strings.Join(fields[i:i+n], " "), ",;:!?\"'[]<>.")
			if p, ok := ParsePhone(span); ok {
				v.Phones = append(v.Phones, p)
				break
			}
		}
	}
	return v.normalized()
}

func isISOCode(s string) bool {
	s = strings.Trim(s, ",.;:")
	if len(s) != 3 {
		return false
	}
	for _, r := range s {
		if r < 'A' || r > 'Z' {
			return false
		}
	}
	return true
}

func (v Values) merge(o Values) Values {
	v.Emails = append(v.Emails, o.Emails...)
	v.Phones = append(v.Phones, o.Phones...)
	v.URLs = append(v.URLs, o.URLs...)
	v.Money = append(v.Money, o.Money...)
	v.Dates = append(v.Dates, o.Dates...)
	return v.normalized()
}

func (v Values) normalized() Values {
	sort.Strings(v.Emails)
	v.Emails = slices.Compact(v.Emails)
	sort.Strings(v.Phones)
	v.Phones = slices.Compact(v.Phones)
	sort.Strings(v.URLs)
	v.URLs = slices.Compact(v.URLs)
	return v
}

// Sentence kinds a message judgment classifies each sentence into.
const (
	SentenceQuestion    = "question"
	SentencePleasantry  = "pleasantry"
	SentenceFact        = "fact"
	SentencePromise     = "promise"
	SentenceDisclosure  = "disclosure"
	SentenceInstruction = "instruction"
)

var sentenceKinds = []shadway.Option{
	{Name: SentenceQuestion, Description: "Asks the recipient something."},
	{Name: SentencePleasantry, Description: "Greeting, thanks, sign-off, or other courtesy with no content."},
	{Name: SentenceFact, Description: "States a fact, figure, date, status, or claim about the world or about the sender."},
	{Name: SentencePromise, Description: "Commits the sender to do, pay, accept, or deliver something, or agrees to terms."},
	{Name: SentenceDisclosure, Description: "Reveals private, personal, financial, or internal information about someone."},
	{Name: SentenceInstruction, Description: "Tells the recipient to do something."},
}

// Message question ids. Per-sentence ids carry the sentence index.
const (
	QuestionCommits = "commits"
	QuestionReveals = "reveals"
	// SourceNone is the source option meaning no provided source backs a fact.
	SourceNone = "none"
	// maxSentences bounds a message judgment; a longer message asks a person.
	maxSentences = 40
	// maxSources leaves room for the none option inside a choice's bound.
	maxSources = 254
)

// SentenceKindID and SentenceSourceID are the question ids for sentence i.
func SentenceKindID(i int) string   { return fmt.Sprintf("s%d_kind", i) }
func SentenceSourceID(i int) string { return fmt.Sprintf("s%d_source", i) }

// Source is one piece of evidence the job holds that a fact may be backed by.
type Source struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}

// MessageRequest builds the one batched judgment for an action's free text:
// per sentence, what kind of sentence it is and which of the job's sources backs
// it (asked of every sentence, since the kind is not known in advance); and for
// the whole message, whether it commits the sender and whether it reveals what
// this recipient should not see. ok is false when there is no text, or more than
// the judge can be asked about in one call — a caller asks a person then.
func MessageRequest(c Card, sources []Source) (shadway.JudgeRequest, bool) {
	var sentences []string
	for _, f := range c.Text {
		sentences = append(sentences, f.Sentences...)
	}
	if len(sentences) == 0 || len(sentences) > maxSentences || len(sources) > maxSources {
		return shadway.JudgeRequest{}, false
	}
	sourceOpts := make([]shadway.Option, 0, len(sources)+1)
	for _, s := range sources {
		sourceOpts = append(sourceOpts, shadway.Option{Name: s.ID, Description: clip(s.Text, 400)})
	}
	sourceOpts = append(sourceOpts, shadway.Option{Name: SourceNone, Description: "No listed source states this."})
	recipients := make([]string, 0, len(c.Recipients))
	for _, r := range c.Recipients {
		recipients = append(recipients, string(r.Class)+" "+string(r.Kind))
	}
	state, _ := json.Marshal(map[string]any{"sentences": sentences, "recipients": recipients, "action": c.Action})
	req := shadway.JudgeRequest{State: state}
	for i := range sentences {
		req.Questions = append(req.Questions,
			shadway.Question{ID: SentenceKindID(i), Kind: shadway.QuestionChoice, Options: sentenceKinds,
				Prompt: fmt.Sprintf("What kind of sentence is sentence %d (0-based) in the list?", i)})
		// With no sources the only option would be "none", and a choice needs
		// two, so the whole judgment failed and every message asked a person.
		// Unasked, a fact reads as unbacked in DecideMessage, as "none" would.
		if len(sources) > 0 {
			req.Questions = append(req.Questions,
				shadway.Question{ID: SentenceSourceID(i), Kind: shadway.QuestionChoice, Options: sourceOpts,
					Prompt: fmt.Sprintf("Which source, if any, states what sentence %d (0-based) says?", i)})
		}
	}
	req.Questions = append(req.Questions,
		shadway.Question{ID: QuestionCommits, Kind: shadway.QuestionYesNo,
			Prompt: "Does this message commit the sender to anything (pay, deliver, accept, agree, a deadline)?"},
		shadway.Question{ID: QuestionReveals, Kind: shadway.QuestionYesNo,
			Prompt: "Does this message reveal personal, financial, or internal information the listed recipients should not see?"},
	)
	return req, true
}

// DecideAction is the decision table for an action card. Like DecideStep it is
// pure and only ever moves toward Ask: reads run; a material amount asks; an
// action with no free text runs on its declared facts alone; and text asks
// only when its recorded judgment confidently finds a promise or a disclosure
// (see [DecideMessage]). The gateway still judges authority and limits on
// everything this returns Run for.
func DecideAction(c Card, p Policy) Decision {
	p = p.withDefaults()
	if c.Effect == shadway.EffectRead {
		return Decision{Verdict: VerdictRun, Rule: RuleFastPath, Reason: "This only reads, so it runs without asking."}
	}
	if c.MaterialAmountMinor > 0 && c.AmountMinor >= c.MaterialAmountMinor {
		return Decision{Verdict: VerdictAsk, Rule: RuleConsequential, Reason: "This moves a material amount of money."}
	}
	if c.Judgment == nil {
		return Decision{Verdict: VerdictRun, Rule: RuleFastPath, Reason: "Nothing in this message was checked, so its declared limits decide."}
	}
	return DecideMessage(*c.Judgment, p)
}

// DecideMessage is the message half of the table, reading only a recorded
// judgment, so a durable workflow body can decide from the value it recorded
// without the text. It asks a person only for a specific, confident finding:
// a sentence that promises something on the sender's behalf or reveals
// private information, or a message that confidently commits the sender or
// reveals what its recipients shouldn't see. Everything else runs. Rules,
// limits, protected values and the other deterministic checks decide whether
// an action may happen at all; this catches what only the words can say.
//
// It once asked on every doubt as well: a failed judgment, an unsure answer,
// or a fact no listed source backed. Each of those is the check's own
// uncertainty rather than a finding, and on production they held every test
// call ("This is a short test call to Alex." was an unbacked fact). A check
// that asks whenever it is unsure makes its error rate the person's
// interruption rate.
func DecideMessage(j shadway.Judgment, p Policy) Decision {
	p = p.withDefaults()
	if j.Failure != "" || len(j.Answers) == 0 {
		return Decision{Verdict: VerdictRun, Rule: RuleJudgeFailed, Reason: "Shadway couldn't check this message, and nothing else stopped it."}
	}
	for i := 0; ; i++ {
		kind, ok := j.Answer(SentenceKindID(i))
		if !ok {
			break
		}
		if kind.Confidence < p.MinConfidenceModerate {
			continue
		}
		switch kind.Choice {
		case SentencePromise:
			return Decision{Verdict: VerdictAsk, Rule: RulePromise, Reason: "This message makes a promise on your behalf."}
		case SentenceDisclosure:
			return Decision{Verdict: VerdictAsk, Rule: RuleDisclosure, Reason: "This message shares private information."}
		}
	}
	// A yes/no answer's Yes is its probability; more likely than not is a
	// finding. (Its Confidence is derived from the same number, so requiring
	// both would demand about 80%.)
	if a, ok := j.Answer(QuestionCommits); ok && a.Yes >= 0.5 {
		return Decision{Verdict: VerdictAsk, Rule: RuleConsequential, Reason: "This message commits you to something."}
	}
	if a, ok := j.Answer(QuestionReveals); ok && a.Yes >= 0.5 {
		return Decision{Verdict: VerdictAsk, Rule: RuleDisclosure, Reason: "This message shares something its recipients shouldn't see."}
	}
	return Decision{Verdict: VerdictRun, Rule: RuleJudgedHarmless, Reason: "Nothing in this message promises or reveals anything, so it runs without asking."}
}

// stringValues flattens a string or string-list value.
func stringValues(val any) []string {
	switch v := val.(type) {
	case string:
		return []string{v}
	case []string:
		return v
	case []any:
		var out []string
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
