package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ChangeKind is the operation a person's change to an action runs as. The
// author writes the change, which can take minutes, so the request returns
// at once and the change is read back by id.
const ChangeKind = "actions.change"

// maxChangeMessage bounds what a person may ask in one change.
const maxChangeMessage = 4000

var (
	// ErrChangeMessage is returned for an empty or overlong change request.
	ErrChangeMessage = errors.New("service: say what should be different, in at most 4000 characters")
	// ErrNotAnAction is returned when a change or restore names something
	// other than a published graph action.
	ErrNotAnAction = errors.New("service: only actions Shadway runs from steps can be changed this way")
)

// ChangeBounds is a change request, kept in its operation's bounds.
type ChangeBounds struct {
	CapabilityID string `json:"capability_id"`
	Message      string `json:"message"`
	// ActorID is the person who asked; the revision is published in their
	// name.
	ActorID string `json:"actor_id"`
}

// ChangeOutcome is what a finished change published. CapabilityID names
// the action a make created; a change of an existing action leaves it empty.
type ChangeOutcome struct {
	CapabilityID string `json:"capability_id,omitempty"`
	Revision     int32  `json:"revision"`
	Summary      string `json:"summary"`
}

// Change is a person's change to an action and, once it is published, the
// revision it made.
type Change struct {
	Operation    storage.Operation
	CapabilityID string
	Message      string
	// Summary says in plain words what changed, or why nothing did.
	Summary  string
	Revision *storage.CapabilityRevision
}

// RequestChange asks the author to change an action as the person says.
func (s *Recipes) RequestChange(ctx context.Context, orgID, mode, actorID, capabilityID, message string) (Change, error) {
	if _, err := s.graphAction(ctx, orgID, mode, capabilityID); err != nil {
		return Change{}, err
	}
	return s.requestChange(ctx, orgID, mode, actorID, capabilityID, message)
}

// RequestMake asks the author to make a new action as the person describes
// it ("send a weekly status update"). It runs as a change of no action yet,
// so the same author and checks make it, and it is read back with Make.
func (s *Recipes) RequestMake(ctx context.Context, orgID, mode, actorID, message string) (Change, error) {
	return s.requestChange(ctx, orgID, mode, actorID, "", message)
}

func (s *Recipes) requestChange(ctx context.Context, orgID, mode, actorID, capabilityID, message string) (Change, error) {
	message = strings.TrimSpace(message)
	if message == "" || len([]rune(message)) > maxChangeMessage {
		return Change{}, ErrChangeMessage
	}
	bounds, err := json.Marshal(ChangeBounds{CapabilityID: capabilityID, Message: message, ActorID: actorID})
	if err != nil {
		return Change{}, fmt.Errorf("service: encode change: %w", err)
	}
	sum := sha256.Sum256(bounds)
	op, _, err := s.store.ClaimOperation(ctx, storage.NewOperation{
		ExecutionKey: ids.New("chg"), OrgID: orgID, Mode: mode,
		Kind: ChangeKind, RunMode: storage.RunModeLoop, Objective: truncateRunes(message, 2000),
		Bounds: bounds, RequestHash: hex.EncodeToString(sum[:]),
	})
	if err != nil {
		return Change{}, err
	}
	if s.wake != nil {
		s.wake()
	}
	return Change{Operation: op, CapabilityID: capabilityID, Message: message}, nil
}

// Change reads a change request of an action.
func (s *Recipes) Change(ctx context.Context, orgID, mode, capabilityID, changeID string) (Change, error) {
	return s.readChange(ctx, orgID, mode, capabilityID, changeID)
}

// Make reads a request to make a new action. Once it completes, its
// CapabilityID names the action it made.
func (s *Recipes) Make(ctx context.Context, orgID, mode, makeID string) (Change, error) {
	return s.readChange(ctx, orgID, mode, "", makeID)
}

func (s *Recipes) readChange(ctx context.Context, orgID, mode, capabilityID, changeID string) (Change, error) {
	op, err := s.store.GetOperation(ctx, changeID)
	if err != nil {
		return Change{}, err
	}
	var b ChangeBounds
	if op.OrgID != orgID || op.Mode != mode || op.Kind != ChangeKind ||
		json.Unmarshal(op.Bounds, &b) != nil || b.CapabilityID != capabilityID {
		return Change{}, storage.ErrNotFound
	}
	c := Change{Operation: op, CapabilityID: capabilityID, Message: b.Message, Summary: op.ProgressSummary}
	if op.Status != storage.OpCompleted {
		return c, nil
	}
	var out ChangeOutcome
	if err := json.Unmarshal(op.Outcome, &out); err != nil {
		return Change{}, fmt.Errorf("service: decode change outcome %s: %w", op.ID, err)
	}
	if capabilityID == "" {
		c.CapabilityID = out.CapabilityID
	}
	rev, err := s.store.GetCapabilityRevision(ctx, c.CapabilityID, orgID, mode, out.Revision)
	if err != nil {
		return Change{}, err
	}
	c.Summary, c.Revision = out.Summary, &rev
	return c, nil
}

// Restore publishes an earlier revision's graph and description again, as a
// new revision. Its version numbers follow from what it promises, as any
// publish's do: restoring a change of how the action works returns to the
// same contract under a new implementation.
func (s *Recipes) Restore(ctx context.Context, orgID, mode, actorID, capabilityID string, revision int32) (storage.PublishedRevision, error) {
	c, err := s.graphAction(ctx, orgID, mode, capabilityID)
	if err != nil {
		return storage.PublishedRevision{}, err
	}
	old, err := s.store.GetCapabilityRevision(ctx, capabilityID, orgID, mode, revision)
	if err != nil {
		return storage.PublishedRevision{}, err
	}
	if len(old.Graph) == 0 {
		return storage.PublishedRevision{}, ErrRecipeNoGraph
	}
	description := old.Description
	return s.PublishRevision(ctx, orgID, mode, capabilityID, RevisionRequest{
		ExpectedRevision: c.CurrentRevision, Description: &description, Graph: old.Graph, ActorID: actorID,
		Origin: Origin{Title: old.Title, Summary: fmt.Sprintf("Went back to version %d.", revision)},
	})
}

// graphAction reads a capability that is a published graph action.
func (s *Recipes) graphAction(ctx context.Context, orgID, mode, capabilityID string) (storage.Capability, error) {
	c, err := s.store.GetCapability(ctx, capabilityID, orgID, mode)
	if err != nil {
		return storage.Capability{}, err
	}
	switch {
	case c.BuiltIn:
		return storage.Capability{}, ErrRecipeBuiltIn
	case c.ArchivedAt != nil:
		return storage.Capability{}, storage.ErrCapabilityArchived
	case c.Kind != string(recipe.KindAction):
		return storage.Capability{}, ErrNotAnAction
	}
	return c, nil
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}
