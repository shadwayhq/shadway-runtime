package actionsbind

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

const (
	// retrieveAbove is the library size above which search first narrows
	// the candidates by text; at or below it every action is ranked, which
	// is most workspaces for months.
	retrieveAbove = 50
	// retrieveLimit is how many candidates text search keeps.
	retrieveLimit = 20
	// resultLimit is how many actions a search returns.
	resultLimit = 5
)

// Reranker orders candidates by how well they fit what the job needs. A small
// model does this in production; with none the channel ranks by the words
// the query and each action share.
type Reranker interface {
	Rerank(ctx context.Context, query string, candidates []Candidate) ([]Candidate, error)
}

// Candidate is an action a search found that the job may use.
type Candidate struct {
	Name        string
	Description string
	Contract    recipe.Contract
	Revision    storage.CapabilityRevision
	// CheckAtCall are preconditions the job's known values could not decide.
	CheckAtCall []string
	score       float64
	reliability float64
}

// Channel serves the actions capability.
type Channel struct {
	store  *storage.Store
	rerank Reranker
	now    func() time.Time
	// apps are the app tools (gmail.send, drive.upload) by name, generated
	// from the connectors at boot.
	apps map[string]recipebind.AppTool
}

var _ shadway.Channel = (*Channel)(nil)

// NewChannel builds the actions channel. rerank may be nil, and apps empty
// on a deployment without connected apps.
func NewChannel(store *storage.Store, rerank Reranker, clock shadway.Clock, apps map[string]recipebind.AppTool) *Channel {
	return &Channel{store: store, rerank: rerank, now: clock.Now, apps: apps}
}

// AppTools lists the app tools a job may use: those of the apps in its
// reach that make only the kinds of change it may make. Each runs as
// actions.run. It is the store's tool provider.
func (c *Channel) AppTools(ctx context.Context, taskID string) ([]storage.CapabilityTool, error) {
	if len(c.apps) == 0 {
		return nil, nil
	}
	j, ok, err := c.jobOf(ctx, taskID)
	if err != nil || !ok || j.reach == nil {
		return nil, err
	}
	var out []storage.CapabilityTool
	for _, t := range recipebind.ToolsWithin(c.apps, j.reach.Apps, effects(j.reach)) {
		effect := shadway.EffectWrite
		if t.Effect == recipe.EffectTypeRead {
			effect = shadway.EffectRead
		}
		out = append(out, storage.CapabilityTool{
			Name: t.Name, Description: t.Description, InputSchema: t.InputSchema, Effect: effect,
			Execution: shadway.ExecutionOperation, Via: ActionRun,
		})
	}
	return out, nil
}

func effects(r *gen.Reach) []string {
	out := make([]string, len(r.Effects))
	for i, e := range r.Effects {
		out[i] = string(e)
	}
	return out
}

// job is the task an actions call belongs to and what it may change.
type job struct {
	taskID, mandateID, orgID, mode string
	reach                          *gen.Reach
}

// Execute serves one actions call.
func (c *Channel) Execute(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	j, ok, err := c.job(ctx, ex)
	if err != nil {
		return shadway.Result{}, err
	}
	if !ok {
		return refused(channel.ErrCodeUnknownAction), nil
	}
	switch ex.Action.Name {
	case ActionSearch:
		return c.search(ctx, j, ex)
	case ActionAdd:
		return c.add(ctx, j, ex)
	case ActionAdopt:
		return c.adopt(ctx, j, ex)
	case ActionRun:
		return c.run(ctx, j, ex)
	case ActionRequest:
		return c.request(ctx, j, ex)
	case ActionMake:
		return c.makeAction(ctx, j, ex)
	}
	return refused(channel.ErrCodeUnknownAction), nil
}

// job reads the task and its reach. The reach comes from the mandate's
// authority projection; it decides what a job is shown and may add, while
// the effect guard enforces the signed reach on every change regardless.
func (c *Channel) job(ctx context.Context, ex shadway.Execution) (job, bool, error) {
	taskID := recipebind.TaskIDFromKey(ex.IdempotencyKey)
	if taskID == "" {
		return job{}, false, nil
	}
	return c.jobOf(ctx, taskID)
}

