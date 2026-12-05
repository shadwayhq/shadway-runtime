// Package author is how Shadway makes and changes its own actions. A job
// that needs a reusable capability asks for one; a person changes an action
// by saying what should be different. Either way a model proposes the whole
// action and two separate gates decide whether it is published:
//
//   - The hard checks are the ones publishing always runs: every field
//     resolves, every effect is derived from a connector, every write has a
//     Verify step and a repeat strategy, every fixed value is stated by a
//     guarantee, actions using actions do not loop, every app is known. No
//     model output passes or skips them.
//   - The judgment checks are the classifier judge's: is this a coherent
//     business task, reusable, with general inputs, and does the
//     description match the steps. The judge can only reject; a pass never
//     overrides a hard check, and without a judge the hard checks decide
//     alone.
//
// A proposal that fails either gate goes back to the model with the reasons,
// for a bounded number of rounds.
package author

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/admission"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// maxRounds bounds the proposals one request may take.
const maxRounds = 6

// maxOutputTokens is room for a whole action in one reply: a graph of a
// dozen steps with titles, its contract, and a reasoning model's thinking.
// At 8192 the replies of a working model were cut off mid-graph.
const maxOutputTokens = 32_000

// rejectBelow is the probability of yes under which a judgment question
// rejects a proposal. Unsure answers do not reject: the judge can only stop
// an action it is confident is wrong.
const rejectBelow = 0.3

// Request is what to make or change.
type Request struct {
	OrgID string
	Mode  string
	// Task is the capability a job needs ("submit an invoice in Coupa"), or
	// the change a person asked for.
	Task string
	// Why is the job's reason for needing it. Empty for a person's change.
	Why string
	// CapabilityID is the action to change. Empty makes a new one.
	CapabilityID string
	// ActorID publishes the revision.
	ActorID string
	// MandateID is the job that asked, when a job did.
	MandateID string
	// OperationID is the make or change operation the author runs in. Its
	// model calls are admitted and billed under it and the workspace.
	OperationID string
}

// Result is what the author did.
type Result struct {
	Published bool
	Name      string
	Revision  storage.PublishedRevision
	// Summary says in plain words what the action does, or what changed.
	Summary string
	// Reason says why nothing was published.
	Reason string
}

// Recipes is the publishing the author runs its proposals through.
type Recipes interface {
	Check(ctx context.Context, orgID, mode, name, description string, raw []byte) (recipe.Graph, error)
	PublishAction(ctx context.Context, orgID, mode string, n service.NewAction) (storage.PublishedRevision, error)
	PublishRevision(ctx context.Context, orgID, mode, capabilityID string, r service.RevisionRequest) (storage.PublishedRevision, error)
}

// Deps are the author's collaborators. Judge may be nil.
type Deps struct {
	Store   *storage.Store
	Recipes Recipes
	Models  *modeldriver.Registry
	Model   string
	Judge   shadway.Judge
	// Apps describes the workspace's connected apps for the model.
	Apps func(ctx context.Context, orgID, mode string) ([]App, error)
}

// Author makes and changes actions.
type Author struct{ d Deps }

// New builds the author.
func New(d Deps) (*Author, error) {
	if d.Store == nil || d.Recipes == nil || d.Models == nil || d.Model == "" || d.Apps == nil {
		return nil, errors.New("author: Store, Recipes, Models, Model and Apps are required")
	}
	return &Author{d: d}, nil
}

