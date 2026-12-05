package shadway

import (
	"errors"
	"fmt"
	"net/mail"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Ask limits. They keep a question readable on a phone and in a text
// message, and bound what a model can put in front of a person.
const (
	MaxAskHeadline   = 160
	MaxAskWhy        = 600
	MaxAskNext       = 200
	MaxAskFacts      = 6
	MaxFactLabel     = 40
	MaxFactValue     = 120
	MinAskChoices    = 2
	MaxAskChoices    = 4
	MaxChoiceLabel   = 80
	MaxChoiceDetail  = 160
	MaxChoiceValue   = 40
	MaxChoiceWarning = 120
	MaxAnswerText    = 2000
	MaxAnswerNote    = 1000
)

// Ask is a decision a job asks a person while it keeps working: what
// changed, the options, and what happens after. The same question renders in
// the app, in email, on the answer page and in a text, so every field is
// plain text.
type Ask struct {
	// Headline is the question itself ("Priya can only do Oct 20. Book it?").
	Headline string `json:"headline"`
	// Why is the context a person needs to answer, in a sentence or two.
	Why string `json:"why,omitempty"`
	// Facts are label/value rows the answer page shows (deadline, who is free).
	Facts []AskFact `json:"facts,omitempty"`
	// Choices are the numbered options, in the order shown.
	Choices []AskChoice `json:"choices"`
	// NoOther hides "Something else". By default a person may always answer
	// in their own words instead of picking a choice.
	NoOther bool `json:"no_other,omitempty"`
	// Next says what Shadway does right after the answer.
	Next string `json:"next,omitempty"`
	// DueAt is when an answer stops being useful. Zero uses the runtime's
	// default wait.
	DueAt time.Time `json:"due_at,omitzero"`
	// DueIn is a deadline relative to when the question is asked, for a
	// caller with no clock (a model). The runtime anchors it; DueAt wins when
	// both are set.
	DueIn time.Duration `json:"due_in,omitempty"`
	// To, when set, puts the question to someone outside the workspace (a
	// vendor, a candidate) by email instead of to the workspace's people.
	To *AskRecipient `json:"to,omitempty"`
}

// AskRecipient is someone outside the workspace a question is put to.
type AskRecipient struct {
	Email string `json:"email"`
	Name  string `json:"name,omitempty"`
}

// AskFact is one label/value row of context.
type AskFact struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// AskChoice is one option. ID is its number as shown ("1", "2"), which
// is also what a person replies by email or text.
type AskChoice struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Detail string `json:"detail,omitempty"`
	// Value is the short value the choice commits to (a date, an amount).
	Value string `json:"value,omitempty"`
	// Suggested marks the option Shadway recommends; at most one.
	Suggested bool `json:"suggested,omitempty"`
	// Warning names a rule or deadline the option breaks ("3 days after your
	// deadline").
	Warning string `json:"warning,omitempty"`
}

// AskAnswer is how a person settled a question: one choice, or their own words.
type AskAnswer struct {
	ChoiceID string `json:"choice_id,omitempty"`
	Text     string `json:"text,omitempty"`
	// Note is optional extra guidance alongside a choice.
	Note string `json:"note,omitempty"`
	// Channel is where the answer came from: app, link, email, sms.
	Channel    string    `json:"channel"`
	AnsweredBy string    `json:"answered_by,omitempty"`
	AnsweredAt time.Time `json:"answered_at,omitzero"`
}

// AskAnswer channels.
const (
	AnswerChannelApp   = "app"
	AnswerChannelLink  = "link"
	AnswerChannelEmail = "email"
	AnswerChannelSMS   = "sms"
)

// ErrInvalidAsk wraps every reason a question is refused.
var ErrInvalidAsk = errors.New("invalid question")

// ErrInvalidAnswer wraps every reason an answer is refused.
var ErrInvalidAnswer = errors.New("invalid answer")

// Normalize trims every field and numbers the choices "1".."n" in order, so
// the ids a person replies with never depend on what a model chose to call
// them. It returns the normalized copy; the receiver is not modified.
func (q Ask) Normalize() Ask {
	out := Ask{
		Headline: strings.TrimSpace(q.Headline),
		Why:      strings.TrimSpace(q.Why),
		NoOther:  q.NoOther,
		Next:     strings.TrimSpace(q.Next),
		DueAt:    q.DueAt,
		DueIn:    q.DueIn,
	}
	if q.To != nil {
		out.To = &AskRecipient{Email: strings.ToLower(strings.TrimSpace(q.To.Email)), Name: strings.TrimSpace(q.To.Name)}
	}
	for _, f := range q.Facts {
		out.Facts = append(out.Facts, AskFact{Label: strings.TrimSpace(f.Label), Value: strings.TrimSpace(f.Value)})
	}
	for i, c := range q.Choices {
		out.Choices = append(out.Choices, AskChoice{
			ID:        strconv.Itoa(i + 1),
			Label:     strings.TrimSpace(c.Label),
			Detail:    strings.TrimSpace(c.Detail),
			Value:     strings.TrimSpace(c.Value),
			Suggested: c.Suggested,
			Warning:   strings.TrimSpace(c.Warning),
		})
	}
	return out
}