func (c *Channel) jobOf(ctx context.Context, taskID string) (job, bool, error) {
	tm, err := c.store.LoadMandateForTask(ctx, taskID)
	if errors.Is(err, storage.ErrNotFound) {
		return job{}, false, nil
	}
	if err != nil {
		return job{}, false, err
	}
	m, err := c.store.GetMandate(ctx, tm.MandateID, tm.OrgID, tm.Mode)
	if err != nil {
		return job{}, false, err
	}
	var authority gen.Authority
	if len(m.Authority) > 0 {
		if err := json.Unmarshal(m.Authority, &authority); err != nil {
			return job{}, false, fmt.Errorf("actionsbind: decode authority of %s: %w", tm.MandateID, err)
		}
	}
	return job{taskID: taskID, mandateID: tm.MandateID, orgID: tm.OrgID, mode: tm.Mode, reach: authority.Reach}, true, nil
}

// search finds the actions that fit the query and that the job may use.
func (c *Channel) search(ctx context.Context, j job, ex shadway.Execution) (shadway.Result, error) {
	query, _ := ex.Action.Params["query"].(string)
	known, _ := ex.Action.Params["known"].(map[string]any)
	all, err := c.store.ActionCandidates(ctx, j.orgID, j.mode, "", 0)
	if err != nil {
		return shadway.Result{}, err
	}
	if len(all) > retrieveAbove {
		if all, err = c.store.ActionCandidates(ctx, j.orgID, j.mode, query, retrieveLimit); err != nil {
			return shadway.Result{}, err
		}
	}
	have, err := c.store.TaskActions(ctx, j.taskID)
	if err != nil {
		return shadway.Result{}, err
	}
	var found []Candidate
	for _, a := range all {
		cand, ok := candidate(a)
		if !ok || !fits(cand, j.reach) {
			continue
		}
		passes, unknown := preconditions(a.Revision, cand.Contract, known)
		if !passes {
			continue
		}
		cand.CheckAtCall = unknown
		found = append(found, cand)
	}
	found, err = c.rank(ctx, j, query, found)
	if err != nil {
		return shadway.Result{}, err
	}
	out := make([]any, 0, len(found))
	for _, cand := range found {
		out = append(out, view(cand, have))
	}
	return shadway.Result{
		OK: true, Output: map[string]any{"actions": out},
		OutputLabels: map[string]shadway.SecurityLabel{"actions": trusted()},
	}, nil
}

// rank orders candidates best first: by fit to the query, then by how
// reliably each ran. Reliability only breaks ties, so a new action that fits
// better beats an old one that fits worse.
func (c *Channel) rank(ctx context.Context, j job, query string, found []Candidate) ([]Candidate, error) {
	if len(found) == 0 {
		return nil, nil
	}
	ids := make([]string, len(found))
	for i, cand := range found {
		ids[i] = cand.Revision.CapabilityID
		found[i].score = overlap(query, cand.Name+" "+cand.Description)
	}
	rel, err := c.store.ActionReliability(ctx, j.orgID, ids)
	if err != nil {
		return nil, err
	}
	for i := range found {
		if r, ok := rel[found[i].Revision.CapabilityID]; ok && r.Finished > 0 {
			found[i].reliability = float64(r.Completed) / float64(r.Finished)
		}
	}
	slices.SortStableFunc(found, func(a, b Candidate) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(b.reliability, a.reliability), cmp.Compare(a.Name, b.Name))
	})
	if c.rerank != nil {
		reranked, err := c.rerank.Rerank(ctx, query, found)
		if err != nil {
			return nil, err
		}
		// A reranker orders; it never adds an action the filters removed.
		kept := reranked[:0]
		for _, cand := range reranked {
			if slices.ContainsFunc(found, func(f Candidate) bool { return f.Name == cand.Name }) {
				kept = append(kept, cand)
			}
		}
		found = kept
	}
	return found[:min(len(found), resultLimit)], nil
}

// add adds an action to the job at its current contract version.
func (c *Channel) add(ctx context.Context, j job, ex shadway.Execution) (shadway.Result, error) {
	name, _ := ex.Action.Params["action"].(string)
	cand, ok, err := c.published(ctx, j, name)
	if err != nil || !ok {
		return refused(ErrCodeNotFound), err
	}
	if !fits(cand, j.reach) {
		return refused(ErrCodeOutsideReach), nil
	}
	cv := cand.Revision.ContractVersion
	if err := c.store.AddTaskAction(ctx, j.taskID, j.orgID, j.mode, cand.Revision.CapabilityID, name, cv); err != nil {
		return shadway.Result{}, err
	}
	return shadway.Result{
		OK: true, Output: map[string]any{"action": name, "contract_version": float64(cv)},
		OutputLabels: map[string]shadway.SecurityLabel{"action": trusted(), "contract_version": trusted()},
	}, nil
}

