package recipebind

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Result error codes the channel records for an action it cannot place.
const (
	// ErrCodeNotRecipe: the task's mandate pinned no recipe under this name,
	// so nothing can run it. The same refusal an unbound namespace gets.
	ErrCodeNotRecipe = "not_executable"
	// ErrCodeLimit: the mandate is at its open-operation cap.
	ErrCodeLimit = "operations_limit"
)

// Channel places recipe firings. It is bound once as the channel registry's
// fallback, so it receives every action no first-party channel claims, and
// runs one only when the calling task's mandate pinned a published recipe
// action under that name. Anything else is refused as unknown, exactly as an
// unbound namespace would be.
type Channel struct {
	store *storage.Store
}

var _ shadway.Channel = (*Channel)(nil)

// NewChannel builds the recipe channel over the store.
func NewChannel(store *storage.Store) *Channel { return &Channel{store: store} }

// Execute places a firing of the pinned recipe and returns its operation
// handle. The placement is idempotent on the execution key: a replayed
// execution returns the operation it already placed.
func (c *Channel) Execute(ctx context.Context, ex shadway.Execution) (shadway.Result, error) {
	taskID := taskIDFromKey(ex.IdempotencyKey)
	if taskID == "" {
		return refused(channel.ErrCodeUnknownAction), nil
	}
	pinned, err := c.store.PinnedRecipeRevision(ctx, taskID, ex.Action.Name)
	if errors.Is(err, storage.ErrNotFound) {
		return refused(channel.ErrCodeUnknownAction), nil
	}
	if err != nil {
		return shadway.Result{}, err
	}
	if pinned.Revision.GraphHash == "" || pinned.Revision.Kind != string(recipe.KindAction) {
		return refused(ErrCodeNotRecipe), nil
	}
	return Place(ctx, c.store, ex, taskID, pinned.Revision, pinned.Name, ex.Action.Params, "")
}

// Place places a firing of revision rev of the action named name, with the
// given inputs, for the task the execution belongs to, and returns its
// operation handle. The placement is idempotent on the execution key.
// grantedBy names the capability whose grant covers the firing's writes when
// it is not the action itself (actions.run for an action a job found); empty
// means the action's own grant.
func Place(ctx context.Context, store *storage.Store, ex shadway.Execution, taskID string, rev storage.CapabilityRevision, name string, params map[string]any, grantedBy string) (shadway.Result, error) {
	return place(ctx, store, ex, taskID, rev.Description, storage.NewRecipeFiring{
		CapabilityID: rev.CapabilityID, CapabilityRevisionID: rev.ID, CapabilityName: name,
	}, rev.ID, params, grantedBy)
}

// PlaceGraph places a firing that runs a graph it carries rather than a
// published revision: an app's own tool, generated from the connector.
func PlaceGraph(ctx context.Context, store *storage.Store, ex shadway.Execution, taskID, name, description string, g recipe.Graph, params map[string]any, grantedBy string) (shadway.Result, error) {
	raw, err := json.Marshal(g)
	if err != nil {
		return shadway.Result{}, fmt.Errorf("recipebind: encode graph: %w", err)
	}
	hash, err := recipe.Hash(g)
	if err != nil {
		return shadway.Result{}, err
	}
	return place(ctx, store, ex, taskID, description, storage.NewRecipeFiring{CapabilityName: name, Graph: raw}, hash, params, grantedBy)
}

func place(ctx context.Context, store *storage.Store, ex shadway.Execution, taskID, description string, f storage.NewRecipeFiring, fingerprint string, params map[string]any, grantedBy string) (shadway.Result, error) {
	tm, err := store.LoadMandateForTask(ctx, taskID)
	if err != nil {
		return shadway.Result{}, fmt.Errorf("recipebind: resolve tenant for task %s: %w", taskID, err)
	}
	inputs, err := json.Marshal(nonNilParams(params))
	if err != nil {
		return shadway.Result{}, fmt.Errorf("recipebind: encode inputs: %w", err)
	}
	f.Inputs = inputs
	var bounds []byte
	if grantedBy != "" {
		if bounds, err = json.Marshal(map[string]any{"nesting": nesting{GrantedBy: grantedBy}}); err != nil {
			return shadway.Result{}, fmt.Errorf("recipebind: encode bounds: %w", err)
		}
	}
	op, _, err := store.PlaceRecipeFiring(ctx, storage.NewOperation{
		ExecutionKey: ex.IdempotencyKey, OrgID: tm.OrgID, Mode: tm.Mode,
		TaskID: taskID, MandateID: tm.MandateID, AgentID: tm.AgentID,
		Kind: Kind, RunMode: storage.RunModeLoop, Objective: truncate(description, 2000),
		AuthorityVersion: "", Prohibitions: ex.Authority.Prohibitions, MaxSpendMinor: ex.Authority.MaxSpendMinor,
		Bounds:            bounds,
		RequestHash:       requestHash(fingerprint, inputs),
		ParentOperationID: ex.ParentOperationID, OriginInvocationID: ex.OriginInvocationID,
	}, f)
	if errors.Is(err, storage.ErrOperationLimit) {
		return refused(ErrCodeLimit), nil
	}
	if err != nil {
		return shadway.Result{}, err
	}
	return shadway.Result{
		OK:     true,
		Output: map[string]any{"operation": op.ID, "status": op.Status},
		OutputLabels: map[string]shadway.SecurityLabel{
			"operation": trusted(), "status": trusted(),
		},
		Proof:     "operation://" + op.ID,
		Operation: &shadway.OperationPlacement{ID: op.ID, Kind: ex.Action.Name, Status: op.Status},
	}, nil
}

func refused(code string) shadway.Result {
	return shadway.Result{OK: false, Err: code}
}

func trusted() shadway.SecurityLabel {
	return shadway.SecurityLabel{Integrity: shadway.IntegrityTrusted, Confidentiality: shadway.ConfidentialityPublic}
}

func nonNilParams(p map[string]any) map[string]any {
	if p == nil {
		return map[string]any{}
	}
	return p
}

// requestHash fingerprints the revision and inputs a firing was placed with.
func requestHash(revisionID string, inputs []byte) string {
	sum := sha256.Sum256(append([]byte(revisionID+"\x00"), inputs...))
	return hex.EncodeToString(sum[:])
}

// TaskIDFromKey derives the owning task from the agent loop's key shape
// "exec:{task}:{wake}:{idx}" ("" when the key is foreign).
func TaskIDFromKey(key string) string { return taskIDFromKey(key) }

// taskIDFromKey derives the owning task from the agent loop's key shape
// "exec:{task}:{wake}:{idx}" ("" when the key is foreign).
func taskIDFromKey(key string) string {
	parts := strings.Split(key, ":")
	if len(parts) != 4 || parts[0] != "exec" {
		return ""
	}
	return parts[1]
}

func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}
