package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipebind"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Recipe errors the handlers map to the wire.
var (
	// ErrRecipeBuiltIn is returned when a caller tries to change or publish a
	// recipe over a built-in capability.
	ErrRecipeBuiltIn = errors.New("service: built-in capabilities are not built from recipes")
	// ErrRecipeNoGraph is returned when a capability has no published recipe
	// to restore or run.
	ErrRecipeNoGraph = errors.New("service: capability has no published recipe")
)

// RecipeGraphError is a graph that could not be decoded at all (malformed
// JSON, an unknown section). Validation problems are a RecipeInvalidError.
type RecipeGraphError struct{ Err error }

func (e *RecipeGraphError) Error() string { return "service: recipe graph: " + e.Err.Error() }
func (e *RecipeGraphError) Unwrap() error { return e.Err }

// RecipeInvalidError is a publish refused because the graph has problems.
type RecipeInvalidError struct{ Problems []recipe.Problem }

func (e *RecipeInvalidError) Error() string {
	if len(e.Problems) == 0 {
		return "service: recipe is not valid"
	}
	return "service: recipe is not valid: " + e.Problems[0].Message
}

// Recipes is the use-cases behind custom actions and automations: drafts a
// builder edits, publishing a draft or an inline graph as an immutable
// capability revision, archiving, the used-by list, and promoting a test
// revision into live.
type Recipes struct {
	store      *storage.Store
	clock      interface{ Now() time.Time }
	connectors recipe.Registry
	facts      recipe.ConnectorFacts
	executable bool
	wake       func()
}

// WithRecipeWake starts the work of a change or a request for a new action
// at once, rather than at the operation runner's next sweep.
func WithRecipeWake(wake func()) RecipesOption {
	return func(s *Recipes) { s.wake = wake }
}

// RecipesOption configures the recipe use-cases.
type RecipesOption func(*Recipes)

// WithRecipeConnectors lets validation check connector ids against the
// connector catalog, and publishing stamp each step with the facts its app
// declares for the operation: what it does and how a repeat stays safe.
// Without it connector names are not checked at publish.
func WithRecipeConnectors(r recipe.Registry, facts recipe.ConnectorFacts) RecipesOption {
	return func(s *Recipes) { s.connectors, s.facts = r, facts }
}

// WithRecipeRuntime marks the recipe runtime as wired, so a published graph
// makes its capability available to run. Without it a publish records the
// revision but leaves the capability unavailable.
func WithRecipeRuntime() RecipesOption { return func(s *Recipes) { s.executable = true } }