// adopt moves the job to a newer contract of an action it has, when that
// contract is still within the job's reach.
func (c *Channel) adopt(ctx context.Context, j job, ex shadway.Execution) (shadway.Result, error) {
	name, _ := ex.Action.Params["action"].(string)
	want, _ := ex.Action.Params["contract_version"].(float64)
	cand, ok, err := c.published(ctx, j, name)
	if err != nil || !ok {
		return refused(ErrCodeNotFound), err
	}
	if want < 1 || want != math.Trunc(want) {
		return refused(ErrCodeNoContract), nil
	}
	rev, err := c.store.LatestImplementation(ctx, cand.Revision.CapabilityID, j.orgID, j.mode, int32(want))
	if errors.Is(err, storage.ErrNotFound) {
		return refused(ErrCodeNoContract), nil
	}
	if err != nil {
		return shadway.Result{}, err
	}
	next, ok := candidate(storage.ActionCandidate{Name: name, Revision: rev})
	if !ok || !fits(next, j.reach) {
		return refused(ErrCodeOutsideReach), nil
	}
	adopted, err := c.store.AdoptTaskContract(ctx, j.taskID, rev.CapabilityID, int32(want), c.now())
	if err != nil {
		return shadway.Result{}, err
	}
	if !adopted {
		return refused(ErrCodeNoContract), nil
	}
	return shadway.Result{
		OK: true, Output: map[string]any{"action": name, "contract_version": want},
		OutputLabels: map[string]shadway.SecurityLabel{"action": trusted(), "contract_version": trusted()},
	}, nil
}

// run places a firing of an action the job has added, at the implementation
// its contract resolves to now. Its writes are covered by the actions.run
// grant and held to the job's reach by the effect guard.
func (c *Channel) run(ctx context.Context, j job, ex shadway.Execution) (shadway.Result, error) {
	name, _ := ex.Action.Params["action"].(string)
	inputs, _ := ex.Action.Params["inputs"].(map[string]any)
	have, err := c.store.TaskActions(ctx, j.taskID)
	if err != nil {
		return shadway.Result{}, err
	}
	if i := slices.IndexFunc(have, func(a storage.TaskAction) bool { return a.Name == name }); i >= 0 {
		// The job's feed says which version it runs, once per new version.
		if err := c.store.UseTaskAction(ctx, j.orgID, j.mode, j.mandateID, j.taskID, have[i], c.now()); err != nil {
			return shadway.Result{}, err
		}
		return recipebind.Place(ctx, c.store, ex, j.taskID, have[i].Revision, name, inputs, ActionRun)
	}
	// An app's own tool, if the job's reach covers it.
	if tool, ok := c.apps[name]; ok && j.reach != nil {
		if len(recipebind.ToolsWithin(map[string]recipebind.AppTool{name: tool}, j.reach.Apps, effects(j.reach))) == 1 {
			return recipebind.PlaceGraph(ctx, c.store, ex, j.taskID, name, tool.Description, tool.Graph, inputs, ActionRun)
		}
		return refused(ErrCodeOutsideReach), nil
	}
	return refused(ErrCodeNotAdded), nil
}

// published finds a published action by name.
func (c *Channel) published(ctx context.Context, j job, name string) (Candidate, bool, error) {
	all, err := c.store.ActionCandidates(ctx, j.orgID, j.mode, "", 0)
	if err != nil {
		return Candidate{}, false, err
	}
	for _, a := range all {
		if a.Name == name {
			cand, ok := candidate(a)
			return cand, ok, nil
		}
	}
	return Candidate{}, false, nil
}

func candidate(a storage.ActionCandidate) (Candidate, bool) {
	var contract recipe.Contract
	if len(a.Revision.Contract) == 0 || json.Unmarshal(a.Revision.Contract, &contract) != nil {
		return Candidate{}, false
	}
	return Candidate{Name: a.Name, Description: a.Revision.Description, Contract: contract, Revision: a.Revision}, true
}