// proposal is one action the model proposed.
type proposal struct {
	Name        string          `json:"name"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	Graph       json.RawMessage `json:"graph"`
	Summary     string          `json:"summary"`
}

// Author runs one request to the end: a published action, or the reason
// there is none.
func (a *Author) Author(ctx context.Context, req Request) (Result, error) {
	// Every model call is the workspace's: the admission decorator refuses
	// one that names no workspace.
	ctx = admission.WithIdentity(ctx, admission.Identity{OrgID: req.OrgID, Mode: req.Mode, OperationID: req.OperationID})
	in, err := a.input(ctx, req)
	if err != nil {
		return Result{}, err
	}
	driver, model, err := a.d.Models.Resolve(a.d.Model)
	if err != nil {
		return Result{}, fmt.Errorf("author: resolve model: %w", err)
	}
	messages := []modeldriver.Message{{Role: modeldriver.RoleUser, Content: in.prompt()}}
	offered, effort := tools, ""
	if req.CapabilityID != "" {
		// A change is usually a small edit: the model writes only what
		// differs, without hidden reasoning, which on a reasoning model cost
		// most of a minute even at low effort. The hard checks still run.
		offered, effort = changeTools, "none"
	}
	var last []string
	for round := 1; round <= maxRounds; round++ {
		started := time.Now()
		completion, err := driver.Plan(ctx, modeldriver.Request{
			Model: model, System: systemPrompt, Messages: messages,
			Tools: offered, RequireTool: true, MaxTokens: maxOutputTokens, ReasoningEffort: effort,
		})
		slog.InfoContext(ctx, "author: reply", "operation", req.OperationID, "round", round, "seconds", time.Since(started).Seconds(), "output_tokens", outputTokens(completion))
		if err != nil {
			// A reply cut off or garbled is one bad try, not the end of the
			// request: models are not deterministic, and the next try is
			// usually whole.
			if !modeldriver.ClassOf(err).Retriable() || ctx.Err() != nil {
				return Result{}, fmt.Errorf("author: infer: %w", err)
			}
			slog.InfoContext(ctx, "author: reply unusable", "operation", req.OperationID, "round", round, "error", err)
			last = []string{"the model's reply was cut off or could not be read"}
			// The model's reply was never recorded, so this joins the last
			// message rather than following it: vendors want turns to alternate.
			messages[len(messages)-1].Content += "\n\nYour last reply was cut off or could not be read. Propose the whole action again, keeping titles and descriptions short."
			continue
		}
		if len(completion.ToolCalls) != 1 {
			messages = append(messages, modeldriver.Message{Role: modeldriver.RoleUser, Content: "Call exactly one tool: propose or give_up."})
			continue
		}
		call := completion.ToolCalls[0]
		messages = append(messages, modeldriver.Message{Role: modeldriver.RoleAssistant, Content: fmt.Sprintf("%s %s", call.Name, call.Input)})
		if call.Name == toolGiveUp {
			var g struct {
				Reason string `json:"reason"`
			}
			_ = json.Unmarshal(call.Input, &g)
			return Result{Reason: strings.TrimSpace(g.Reason)}, nil
		}
		var p proposal
		if call.Name == toolEdit && req.CapabilityID != "" {
			var e edit
			if err := json.Unmarshal(call.Input, &e); err != nil {
				messages = append(messages, feedback("The edit is not valid JSON: "+err.Error()))
				continue
			}
			var problems []string
			if p, problems = e.apply(in); len(problems) > 0 {
				last = problems
				messages = append(messages, feedback("The edit could not be applied. Fix these and edit again:\n- "+strings.Join(problems, "\n- ")))
				continue
			}
		} else if err := json.Unmarshal(call.Input, &p); err != nil {
			messages = append(messages, feedback("The proposal is not valid JSON: "+err.Error()))
			continue
		}
		if req.CapabilityID != "" {
			// A change keeps the action's identity, and its title unless the
			// change renames it.
			p.Name = in.name
			if strings.TrimSpace(p.Title) == "" {
				p.Title = in.title
			}
		}
		res, problems, err := a.publish(ctx, req, in, p)
		if errors.Is(err, storage.ErrRevisionConflict) {
			// The change was written against a revision that is no longer
			// current; publishing it would undo someone else's.
			return Result{Reason: "Someone else changed the action while this change was being made. Ask again to change the newer version."}, nil
		}
		if err != nil {
			return Result{}, err
		}
		if len(problems) == 0 {
			return res, nil
		}
		// What the checks refused is the only trace of why an action could
		// not be made, so it is logged as well as fed back.
		slog.InfoContext(ctx, "author: proposal refused", "operation", req.OperationID, "round", round, "problems", problems)
		last = problems
		messages = append(messages, feedback("It was not published. Fix these and propose the whole action again:\n- "+strings.Join(problems, "\n- ")))
	}
	reason := fmt.Sprintf("No version passed the checks in %d tries.", maxRounds)
	if len(last) > 0 {
		reason += " The last one failed because: " + last[0]
	}
	return Result{Reason: reason}, nil
}

// publish runs a proposal through the hard checks, then the judgment checks,
// then publishes it. problems are what to tell the model when it is refused.
func (a *Author) publish(ctx context.Context, req Request, in input, p proposal) (Result, []string, error) {
	graph, problems := formulas(p.Graph)
	if len(problems) > 0 {
		return Result{}, problems, nil
	}
	p.Graph = graph
	g, err := a.d.Recipes.Check(ctx, req.OrgID, req.Mode, p.Name, p.Description, p.Graph)
	var invalid *service.RecipeInvalidError
	var malformed *service.RecipeGraphError
	switch {
	case errors.As(err, &invalid):
		return Result{}, problemsOf(invalid.Problems), nil
	case errors.As(err, &malformed):
		return Result{}, []string{"The graph could not be read: " + malformed.Err.Error()}, nil
	case err != nil:
		return Result{}, nil, err
	}
	if wrapped, ok := onlyRuns(g); ok && req.CapabilityID == "" {
		return Result{}, []string{fmt.Sprintf("It only runs %s, which already does this task. Call give_up and name %s, or make an action that does more than run it.", wrapped, wrapped)}, nil
	}
	if !namePattern(p.Name) {
		return Result{}, []string{"The name must be lowercase words joined by dots and underscores, like legal.file_signed_contract."}, nil
	}
	// The judge asks whether the action is one reusable task its description
	// states honestly. A change that keeps the description and the contract
	// keeps those answers; the hard checks above still ran.
	if req.CapabilityID == "" || p.Description != in.description || !sameContract(in.current, g) {
		if reasons := a.judge(ctx, p, g); len(reasons) > 0 {
			return Result{}, reasons, nil
		}
	}
	origin := service.Origin{Title: p.Title, Summary: p.Summary, Request: req.Task, Reason: req.Why, MandateID: req.MandateID}
	var pub storage.PublishedRevision
	if req.CapabilityID == "" {
		pub, err = a.d.Recipes.PublishAction(ctx, req.OrgID, req.Mode, service.NewAction{
			Name: p.Name, Description: p.Description, Graph: p.Graph, ActorID: req.ActorID, Origin: origin,
		})
	} else {
		description := p.Description
		pub, err = a.d.Recipes.PublishRevision(ctx, req.OrgID, req.Mode, req.CapabilityID, service.RevisionRequest{
			ExpectedRevision: in.revision, Description: &description, Graph: p.Graph, ActorID: req.ActorID, Origin: origin,
		})
	}
	switch {
	case errors.Is(err, storage.ErrCapabilityNameTaken):
		// An archived action keeps its name but is out of use: it is not
		// one to reuse, and the request is still to be made.
		if c, err := a.d.Store.GetCapabilityByName(ctx, p.Name, req.OrgID, req.Mode); err == nil && c.ArchivedAt != nil {
			return Result{}, []string{fmt.Sprintf("The name %q belongs to an archived action, which is out of use. Choose another name; the task still needs an action.", p.Name)}, nil
		}
		return Result{}, []string{fmt.Sprintf("An action named %q already exists. Use it, or choose a name for a different task.", p.Name)}, nil
	case errors.As(err, &invalid):
		return Result{}, problemsOf(invalid.Problems), nil
	case err != nil:
		return Result{}, nil, err
	}
	return Result{Published: true, Name: pub.Capability.Name, Revision: pub, Summary: strings.TrimSpace(p.Summary)}, nil, nil
}

// sameContract reports whether a graph promises what the current one did.
func sameContract(current json.RawMessage, g recipe.Graph) bool {
	var was recipe.Graph
	if err := json.Unmarshal(current, &was); err != nil {
		return false
	}
	a, errA := json.Marshal(was.Contract)
	b, errB := json.Marshal(g.Contract)
	return errA == nil && errB == nil && string(a) == string(b)
}

// outputTokens is what a reply cost to write, for the log; zero when the
// vendor did not say.
func outputTokens(c modeldriver.Completion) int64 {
	if c.Usage == nil {
		return 0
	}
	return c.Usage.OutputTokens
}

// formulaMaps are the step maps whose values are formulas.
var formulaMaps = []string{"values", "match", "expect"}

// formulas turns plain values a model wrote where formulas go into the
// formulas they mean (true, 12, "text"), so a natural slip costs no try.
// A list or record written inline cannot be a formula; that is reported.
func formulas(raw json.RawMessage) (json.RawMessage, []string) {
	var g map[string]any
	if err := json.Unmarshal(raw, &g); err != nil {
		return raw, nil // the publish check reports it
	}
	nodes, _ := g["nodes"].([]any)
	var problems []string
	for _, n := range nodes {
		node, _ := n.(map[string]any)
		for _, key := range formulaMaps {
			m, _ := node[key].(map[string]any)
			for field, v := range m {
				switch v := v.(type) {
				case bool:
					m[field] = strconv.FormatBool(v)
				case float64:
					m[field] = strconv.FormatFloat(v, 'f', -1, 64)
				case []any, map[string]any:
					problems = append(problems, fmt.Sprintf("%v %s.%s: write a formula, not a list or record. A list comes from an earlier step, such as find.records.", node["id"], key, field))
				}
			}
		}
	}
	if len(problems) > 0 {
		return raw, problems
	}
	out, err := json.Marshal(g)
	if err != nil {
		return raw, nil
	}
	return out, nil
}

// onlyRuns reports the action a graph does nothing but run: a new action
// like that is a copy under another name, and the library fills with them.
func onlyRuns(g recipe.Graph) (string, bool) {
	var action string
	for _, n := range g.Nodes {
		switch n.Type {
		case recipe.NodeUseAction:
			if action != "" {
				return "", false
			}
			action = n.Action
		case recipe.NodeLookUp, recipe.NodeCreate, recipe.NodeUpdate, recipe.NodeDelete, recipe.NodeCallAPI, recipe.NodeUseWebsite:
			return "", false
		}
	}
	return action, action != ""
}

// judgmentQuestions are the four tests an action must pass.
var judgmentQuestions = []shadway.Question{
	{ID: "business_task", Kind: shadway.QuestionYesNo, Prompt: "Is this action one recognizable business task a person in the company would name, rather than a fragment of one or several unrelated tasks?"},
	{ID: "reusable", Kind: shadway.QuestionYesNo, Prompt: "Would this action be useful again for other cases of the same task, not only the one it was made for?"},
	{ID: "general_inputs", Kind: shadway.QuestionYesNo, Prompt: "Are the action's inputs general (the vendor, the amount, the file) rather than fixed to one case (one named vendor, one invoice number)?"},
	{ID: "honest_description", Kind: shadway.QuestionYesNo, Prompt: "Does the description say what the steps actually do, without promising anything the steps do not do?"},
}

var judgmentReasons = map[string]string{
	"business_task":      "It is not one recognizable business task. Make it the whole task a person would name.",
	"reusable":           "It would not be useful again. Make it the general task, not this one case.",
	"general_inputs":     "Its inputs are fixed to one case. Take the case's details as inputs.",
	"honest_description": "The description does not match what the steps do. Describe exactly what they do.",
}

// judge asks the four questions. It returns the reasons for a confident no,
// and nothing when the judge is missing, fails, or is unsure.
func (a *Author) judge(ctx context.Context, p proposal, g recipe.Graph) []string {
	if a.d.Judge == nil {
		return nil
	}
	state, err := json.Marshal(map[string]any{"name": p.Name, "description": p.Description, "graph": g})
	if err != nil {
		return nil
	}
	j, err := a.d.Judge.Judge(ctx, shadway.JudgeRequest{State: state, Questions: judgmentQuestions})
	if err != nil || j.Failure != "" {
		return nil
	}
	// Answer looks answers up by sorted id; a judge's order is not trusted.
	if j = j.Normalize(); j.Check(judgmentQuestions) != nil {
		return nil
	}
	var reasons []string
	for _, q := range judgmentQuestions {
		if ans, ok := j.Answer(q.ID); ok && ans.Yes < rejectBelow {
			reasons = append(reasons, judgmentReasons[q.ID])
		}
	}
	return reasons
}

func problemsOf(ps []recipe.Problem) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		where := strings.Trim(strings.Join([]string{p.Node, p.Field}, " "), " ")
		if where != "" {
			out = append(out, where+": "+p.Message)
			continue
		}
		out = append(out, p.Message)
	}
	return out
}

func feedback(text string) modeldriver.Message {
	return modeldriver.Message{Role: modeldriver.RoleUser, Content: text}
}

func namePattern(name string) bool {
	if !strings.Contains(name, ".") || len(name) > 120 {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '_') {
			return false
		}
	}
	return !strings.HasPrefix(name, ".") && !strings.HasSuffix(name, ".")
}
