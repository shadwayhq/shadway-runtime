package recipe

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// An action has two versions. Its contract is what it promises a job that
// calls it; its implementation is how it keeps that promise. A job keeps the
// contract it started with and takes new implementations of it as they are
// published, so anything a job could come to rely on has to be in the
// contract:
//
//   - the inputs it takes and the results it returns;
//   - its preconditions, the cases it accepts;
//   - its effects, derived from its steps: what kinds of change it makes,
//     whether it moves money, whether a change cannot be undone, whether it
//     reaches people;
//   - its guarantees, and every fixed value its writes put in a record.
//
// A fixed value is one a write sets that does not come from an input, such as
// a renewal term of 12 months. It is part of what the action does, so changing
// it is a contract change, and publish refuses a fixed value no guarantee
// states. A fixed location (the folder a file goes to, the sheet a row is
// added to) is how the action works, not what it promises; connectors mark
// which of their parameters are locations.
//
// The graph, the apps, mappings from inputs, the repeat strategy, the Verify
// procedure, and the action's name and description are the implementation.

// ContractSpec is the part of an action's contract its author states: the
// rest is derived from the steps.
type ContractSpec struct {
	Preconditions []Precondition `json:"preconditions,omitempty"`
	Guarantees    []Guarantee    `json:"guarantees,omitempty"`
}

// Precondition is a case the action accepts, as a yes/no formula over its
// inputs. A call whose inputs fail it is refused before any step runs, and a
// job looking for an action skips one whose preconditions its values fail.
type Precondition struct {
	Formula string `json:"formula"`
	// Message says what is wrong when the formula is false.
	Message string `json:"message"`
}

// Guarantee is a promise about the records a write leaves behind, stated in
// the action's own terms and resting on named values of that write. Its
// write is always checked by a Verify step.
type Guarantee struct {
	// Statement is the promise in plain words ("Renews for 12 months").
	Statement string `json:"statement"`
	// Write is the step whose values carry it.
	Write string `json:"write"`
	// Fields are the values of that step it rests on ("values.Term").
	Fields []string `json:"fields"`
}

// Contract is an action's contract as a published revision records it.
type Contract struct {
	Inputs        []Field         `json:"inputs"`
	Outputs       []Field         `json:"outputs"`
	Preconditions []Precondition  `json:"preconditions"`
	Effects       ContractEffects `json:"effects"`
	Guarantees    []GuaranteeTerm `json:"guarantees"`
}

// ContractEffects are what an action's changes do, derived from its steps
// and the connectors they use, never declared.
type ContractEffects struct {
	// Types is every kind of change the action can make.
	Types []EffectType `json:"types"`
	// MovesMoney reports a write that carries an amount or commits money.
	MovesMoney bool `json:"moves_money"`
	// Irreversible reports a change that cannot be taken back.
	Irreversible bool `json:"irreversible"`
	// ContactsPeople reports a change that reaches someone: a message, a
	// share, an invitation.
	ContactsPeople bool `json:"contacts_people"`
}

// GuaranteeTerm is a guarantee with the formulas of the values it rests on,
// so changing a fixed value changes the contract even when the statement's
// words stay the same.
type GuaranteeTerm struct {
	Statement string            `json:"statement"`
	Terms     map[string]string `json:"terms"`
}