// fits reports whether every app an action uses and every kind of change it
// makes is within the job's reach. A job with no reach can use no action.
func fits(c Candidate, reach *gen.Reach) bool {
	if reach == nil {
		return false
	}
	for _, app := range c.Revision.Apps {
		if !slices.Contains(reach.Apps, app) {
			return false
		}
	}
	for _, t := range c.Contract.Effects.Types {
		if t == recipe.EffectTypeRead {
			continue
		}
		if !slices.Contains(reach.Effects, gen.RecipeEffectType(t)) {
			return false
		}
	}
	return true
}

// preconditions checks an action's preconditions against the values the job
// knows. passes is false when a precondition the known values decide fails;
// unknown lists the messages of those they cannot decide, to be checked when
// the action runs.
func preconditions(rev storage.CapabilityRevision, contract recipe.Contract, known map[string]any) (passes bool, unknown []string) {
	if len(contract.Preconditions) == 0 {
		return true, nil
	}
	g, err := recipe.Parse(rev.Graph)
	if err != nil {
		return true, messages(contract.Preconditions)
	}
	entry, ok := g.Entry()
	if !ok {
		return true, messages(contract.Preconditions)
	}
	env := knownValues{entry: entry.ID, values: known}
	for _, p := range contract.Preconditions {
		x, err := recipe.ParseExpr(p.Formula)
		if err != nil || !env.decides(x) {
			unknown = append(unknown, p.Message)
			continue
		}
		v, err := x.Eval(env)
		if err != nil {
			unknown = append(unknown, p.Message)
			continue
		}
		if ok, _ := v.(bool); !ok {
			return false, nil
		}
	}
	return true, unknown
}

func messages(ps []recipe.Precondition) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.Message
	}
	return out
}

// knownValues is the formula environment of a job's known values, read as
// the action's inputs.
type knownValues struct {
	entry  string
	values map[string]any
}

// decides reports whether every value the formula reads is known.
func (k knownValues) decides(x recipe.Expr) bool {
	for _, ref := range x.Refs() {
		if len(ref) < 2 || ref[0] != k.entry {
			return false
		}
		if _, ok := k.values[ref[1]]; !ok {
			return false
		}
	}
	return true
}

func (k knownValues) LookupValue(path []string) any {
	if len(path) < 2 || path[0] != k.entry {
		return nil
	}
	var v any = k.values[path[1]]
	for _, p := range path[2:] {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[p]
	}
	return v
}

// overlap scores how many of the query's words an action's name and
// description share, from 0 to 1.
func overlap(query, text string) float64 {
	q := words(query)
	if len(q) == 0 {
		return 0
	}
	t := words(text)
	n := 0
	for w := range q {
		if t[w] {
			n++
		}
	}
	return float64(n) / float64(len(q))
}

func words(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	}) {
		if len(w) >= 3 {
			out[strings.TrimSuffix(w, "s")] = true
		}
	}
	return out
}

// view is what a search shows the job about one action.
func view(c Candidate, have []storage.TaskAction) map[string]any {
	types := make([]any, len(c.Contract.Effects.Types))
	for i, t := range c.Contract.Effects.Types {
		types[i] = string(t)
	}
	out := map[string]any{
		"action": c.Name, "description": c.Description,
		"contract_version": float64(c.Revision.ContractVersion),
		"needs":            fieldsView(c.Contract.Inputs), "returns": fieldsView(c.Contract.Outputs),
		"changes": types, "moves_money": c.Contract.Effects.MovesMoney,
		"cannot_be_undone": c.Contract.Effects.Irreversible, "contacts_people": c.Contract.Effects.ContactsPeople,
	}
	if len(c.CheckAtCall) > 0 {
		out["checked_when_run"] = toAny(c.CheckAtCall)
	}
	if i := slices.IndexFunc(have, func(a storage.TaskAction) bool { return a.Name == c.Name }); i >= 0 {
		out["added"] = true
		if mine := have[i].Revision.ContractVersion; mine < c.Revision.ContractVersion {
			out["your_contract_version"] = float64(mine)
		}
	}
	return out
}

func fieldsView(fs []recipe.Field) []any {
	out := make([]any, len(fs))
	for i, f := range fs {
		m := map[string]any{"name": f.Name, "type": string(f.Type), "required": f.Required}
		if f.Description != "" {
			m["description"] = f.Description
		}
		out[i] = m
	}
	return out
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func refused(code string) shadway.Result { return shadway.Result{OK: false, Err: code} }

func trusted() shadway.SecurityLabel {
	return shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic}
}
