// Package rulewriter turns a rule a person types ("ask Legal before signing
// anything") into the fields the guard enforces. The model only proposes
// fields; the rules package validates them and renders the sentence the
// person confirms, so what they read is what is enforced. A rule the fields
// cannot express is refused with the reason, never approximated.
package rulewriter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
)

// maxRounds bounds how often the model may fix a rule the validator refused.
const maxRounds = 3

// Named is something the model may refer to by id.
type Named struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Workspace is what the model knows about the workspace a rule is for.
type Workspace struct {
	Name string `json:"name"`
	// You is the user id of the person typing the rule, so "me" can name
	// them; empty when an API key writes it.
	You string `json:"you,omitempty"`
	// Currency is the workspace's money unit, for amounts.
	Currency string `json:"currency"`
	// TimeZone is the workspace's IANA time zone, for hours.
	TimeZone string  `json:"time_zone,omitempty"`
	People   []Named `json:"people"`
	Teams    []Named `json:"teams"`
	Lists    []Named `json:"company_lists"`
	Apps     []Named `json:"apps"`
}

// Draft is a rule written from a sentence.
type Draft struct {
	Rule rules.Rule
	// Note is Shadway's one line about what it assumed, such as who answers
	// when the sentence did not say.
	Note string
}

// Writer writes rules from sentences.
type Writer struct {
	models *modeldriver.Registry
	model  string
}

// New builds a writer over a model.
func New(models *modeldriver.Registry, model string) (*Writer, error) {
	if models == nil || model == "" {
		return nil, errors.New("rulewriter: a model registry and model are required")
	}
	return &Writer{models: models, model: model}, nil
}

// CannotError is a sentence the rule fields cannot express. Reason says why,
// for the person.
type CannotError struct{ Reason string }

func (e *CannotError) Error() string { return "rulewriter: " + e.Reason }

// Write turns a sentence into a rule. It returns a *CannotError when the
// sentence asks for something rules cannot check.
func (w *Writer) Write(ctx context.Context, sentence string, ws Workspace) (Draft, error) {
	sentence = strings.TrimSpace(sentence)
	if sentence == "" || len([]rune(sentence)) > 500 {
		return Draft{}, &CannotError{Reason: "Write the rule in one sentence of at most 500 characters."}
	}
	driver, model, err := w.models.Resolve(w.model)
	if err != nil {
		return Draft{}, fmt.Errorf("rulewriter: resolve model: %w", err)
	}
	wsDoc, err := json.Marshal(ws)
	if err != nil {
		return Draft{}, fmt.Errorf("rulewriter: encode workspace: %w", err)
	}
	messages := []modeldriver.Message{{
		Role:    modeldriver.RoleUser,
		Content: "Workspace:\n" + string(wsDoc) + "\n\nThe rule the person typed:\n" + sentence,
	}}
	for range maxRounds {
		completion, err := driver.Plan(ctx, modeldriver.Request{
			Model: model, System: systemPrompt, Messages: messages,
			Tools: tools, RequireTool: true, MaxTokens: 2048,
			// Filling a closed set of fields needs no hidden reasoning, and with
			// it a reply takes over ten seconds while the person waits. The
			// rule is validated after either way.
			ReasoningEffort: "none",
		})
		if err != nil {
			return Draft{}, fmt.Errorf("rulewriter: infer: %w", err)
		}
		if len(completion.ToolCalls) != 1 {
			messages = append(messages, modeldriver.Message{Role: modeldriver.RoleUser, Content: "Call exactly one tool: rule or cannot."})
			continue
		}
		call := completion.ToolCalls[0]
		messages = append(messages, modeldriver.Message{Role: modeldriver.RoleAssistant, Content: call.Name + " " + string(call.Input)})
		if call.Name == toolCannot {
			var c struct {
				Reason string `json:"reason"`
			}
			_ = json.Unmarshal(call.Input, &c)
			return Draft{}, &CannotError{Reason: strings.TrimSpace(c.Reason)}
		}
		var p struct {
			rules.Rule
			Note string `json:"note"`
		}
		if err := json.Unmarshal(call.Input, &p); err != nil {
			messages = append(messages, modeldriver.Message{Role: modeldriver.RoleUser, Content: "That rule could not be read: " + err.Error()})
			continue
		}
		p.Rule.ID = "rul_draft"
		if err := p.Rule.Validate(); err != nil {
			messages = append(messages, modeldriver.Message{Role: modeldriver.RoleUser, Content: "That rule cannot be enforced as written: " + err.Error() + ". Fix it, or call cannot."})
			continue
		}
		if err := known(p.Rule, ws); err != nil {
			messages = append(messages, modeldriver.Message{Role: modeldriver.RoleUser, Content: err.Error() + " Use only ids from the workspace, or call cannot."})
			continue
		}
		p.Rule.ID = ""
		return Draft{Rule: p.Rule, Note: strings.TrimSpace(p.Note)}, nil
	}
	return Draft{}, &CannotError{Reason: "Shadway couldn't turn that into a rule it can check. Try saying what Shadway does, and when it should ask."}
}

// known refuses ids the workspace does not have: the model may not invent a
// person, team or list.
func known(r rules.Rule, ws Workspace) error {
	has := func(list []Named, id string) bool {
		for _, n := range list {
			if n.ID == id {
				return true
			}
		}
		return false
	}
	for _, a := range []*rules.Answerer{r.Answerer, r.Backup} {
		if a == nil {
			continue
		}
		if a.Kind == rules.AnswererPerson && !has(ws.People, a.Ref) {
			return fmt.Errorf("No person has id %q.", a.Ref)
		}
		if a.Kind == rules.AnswererTeam && !has(ws.Teams, a.Ref) {
			return fmt.Errorf("No team has id %q.", a.Ref)
		}
	}
	for _, p := range r.Scope.People {
		if !has(ws.People, p) {
			return fmt.Errorf("No person has id %q.", p)
		}
	}
	for _, t := range r.Scope.Teams {
		if !has(ws.Teams, t) {
			return fmt.Errorf("No team has id %q.", t)
		}
	}
	if rc := r.Conditions.Reaching; rc != nil {
		for _, l := range rc.Lists {
			if !has(ws.Lists, l) {
				return fmt.Errorf("No company list has id %q.", l)
			}
		}
	}
	return nil
}