// Validate reports whether a normalized question can be put to a person.
func (q Ask) Validate() error {
	if err := bounded("headline", q.Headline, 1, MaxAskHeadline); err != nil {
		return err
	}
	if err := bounded("why", q.Why, 0, MaxAskWhy); err != nil {
		return err
	}
	if err := bounded("next", q.Next, 0, MaxAskNext); err != nil {
		return err
	}
	if len(q.Facts) > MaxAskFacts {
		return fmt.Errorf("%w: at most %d facts", ErrInvalidAsk, MaxAskFacts)
	}
	for i, f := range q.Facts {
		if err := bounded(fmt.Sprintf("facts[%d].label", i), f.Label, 1, MaxFactLabel); err != nil {
			return err
		}
		if err := bounded(fmt.Sprintf("facts[%d].value", i), f.Value, 1, MaxFactValue); err != nil {
			return err
		}
	}
	if len(q.Choices) < MinAskChoices || len(q.Choices) > MaxAskChoices {
		return fmt.Errorf("%w: between %d and %d choices", ErrInvalidAsk, MinAskChoices, MaxAskChoices)
	}
	suggested := 0
	labels := make(map[string]bool, len(q.Choices))
	for i, c := range q.Choices {
		if c.ID != strconv.Itoa(i+1) {
			return fmt.Errorf("%w: choices must be numbered in order", ErrInvalidAsk)
		}
		field := fmt.Sprintf("choices[%d]", i)
		if err := bounded(field+".label", c.Label, 1, MaxChoiceLabel); err != nil {
			return err
		}
		if err := bounded(field+".detail", c.Detail, 0, MaxChoiceDetail); err != nil {
			return err
		}
		if err := bounded(field+".value", c.Value, 0, MaxChoiceValue); err != nil {
			return err
		}
		if err := bounded(field+".warning", c.Warning, 0, MaxChoiceWarning); err != nil {
			return err
		}
		key := strings.ToLower(c.Label)
		if labels[key] {
			return fmt.Errorf("%w: two choices say %q", ErrInvalidAsk, c.Label)
		}
		labels[key] = true
		if c.Suggested {
			suggested++
		}
	}
	if suggested > 1 {
		return fmt.Errorf("%w: at most one suggested choice", ErrInvalidAsk)
	}
	if q.To != nil {
		if _, err := mail.ParseAddress(q.To.Email); err != nil || strings.ContainsAny(q.To.Email, " <>,") {
			return fmt.Errorf("%w: to.email is not an email address", ErrInvalidAsk)
		}
		if err := bounded("to.name", q.To.Name, 0, 120); err != nil {
			return err
		}
	}
	return nil
}

// Choice returns the choice with id, and false when there is none.
func (q Ask) Choice(id string) (AskChoice, bool) {
	for _, c := range q.Choices {
		if c.ID == id {
			return c, true
		}
	}
	return AskChoice{}, false
}

// ValidateAnswer reports whether a settles q: exactly one of a known choice
// or the person's own words (when the question allows them), within bounds.
func (q Ask) ValidateAnswer(a AskAnswer) error {
	text := strings.TrimSpace(a.Text)
	switch {
	case a.ChoiceID != "" && text != "":
		return fmt.Errorf("%w: pick a choice or write an answer, not both", ErrInvalidAnswer)
	case a.ChoiceID != "":
		if _, ok := q.Choice(a.ChoiceID); !ok {
			return fmt.Errorf("%w: no choice %q", ErrInvalidAnswer, a.ChoiceID)
		}
	case text != "":
		if q.NoOther {
			return fmt.Errorf("%w: this question needs one of its choices", ErrInvalidAnswer)
		}
		if utf8.RuneCountInString(text) > MaxAnswerText {
			return fmt.Errorf("%w: answer is longer than %d characters", ErrInvalidAnswer, MaxAnswerText)
		}
	default:
		return fmt.Errorf("%w: pick a choice or write an answer", ErrInvalidAnswer)
	}
	if utf8.RuneCountInString(a.Note) > MaxAnswerNote {
		return fmt.Errorf("%w: note is longer than %d characters", ErrInvalidAnswer, MaxAnswerNote)
	}
	switch a.Channel {
	case AnswerChannelApp, AnswerChannelLink, AnswerChannelEmail, AnswerChannelSMS:
	default:
		return fmt.Errorf("%w: unknown channel %q", ErrInvalidAnswer, a.Channel)
	}
	return nil
}

func bounded(field, value string, lo, hi int) error {
	n := utf8.RuneCountInString(value)
	if n < lo {
		return fmt.Errorf("%w: %s is required", ErrInvalidAsk, field)
	}
	if n > hi {
		return fmt.Errorf("%w: %s is longer than %d characters", ErrInvalidAsk, field, hi)
	}
	return nil
}