// NewRecipes builds the recipe use-cases.
func NewRecipes(store *storage.Store, clock interface{ Now() time.Time }, opts ...RecipesOption) *Recipes {
	s := &Recipes{store: store, clock: clock}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Executable reports whether published recipes can run on this deployment.
func (s *Recipes) Executable() bool { return s.executable }

// RevisionRequest publishes an inline graph as the next revision of an
// existing capability: the path for recipes managed in code.
type RevisionRequest struct {
	ExpectedRevision int32
	Kind             recipe.Kind
	Description      *string
	Graph            []byte
	ActorID          string
	Origin           Origin
}

// Origin is where a revision came from, which the Actions page shows: what a
// person calls the action, what the revision does or changed, what was asked
// for, and the job that asked and why. Every field is optional; a revision
// published from code usually has none.
type Origin struct {
	Title     string
	Summary   string
	Request   string
	Reason    string
	MandateID string
}

// bounded clips each field to what storage keeps. A model writes most of
// them, and a long summary is no reason to refuse a publish.
func (o Origin) bounded() Origin {
	return Origin{
		Title: truncateRunes(strings.TrimSpace(o.Title), 120), Summary: truncateRunes(strings.TrimSpace(o.Summary), 2000),
		Request: truncateRunes(strings.TrimSpace(o.Request), 4000), Reason: truncateRunes(strings.TrimSpace(o.Reason), 2000),
		MandateID: o.MandateID,
	}
}

// PublishRevision publishes an inline graph onto an existing capability.
func (s *Recipes) PublishRevision(ctx context.Context, orgID, mode, capabilityID string, r RevisionRequest) (storage.PublishedRevision, error) {
	c, err := s.store.GetCapability(ctx, capabilityID, orgID, mode)
	if err != nil {
		return storage.PublishedRevision{}, err
	}
	if c.BuiltIn {
		return storage.PublishedRevision{}, ErrRecipeBuiltIn
	}
	description := c.Description
	if r.Description != nil {
		description = *r.Description
	}
	kind := r.Kind
	if kind == "" {
		kind = recipe.Kind(c.Kind)
	}
	return s.publish(ctx, orgID, mode, publishRequest{
		CapabilityID: c.ID, Name: c.Name, ExpectedRevision: r.ExpectedRevision,
		Kind: kind, Description: description, Graph: r.Graph, ActorID: r.ActorID, Origin: r.Origin,
	})
}

type publishRequest struct {
	CapabilityID     string
	Name             string
	ExpectedRevision int32
	Kind             recipe.Kind
	Description      string
	Graph            []byte
	ActorID          string
	Origin           Origin
}

// publish validates the graph and writes the revision with every fact derived
// from it: the schemas from its inputs and outputs, the effect from its
// writes, and the safety facts of each write in the revision's authorize
// document, where the approval card and the gateway read them.
func (s *Recipes) publish(ctx context.Context, orgID, mode string, r publishRequest) (storage.PublishedRevision, error) {
	g, err := s.prepare(ctx, orgID, mode, r.Name, r.Kind, r.Description, r.Graph)
	if err != nil {
		return storage.PublishedRevision{}, err
	}
	sum := recipe.Summarize(r.Kind, g)
	hash, err := recipe.Hash(g)
	if err != nil {
		return storage.PublishedRevision{}, err
	}
	canonical, err := json.Marshal(g)
	if err != nil {
		return storage.PublishedRevision{}, fmt.Errorf("service: encode graph: %w", err)
	}
	input, err := sum.InputSchema()
	if err != nil {
		return storage.PublishedRevision{}, err
	}
	output, err := sum.OutputSchema()
	if err != nil {
		return storage.PublishedRevision{}, err
	}
	var contractHash string
	var contract []byte
	if r.Kind == recipe.KindAction {
		c := recipe.ContractOf(g, s.facts, s.childEffects(ctx, orgID, mode))
		if contractHash, err = c.Hash(); err != nil {
			return storage.PublishedRevision{}, err
		}
		if contract, err = json.Marshal(c); err != nil {
			return storage.PublishedRevision{}, fmt.Errorf("service: encode contract: %w", err)
		}
	}
	authorize, err := json.Marshal(map[string]any{"safety": RecipeSafety{Effect: string(sum.Effect), Writes: sum.Writes, Connectors: sum.Connectors}})
	if err != nil {
		return storage.PublishedRevision{}, fmt.Errorf("service: encode safety facts: %w", err)
	}
	risk, verify, idempotency := "none", "none", "native"
	if len(sum.Writes) > 0 {
		// Every write carries a Verify step (validation requires it) and a
		// store-backed claim, so the recipe as a whole is read-after-write and
		// reconcilable; a retry is decided per write, never for the recipe.
		risk, verify, idempotency = "custom", "read_after_write", "reconcilable"
	}
	execMode := "unavailable"
	if s.executable {
		execMode = "available"
	}
	origin := r.Origin.bounded()
	pub, err := s.store.PublishGraphRevision(ctx, storage.NewGraphRevision{
		OrgID: orgID, Mode: mode, CapabilityID: r.CapabilityID, Name: r.Name,
		ExpectedRevision: r.ExpectedRevision, ExecutionMode: execMode,
		Description: r.Description, Risk: risk, Effect: string(sum.Effect),
		InputSchema: input, OutputSchema: output, Authorize: authorize,
		Verify: verify, Idempotency: idempotency, SchemaHash: schemaHash(input, output),
		Kind: string(r.Kind), Graph: canonical, GraphHash: hash, CreatedBy: r.ActorID,
		ContractHash: contractHash, Contract: contract, Apps: sum.Connectors,
		Title: origin.Title, Summary: origin.Summary, Request: origin.Request, Reason: origin.Reason, MandateID: origin.MandateID,
		Events: func(pub storage.PublishedRevision) []storage.WorkspaceEventInput {
			data := capabilityEventData(pub.Capability, &pub.Revision)
			return mustWorkspaceEvent(WorkspaceEventCapabilityPublished, pub.Capability.ID,
				fmt.Sprintf("capability.published:%s:%d", pub.Capability.ID, pub.Revision.Revision), data, s.clock.Now())
		},
	})
	if err != nil {
		return storage.PublishedRevision{}, err
	}
	return pub, nil
}

// prepare decodes a graph and runs every check publishing runs: it stamps
// each step with its connector's facts and each Use-action step with the
// contract version it runs, validates the graph and its contract, and
// refuses loops and too-deep nesting. It returns the stamped graph, or a
// RecipeGraphError or RecipeInvalidError naming what is wrong.
func (s *Recipes) prepare(ctx context.Context, orgID, mode, name string, kind recipe.Kind, description string, raw []byte) (recipe.Graph, error) {
	g, err := recipe.Parse(raw)
	if err != nil {
		return recipe.Graph{}, &RecipeGraphError{Err: err}
	}
	if !kind.Valid() {
		return recipe.Graph{}, &RecipeInvalidError{Problems: []recipe.Problem{{Field: "kind", Severity: recipe.SeverityError, Message: "A recipe must be an action or an automation."}}}
	}
	recipe.Stamp(&g, s.facts)
	if problems, err := s.stampActionContracts(ctx, orgID, mode, &g); err != nil {
		return recipe.Graph{}, err
	} else if len(problems) > 0 {
		return recipe.Graph{}, &RecipeInvalidError{Problems: problems}
	}
	opts := s.validateOptions()
	opts.Actions = s.actionShapes(ctx, orgID, mode)
	report := recipe.Validate(kind, g, opts)
	if !report.OK() {
		return recipe.Graph{}, &RecipeInvalidError{Problems: report.Errors()}
	}
	if problems, err := s.checkNesting(ctx, orgID, mode, name, g); err != nil {
		return recipe.Graph{}, err
	} else if len(problems) > 0 {
		return recipe.Graph{}, &RecipeInvalidError{Problems: problems}
	}
	if strings.TrimSpace(description) == "" {
		return recipe.Graph{}, &RecipeInvalidError{Problems: []recipe.Problem{{Field: "description", Severity: recipe.SeverityError, Message: "Describe what this does in a sentence before publishing."}}}
	}
	return g, nil
}

// Check runs every check publishing an action runs, without publishing. It
// returns the stamped graph, or a RecipeGraphError or RecipeInvalidError.
func (s *Recipes) Check(ctx context.Context, orgID, mode, name, description string, raw []byte) (recipe.Graph, error) {
	return s.prepare(ctx, orgID, mode, name, recipe.KindAction, description, raw)
}

// NewAction is a request to publish a new action.
type NewAction struct {
	Name        string
	Description string
	Graph       []byte
	ActorID     string
	Origin      Origin
}

// PublishAction publishes a new action as revision 1 of a new capability.
func (s *Recipes) PublishAction(ctx context.Context, orgID, mode string, n NewAction) (storage.PublishedRevision, error) {
	return s.publish(ctx, orgID, mode, publishRequest{
		Name: n.Name, Kind: recipe.KindAction, Description: n.Description, Graph: n.Graph, ActorID: n.ActorID, Origin: n.Origin,
	})
}

// RecipeSafety is the safety document a recipe revision stores under its
// authorize "safety" key: the overall effect and each write's own answer.
type RecipeSafety struct {
	Effect     string             `json:"effect"`
	Writes     []recipe.WriteFact `json:"writes"`
	Connectors []string           `json:"connectors"`
}

// SafetyOf reads the safety document from a revision's authorize bytes. A
// revision without one (not a recipe) returns nil.
func SafetyOf(authorize []byte) *RecipeSafety {
	var doc struct {
		Safety *RecipeSafety `json:"safety"`
	}
	if len(authorize) == 0 || json.Unmarshal(authorize, &doc) != nil {
		return nil
	}
	return doc.Safety
}

// Revision reads one revision of a capability.
func (s *Recipes) Revision(ctx context.Context, orgID, mode, capabilityID string, revision int32) (storage.CapabilityRevision, error) {
	return s.store.GetCapabilityRevision(ctx, capabilityID, orgID, mode, revision)
}

// RevisionPage is one page of revisions.
type RevisionPage struct {
	Revisions  []storage.CapabilityRevision
	HasMore    bool
	NextCursor string
}

// ListRevisions pages a capability's revisions newest first.
func (s *Recipes) ListRevisions(ctx context.Context, orgID, mode, capabilityID string, limit int, after string) (RevisionPage, error) {
	if _, err := s.store.GetCapability(ctx, capabilityID, orgID, mode); err != nil {
		return RevisionPage{}, err
	}
	var afterRev *int32
	if after != "" {
		parts, err := decodeKeyCursor(after, "rev")
		if err != nil {
			return RevisionPage{}, err
		}
		n, err := strconv.ParseInt(parts, 10, 32)
		if err != nil || n < 1 {
			return RevisionPage{}, fmt.Errorf("%w: revision cursor", ErrInvalidCursor)
		}
		v := int32(n)
		afterRev = &v
	}
	rows, err := s.store.ListCapabilityRevisions(ctx, capabilityID, orgID, mode, int32(limit+1), afterRev)
	if err != nil {
		return RevisionPage{}, err
	}
	out := RevisionPage{Revisions: rows}
	if len(rows) > limit {
		out.Revisions = rows[:limit]
		out.HasMore = true
		out.NextCursor = encodeKeyCursor("rev", strconv.Itoa(int(out.Revisions[limit-1].Revision)))
	}
	return out, nil
}

// Archive takes a capability out of new use. Mandates that pinned it keep
// running on their pinned revision; the used-by list shows what still depends
// on it.
func (s *Recipes) Archive(ctx context.Context, orgID, mode, capabilityID string) (storage.Capability, error) {
	c, err := s.store.GetCapability(ctx, capabilityID, orgID, mode)
	if err != nil {
		return storage.Capability{}, err
	}
	if c.BuiltIn {
		return storage.Capability{}, ErrRecipeBuiltIn
	}
	if c.Status == "archived" {
		return c, nil
	}
	return s.store.ArchiveCapability(ctx, capabilityID, orgID, mode, func(c storage.Capability) []storage.WorkspaceEventInput {
		return mustWorkspaceEvent(WorkspaceEventCapabilityArchived, c.ID, "capability.archived:"+c.ID,
			capabilityEventData(c, nil), s.clock.Now())
	})
}

// UsagePage is one page of what depends on a capability.
type UsagePage struct {
	Usages     []storage.CapabilityUsage
	HasMore    bool
	NextCursor string
}

// Usages pages what still depends on a capability.
func (s *Recipes) Usages(ctx context.Context, orgID, mode, capabilityID string, limit int, after string) (UsagePage, error) {
	c, err := s.store.GetCapability(ctx, capabilityID, orgID, mode)
	if err != nil {
		return UsagePage{}, err
	}
	var afterKind, afterID *string
	if after != "" {
		raw, err := decodeKeyCursor(after, "use")
		if err != nil {
			return UsagePage{}, err
		}
		kind, id, ok := strings.Cut(raw, "|")
		if !ok || kind == "" || id == "" {
			return UsagePage{}, fmt.Errorf("%w: usage cursor", ErrInvalidCursor)
		}
		afterKind, afterID = &kind, &id
	}
	rows, err := s.store.ListCapabilityUsages(ctx, c.ID, c.Name, orgID, mode, int32(limit+1), afterKind, afterID)
	if err != nil {
		return UsagePage{}, err
	}
	out := UsagePage{Usages: rows}
	if len(rows) > limit {
		out.Usages = rows[:limit]
		out.HasMore = true
		last := out.Usages[limit-1]
		out.NextCursor = encodeKeyCursor("use", last.Kind+"|"+last.ID)
	}
	return out, nil
}

func (s *Recipes) validateOptions() recipe.Options {
	if s.connectors == nil {
		return recipe.Options{}
	}
	return recipe.Options{Facts: s.facts, Connectors: func(id string) (bool, bool) {
		c, ok := s.connectors.Get(id)
		if !ok {
			for _, m := range s.connectors.List() {
				if m.ID == id {
					return false, true
				}
			}
			return false, false
		}
		status := c.Manifest().Status
		return status == recipe.StatusAvailable || status == recipe.StatusBeta, true
	}}
}

// actionShapes looks up the published actions a Use-action step may run.
func (s *Recipes) actionShapes(ctx context.Context, orgID, mode string) func(string) (recipe.ActionShape, bool) {
	return func(name string) (recipe.ActionShape, bool) {
		g, ok, err := s.currentGraph(ctx, orgID, mode, name)
		if err != nil || !ok {
			return recipe.ActionShape{}, false
		}
		sum := recipe.Summarize(recipe.KindAction, g)
		return recipe.ActionShape{Inputs: sum.Inputs, Outputs: sum.Outputs}, true
	}
}

// currentGraph reads the graph of a published, runnable action by name.
func (s *Recipes) currentGraph(ctx context.Context, orgID, mode, name string) (recipe.Graph, bool, error) {
	_, g, ok, err := s.currentRevision(ctx, orgID, mode, name)
	return g, ok, err
}

// currentRevision reads the current revision of a published, runnable
// action by name, with its graph.
func (s *Recipes) currentRevision(ctx context.Context, orgID, mode, name string) (storage.CapabilityRevision, recipe.Graph, bool, error) {
	c, err := s.store.GetCapabilityByName(ctx, name, orgID, mode)
	if errors.Is(err, storage.ErrNotFound) {
		return storage.CapabilityRevision{}, recipe.Graph{}, false, nil
	}
	if err != nil {
		return storage.CapabilityRevision{}, recipe.Graph{}, false, err
	}
	if c.BuiltIn || c.Status == "archived" || c.Kind != string(recipe.KindAction) {
		return storage.CapabilityRevision{}, recipe.Graph{}, false, nil
	}
	rev, err := s.store.GetCapabilityRevision(ctx, c.ID, orgID, mode, c.CurrentRevision)
	if err != nil {
		return storage.CapabilityRevision{}, recipe.Graph{}, false, err
	}
	g, err := recipe.Parse(rev.Graph)
	if err != nil || len(rev.Graph) == 0 {
		return storage.CapabilityRevision{}, recipe.Graph{}, false, nil
	}
	return rev, g, true, nil
}

// stampActionContracts records, on each Use-action step that has none, the
// contract version of the action it runs as published now. A step that
// already names one keeps it if that contract still has an implementation,
// so restoring an earlier graph restores what it used.
func (s *Recipes) stampActionContracts(ctx context.Context, orgID, mode string, g *recipe.Graph) ([]recipe.Problem, error) {
	var problems []recipe.Problem
	for i := range g.Nodes {
		n := &g.Nodes[i]
		if n.Type != recipe.NodeUseAction || n.Action == "" {
			continue
		}
		rev, _, ok, err := s.currentRevision(ctx, orgID, mode, n.Action)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue // validation reports the missing action
		}
		if n.ActionContract == 0 {
			n.ActionContract = rev.ContractVersion
			continue
		}
		if _, err := s.store.LatestImplementation(ctx, rev.CapabilityID, orgID, mode, n.ActionContract); errors.Is(err, storage.ErrNotFound) {
			problems = append(problems, recipe.Problem{Node: n.ID, Field: "action_contract", Severity: recipe.SeverityError,
				Message: fmt.Sprintf("%q has no contract version %d.", n.Action, n.ActionContract)})
		} else if err != nil {
			return nil, err
		}
	}
	return problems, nil
}

