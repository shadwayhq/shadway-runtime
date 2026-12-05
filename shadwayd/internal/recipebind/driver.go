package recipebind

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Kind is the operation kind a recipe firing runs as.
const Kind = "recipe"

// Deps are the Driver's collaborators. Store and Clock are required; each
// port is optional, and a step that needs a missing one stops its firing as
// not configured rather than falling back to anything less safe.
type Deps struct {
	Store      *storage.Store
	Connectors recipe.Registry
	// Facts reads the connector manifests' facts about an operation, which
	// describe each write for the workspace's rules.
	Facts       recipe.ConnectorFacts
	Connections ConnectionResolver
	Checker     ConnectionChecker
	Children    ChildLauncher
	Clock       shadway.Clock
	Logger      *slog.Logger
	Limits      Limits
}

// Driver runs recipe firings on the operation runner.
type Driver struct {
	store       *storage.Store
	connectors  recipe.Registry
	facts       recipe.ConnectorFacts
	connections ConnectionResolver
	checker     ConnectionChecker
	children    ChildLauncher
	clock       shadway.Clock
	logger      *slog.Logger
	limits      Limits
}

var _ operation.LoopDriver = (*Driver)(nil)

// NewDriver builds the recipe driver.
func NewDriver(d Deps) (*Driver, error) {
	if d.Store == nil {
		return nil, errors.New("recipebind: Store is required")
	}
	if d.Clock == nil {
		return nil, errors.New("recipebind: Clock is required")
	}
	logger := d.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &Driver{
		store: d.Store, connectors: d.Connectors, facts: d.Facts, connections: d.Connections, checker: d.Checker, children: d.Children, clock: d.Clock, logger: logger, limits: d.Limits.withDefaults(),
	}, nil
}

// Kind names the operations this driver runs.
func (d *Driver) Kind() string { return Kind }

// Mode is ModeLoop: a firing is leased and driven.
func (d *Driver) Mode() operation.Mode { return operation.ModeLoop }

// Drive runs one leased firing until it finishes, parks, or fails. It
// rebuilds the walk from the pinned graph and the journal every time, so a
// takeover after a crash continues exactly where the journal ends.
func (d *Driver) Drive(ctx context.Context, h *operation.Handle) error {
	op := h.Op()
	if op.Status == storage.OpQueued {
		if h.Stopped() {
			return h.Settle(ctx, storage.OpCanceled, "", "Canceled before it started.", nil)
		}
		if err := h.Transition(ctx, storage.OpRunning, "running"); err != nil {
			return err
		}
	}
	firing, err := d.store.GetRecipeFiring(ctx, op.ID)
	if errors.Is(err, storage.ErrNotFound) {
		return h.Settle(ctx, storage.OpFailed, string(recipe.CodeBadInput), "This firing has no recipe recorded.", nil)
	}
	if err != nil {
		return err
	}
	// A firing runs the revision it pins, or the graph it carries (an app's
	// own tool, generated from the connector when it was called).
	kind, raw := recipe.KindAction, firing.Graph
	if len(raw) == 0 {
		rev, err := d.store.GetCapabilityRevisionByID(ctx, firing.CapabilityRevisionID, op.OrgID, op.Mode)
		if err != nil {
			return err
		}
		kind, raw = recipe.Kind(rev.Kind), rev.Graph
	}
	graph, err := recipe.Parse(raw)
	if err != nil || len(raw) == 0 {
		return h.Settle(ctx, storage.OpFailed, string(recipe.CodeBadInput), "The recipe this firing pins could not be read.", nil)
	}
	inputs := map[string]any{}
	if len(firing.Inputs) > 0 {
		if err := json.Unmarshal(firing.Inputs, &inputs); err != nil {
			return h.Settle(ctx, storage.OpFailed, string(recipe.CodeBadInput), "The firing's inputs could not be read.", nil)
		}
	}
	steps, err := d.store.ListRecipeSteps(ctx, op.ID)
	if err != nil {
		return err
	}
	led := newJournalLedger(d.store, h, steps)
	io := &liveIO{d: d, h: h, led: led, firing: firing, capName: firing.CapabilityName, nest: nestingOf(op)}
	if err := io.loadEffects(ctx); err != nil {
		return err
	}
	e := newEngine(kind, graph, firing.CapabilityName, inputs, led, io, d.limits)
	e.launch = ChildRequest{
		ParentOperationID: op.ID, TaskID: op.TaskID, MandateID: op.MandateID, OrgID: op.OrgID, Mode: op.Mode,
	}
	if h.Stopped() {
		return d.finish(ctx, h, led, e, &halt{stop: true})
	}
	// A firing that has taken steps passed the checks when it started. An
	// app's own tool is the connector itself, with nothing of its own to
	// check before first use.
	if len(steps) == 0 && firing.CapabilityRevisionID != "" {
		if hl := io.firstUse(ctx, graph); hl != nil {
			return d.finish(ctx, h, led, e, hl)
		}
	}
	return d.finish(ctx, h, led, e, e.run(ctx))
}