// ContractOf derives an action's contract from its stamped graph. children
// reads the effects of an action a Use-action step runs, which are part of
// this action's effects; nil leaves them out.
func ContractOf(g Graph, facts ConnectorFacts, children func(name string) (ContractEffects, bool)) Contract {
	sum := Summarize(KindAction, g)
	c := Contract{
		Inputs: nonNilFields(sum.Inputs), Outputs: nonNilFields(sum.Outputs),
		Preconditions: []Precondition{}, Guarantees: []GuaranteeTerm{},
	}
	types := map[EffectType]bool{}
	for _, n := range g.Nodes {
		switch {
		case n.Type == NodeUseAction:
			if children == nil {
				continue
			}
			if e, ok := children(n.Action); ok {
				for _, t := range e.Types {
					types[t] = true
				}
				c.Effects.MovesMoney = c.Effects.MovesMoney || e.MovesMoney
				c.Effects.Irreversible = c.Effects.Irreversible || e.Irreversible
				c.Effects.ContactsPeople = c.Effects.ContactsPeople || e.ContactsPeople
			}
			continue
		case !n.IsWrite():
			continue
		}
		t := n.Effect()
		if t != "" {
			types[t] = true
		}
		if (n.Write != nil && n.Write.Amount != "") || t == EffectTypeCommitMoney {
			c.Effects.MovesMoney = true
		}
		if n.WriteEffect() == EffectIrreversible || t == EffectTypeSend || t == EffectTypeCommitMoney || t == EffectTypeDelete {
			c.Effects.Irreversible = true
		}
		if t == EffectTypeSend || reachesPeople(n, facts) {
			c.Effects.ContactsPeople = true
		}
	}
	for t := range types {
		c.Effects.Types = append(c.Effects.Types, t)
	}
	slices.Sort(c.Effects.Types)
	if c.Effects.Types == nil {
		c.Effects.Types = []EffectType{}
	}
	if g.Contract != nil {
		c.Preconditions = append(c.Preconditions, g.Contract.Preconditions...)
		for _, gu := range g.Contract.Guarantees {
			term := GuaranteeTerm{Statement: gu.Statement, Terms: map[string]string{}}
			if n, ok := g.Node(gu.Write); ok {
				for _, f := range gu.Fields {
					term.Terms[f] = valueFormula(n, f)
				}
			}
			c.Guarantees = append(c.Guarantees, term)
		}
	}
	slices.SortFunc(c.Guarantees, func(a, b GuaranteeTerm) int { return cmp.Compare(a.Statement, b.Statement) })
	return c
}

// Hash is the contract's fingerprint: equal for two revisions exactly when a
// job could not tell their promises apart.
func (c Contract) Hash() (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("recipe: encode contract: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// fixedValue is a value a step sets that no input or earlier step supplies.
type fixedValue struct {
	node, key, formula string
}

// fixedContent lists the fixed values a graph's changes put in records:
// literal values of writes other than locations, the fixed inputs a
// Use-action step passes, and the goal of a website step that may change
// something. Without facts every write value counts, since no parameter is
// known to be a location.
func fixedContent(g Graph, facts ConnectorFacts) []fixedValue {
	var out []fixedValue
	for _, n := range g.Nodes {
		var values map[string]string
		switch {
		case n.Type == NodeUseAction:
			values = n.Values
		case n.Type == NodeUseWebsite && n.IsWrite() && n.Website != nil:
			values = map[string]string{"objective": n.Website.Objective}
		case n.IsWrite():
			values = n.Values
		default:
			continue
		}
		loc := locations(n, facts)
		for _, key := range sortedKeys(values) {
			top, _, _ := strings.Cut(key, ".")
			if loc[top] || !literal(values[key]) {
				continue
			}
			out = append(out, fixedValue{node: n.ID, key: key, formula: values[key]})
		}
	}
	return out
}

// literal reports a formula that reads no step: its value is the same on
// every run.
func literal(src string) bool {
	x, err := ParseExpr(src)
	return err == nil && len(x.Refs()) == 0
}

func locations(n Node, facts ConnectorFacts) map[string]bool {
	if facts == nil || n.Connector == nil {
		return nil
	}
	op, operation := connectorOp(n)
	f, ok := facts(n.Connector.Connector, n.Connector.Object, op, operation)
	if !ok {
		return nil
	}
	return f.Location
}

func reachesPeople(n Node, facts ConnectorFacts) bool {
	if facts == nil || n.Connector == nil {
		return false
	}
	op, operation := connectorOp(n)
	f, ok := facts(n.Connector.Connector, n.Connector.Object, op, operation)
	if !ok {
		return false
	}
	for key := range n.Values {
		top, _, _ := strings.Cut(key, ".")
		if f.Recipients[top] {
			return true
		}
	}
	return false
}

// valueFormula is the formula a step sets a value with, or for a website
// step its goal.
func valueFormula(n Node, key string) string {
	if n.Type == NodeUseWebsite && key == "objective" && n.Website != nil {
		return n.Website.Objective
	}
	return n.Values[key]
}

func nonNilFields(fs []Field) []Field {
	if fs == nil {
		return []Field{}
	}
	return fs
}