// childEffects reads the effects of an action a Use-action step runs, from
// its published contract.
func (s *Recipes) childEffects(ctx context.Context, orgID, mode string) func(string) (recipe.ContractEffects, bool) {
	return func(name string) (recipe.ContractEffects, bool) {
		rev, _, ok, err := s.currentRevision(ctx, orgID, mode, name)
		if err != nil || !ok || len(rev.Contract) == 0 {
			return recipe.ContractEffects{}, false
		}
		var c recipe.Contract
		if json.Unmarshal(rev.Contract, &c) != nil {
			return recipe.ContractEffects{}, false
		}
		return c.Effects, true
	}
}

// checkNesting refuses an action whose tree of actions using actions loops
// back to itself or is deeper than the runtime runs. It follows each
// Use-action step to the current revision of the action it names.
func (s *Recipes) checkNesting(ctx context.Context, orgID, mode, name string, g recipe.Graph) ([]recipe.Problem, error) {
	var problems []recipe.Problem
	var walk func(g recipe.Graph, path []string, top string) error
	walk = func(g recipe.Graph, path []string, top string) error {
		for _, n := range g.Nodes {
			if n.Type != recipe.NodeUseAction {
				continue
			}
			step := top
			if step == "" {
				step = n.ID
			}
			if n.Action == name || slices.Contains(path, n.Action) {
				problems = append(problems, recipe.Problem{Node: step, Field: "action", Severity: recipe.SeverityError,
					Message: fmt.Sprintf("%q leads back to %q, so the actions would loop.", n.Action, name)})
				continue
			}
			if len(path)+1 >= recipebind.MaxActionDepth {
				problems = append(problems, recipe.Problem{Node: step, Field: "action", Severity: recipe.SeverityError,
					Message: fmt.Sprintf("Running %q here nests actions more than %d deep.", n.Action, recipebind.MaxActionDepth)})
				continue
			}
			child, ok, err := s.currentGraph(ctx, orgID, mode, n.Action)
			if err != nil {
				return err
			}
			if ok {
				if err := walk(child, append(slices.Clone(path), n.Action), step); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(g, nil, ""); err != nil {
		return nil, err
	}
	return problems, nil
}

func capabilityEventData(c storage.Capability, rev *storage.CapabilityRevision) map[string]any {
	data := map[string]any{"capability": c.ID, "name": c.Name, "kind": kindOrAction(c.Kind), "status": c.Status}
	if rev != nil {
		data["revision"] = rev.Revision
		data["graph_hash"] = rev.GraphHash
	}
	return data
}

func kindOrAction(kind string) string {
	if kind == "" {
		return string(recipe.KindAction)
	}
	return kind
}

// encodeKeyCursor and decodeKeyCursor carry a non-time sort key in an opaque
// cursor, tagged so a cursor from one list is refused by another.
func encodeKeyCursor(tag, key string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(tag + ":" + key))
}

func decodeKeyCursor(s, tag string) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidCursor, err)
	}
	key, ok := strings.CutPrefix(string(raw), tag+":")
	if !ok || key == "" {
		return "", fmt.Errorf("%w: cursor is for another list", ErrInvalidCursor)
	}
	return key, nil
}