// finish settles the operation for how the walk ended. A park leaves it as
// the walk arranged; an infrastructure error is returned for the runner.
func (d *Driver) finish(ctx context.Context, h *operation.Handle, led *journalLedger, e *engine, hl *halt) error {
	switch {
	case hl != nil && hl.err != nil:
		return hl.err
	case hl != nil && hl.park:
		return nil
	}
	outcome := firingOutcome(e, hl)
	if hl == nil {
		outputs, err := json.Marshal(e.outputs)
		if err != nil {
			return fmt.Errorf("recipebind: encode outputs: %w", err)
		}
		if err := d.store.SetRecipeFiringOutputs(ctx, h.Op().ID, storage.OpFence{Token: h.LeaseToken()}, outputs, led.take()); err != nil {
			return err
		}
		return h.SettleWithEvidence(ctx, storage.OpCompleted, "", completedSummary(e), outcome, e.evidence(h.Op().ID))
	}
	if err := led.flush(ctx); err != nil {
		return err
	}
	if hl.stop {
		return h.Settle(ctx, storage.OpCanceled, "canceled", "Canceled.", outcome)
	}
	return h.Settle(ctx, storage.OpFailed, string(hl.code), hl.message, outcome)
}

// firingOutcome is the operation's terminal outcome: what the firing
// returned, the facts its Verify steps confirmed, and why it stopped.
func firingOutcome(e *engine, hl *halt) []byte {
	out := map[string]any{"outputs": e.outputs, "writes": e.writes}
	if len(e.verified) > 0 {
		out["verified"] = e.verified
	}
	if hl != nil && !hl.stop {
		out["error"] = map[string]any{"code": hl.code, "message": hl.message}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return raw
}

// evidence names what proves a finished firing did what it says: each Verify
// step that read a write back. It is empty when any landed write went
// unchecked (an app's own send tool, a website step), so the job treats that
// firing like any other write the channel accepted. A firing that wrote
// nothing proves itself the way a read does.
func (e *engine) evidence(opID string) []string {
	checked := make(map[string]bool, len(e.verified))
	for id := range e.verified {
		checked[e.nodes[id].Target] = true
	}
	for _, w := range e.applied {
		// A child action's completion is its own Verify steps passing.
		if !checked[w.node] && e.nodes[w.node].Type != recipe.NodeUseAction {
			return nil
		}
	}
	if len(e.verified) == 0 {
		return []string{opID}
	}
	refs := make([]string, 0, len(e.verified))
	for _, id := range sortedKeys(e.verified) {
		refs = append(refs, opID+"#"+id)
	}
	return refs
}

func completedSummary(e *engine) string {
	switch {
	case e.writes == 0:
		return "Finished."
	case len(e.verified) > 0:
		names := sortedKeys(e.verified)
		slices.Sort(names)
		return fmt.Sprintf("Finished with %d write%s, verified by %v.", e.writes, plural(e.writes), names)
	default:
		return fmt.Sprintf("Finished with %d write%s.", e.writes, plural(e.writes))
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
