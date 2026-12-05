package runtimeadapt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/entitlements"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/execution"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Store is the runtime's agent.Store backed by shadwayd's Postgres. It is the one
// place authority becomes trust: LoadTask reconstructs the signed mandate the
// service stored and re-verifies it under the signing keyring before handing it to
// the loop, so a tampered or foreign-signed document never governs a run. State
// loading and saving are thin pass-throughs to the replay checkpoint the store
// already owns.
type Store struct {
	db       *storage.Store
	verifier shadway.Signer
}

var _ agent.Store = (*Store)(nil)

// NewStore binds the runtime's Store port to a storage.Store and the verifying
// keyring. The verifier is the same signer the service signs mandates with; the
// mandate is signed once at creation and re-verified on every load, so a key
// rotation that drops the signing key would correctly refuse to load older runs.
func NewStore(db *storage.Store, verifier shadway.Signer) *Store {
	return &Store{db: db, verifier: verifier}
}

// LoadTask implements agent.Store. It resolves the task's current run, verifies the
// signed authority, and assembles the agent.Task the loop plans against.
//
// Grants are rebuilt from the mandate's capability namespaces rather than stored:
// the mandate's Capabilities ARE the authority, and a grant only says which vault
// handle an already-authorized action's channel receives. A namespace backed by a
// managed resource is wired to the task's pinned resource of that type — pinned on
// first load and stable thereafter, so a running mandate keeps one sender even as
// newer resources provision. A namespace with no managed resource, or none active
// yet, carries no handle; the executor refuses the latter until one comes up.
func (s *Store) LoadTask(ctx context.Context, taskID string) (agent.Task, error) {
	tm, err := s.db.LoadMandateForTask(ctx, taskID)
	if err != nil {
		return agent.Task{}, err
	}

	var m shadway.Mandate
	if err := json.Unmarshal(tm.SignedDocument, &m); err != nil {
		return agent.Task{}, fmt.Errorf("runtimeadapt: unmarshal signed mandate for task %s: %w", taskID, err)
	}
	// Re-verify on every load: the stored document is authority only if its
	// signature still checks out under a trusted key. This is the gateway's
	// tamper-evidence guarantee, enforced at the moment of use rather than trusted
	// from the moment of write.
	if err := m.Verify(s.verifier); err != nil {
		return agent.Task{}, fmt.Errorf("runtimeadapt: signed mandate for task %s failed verification: %w", taskID, err)
	}

	grants := make([]shadway.Grant, len(m.Capabilities))
	for i, namespace := range m.Capabilities {
		ref, err := s.credentialRefFor(ctx, tm, m, taskID, namespace)
		if err != nil {
			return agent.Task{}, err
		}
		grants[i] = shadway.Grant{Capability: namespace, CredentialRef: ref}
	}

	sourceGrants, err := s.sourceBindings(ctx, tm, m)
	if err != nil {
		return agent.Task{}, err
	}

	return agent.Task{
		ID:            taskID,
		Family:        tm.AgentName,
		Goal:          tm.Objective,
		Mandate:       m,
		OrgID:         tm.OrgID,
		Mode:          tm.Mode,
		Grants:        grants,
		SourceGrants:  sourceGrants,
		Guidance:      tm.Guidance,
		ConfigVersion: int(tm.ConfigVersion),
	}, nil
}

// sourceBindings wires each granted source instance to the credential its
// adapter runs under. An instance backed by a connection (a mailbox) uses
// that managed resource's credential ref; a built-in uses none. An instance
// the catalog no longer has gets an empty binding: the retrieval gateway
// denies it at use, and the load must not fail for it.
func (s *Store) sourceBindings(ctx context.Context, tm storage.TaskMandate, m shadway.Mandate) ([]shadway.SourceBinding, error) {
	if len(m.Sources) == 0 {
		return nil, nil
	}
	out := make([]shadway.SourceBinding, 0, len(m.Sources))
	for _, g := range m.Sources {
		b := shadway.SourceBinding{SourceInstanceID: g.SourceInstanceID}
		inst, err := s.db.GetSourceInstance(ctx, g.SourceInstanceID, tm.OrgID, tm.Mode)
		switch {
		case errors.Is(err, storage.ErrNotFound):
		case err != nil:
			return nil, err
		case inst.Instance.ConnectionID != "":
			b.CredentialRef = execution.BuildCredentialRef(tm.OrgID, tm.Mode, tm.MandateID, inst.Instance.ConnectionID)
		}
		out = append(out, b)
	}
	return out, nil
}

// credentialRefFor builds the grant handle for one namespace: the credential ref
// of the task's pinned managed resource. A namespace whose add-on runs against no
// managed resource, or that has no active resource pinned yet, gets an empty
// handle — the executor treats the latter as temporarily unavailable.
func (s *Store) credentialRefFor(ctx context.Context, tm storage.TaskMandate, m shadway.Mandate, taskID, namespace string) (string, error) {
	addon, ok := entitlements.AddonFor(namespace)
	if !ok || addon.ExecutionResourceType == "" {
		return "", nil
	}
	resourceID, err := s.pinnedResource(ctx, tm, m, taskID, namespace, addon)
	if err != nil {
		return "", err
	}
	if resourceID == "" {
		return "", nil
	}
	return execution.BuildCredentialRef(tm.OrgID, tm.Mode, tm.MandateID, resourceID), nil
}

// pinnedResource resolves the resource a task uses for a namespace and snapshots
// it into the task's pin, so every later wake of a running mandate resolves the
// SAME resource even if the agent is later reassigned. An existing pin always
// stands. On a miss the resource is selected by the add-on's assignment scope:
//   - agent-scoped: the number currently assigned to the task's agent, so all of
//     one agent's tasks share its number;
//   - a person's inbox: the one the job was granted, else its starter's own;
//   - other task-scoped resources: the newest active resource of the type.
//
// The selected resource is pinned insert-once, so concurrent loads converge. An
// empty string means no resource is assigned yet — the executor reads that as
// temporarily unavailable.
func (s *Store) pinnedResource(ctx context.Context, tm storage.TaskMandate, m shadway.Mandate, taskID, namespace string, addon entitlements.Addon) (string, error) {
	pin, err := s.db.GetTaskResourcePin(ctx, taskID, namespace)
	if err == nil {
		return pin.ResourceID, nil
	}
	if !errors.Is(err, storage.ErrNotFound) {
		return "", err
	}

	resourceID, err := s.selectResource(ctx, tm, m, addon)
	if err != nil || resourceID == "" {
		return "", err
	}
	saved, err := s.db.PutTaskResourcePin(ctx, taskID, namespace, resourceID)
	if err != nil {
		return "", err
	}
	return saved.ResourceID, nil
}

// selectResource picks the resource to pin on a task's first load, honoring the
// add-on's assignment scope.
func (s *Store) selectResource(ctx context.Context, tm storage.TaskMandate, m shadway.Mandate, addon entitlements.Addon) (string, error) {
	if addon.AssignmentScope == entitlements.ScopeAgent {
		if tm.AgentID == "" {
			return "", nil
		}
		pn, err := s.db.GetPhoneNumberByAgent(ctx, tm.AgentID, tm.OrgID, tm.Mode)
		if errors.Is(err, storage.ErrNotFound) {
			// A job's agent with no number of its own calls from the
			// workspace's default number, as the person sees it on the
			// Numbers page.
			return s.defaultPhoneResource(ctx, tm)
		}
		if err != nil {
			return "", err
		}
		return pn.ResourceID, nil
	}
	if addon.ExecutionResourceType == inboxResourceType {
		return s.selectInbox(ctx, tm, m)
	}
	rows, err := s.db.ListManagedResources(ctx, tm.OrgID, tm.Mode, storage.ManagedResourceFilter{
		ResourceTypes: []string{addon.ExecutionResourceType},
		Statuses:      []string{storage.ResourceActive},
	}, 1, nil, nil)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", nil
	}
	return rows[0].ID, nil
}

// defaultPhoneResource is the workspace's default number's resource, or ""
// when it has none that can place calls.
func (s *Store) defaultPhoneResource(ctx context.Context, tm storage.TaskMandate) (string, error) {
	pn, err := s.db.GetDefaultPhoneNumber(ctx, tm.OrgID, tm.Mode)
	if errors.Is(err, storage.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	switch pn.AssignmentStatus {
	case storage.PhoneAssigned, storage.PhoneAvailable:
		return pn.ResourceID, nil
	}
	return "", nil
}

// inboxResourceType is a connected Gmail or Outlook inbox. It belongs to the
// person who connected it, unlike the workspace's shared resources.
const inboxResourceType = "email_inbox"

// selectInbox picks the inbox a job sends from. A job sends as the person who
// started it, so it uses the inbox its signed mandate grants as a source (the
// one shown on the card at Start), and otherwise the newest inbox the starter
// connected. A teammate's inbox is never chosen: with neither, the job has no
// inbox and mailbox sends report it unavailable.
func (s *Store) selectInbox(ctx context.Context, tm storage.TaskMandate, m shadway.Mandate) (string, error) {
	for _, g := range m.Sources {
		inst, err := s.db.GetSourceInstance(ctx, g.SourceInstanceID, tm.OrgID, tm.Mode)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", err
		}
		if inst.Instance.ConnectionID == "" {
			continue
		}
		res, err := s.db.GetManagedResource(ctx, inst.Instance.ConnectionID, tm.OrgID, tm.Mode)
		if errors.Is(err, storage.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", err
		}
		if res.ResourceType == inboxResourceType && res.Status == storage.ResourceActive {
			return res.ID, nil
		}
	}
	if tm.CreatedBy == "" {
		return "", nil
	}
	res, err := s.db.OwnedActiveResource(ctx, tm.OrgID, tm.Mode, inboxResourceType, tm.CreatedBy)
	if errors.Is(err, storage.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return res.ID, nil
}

// LoadState implements agent.Store, returning the task's replay checkpoint (the
// zero State for a run that has never saved).
func (s *Store) LoadState(ctx context.Context, taskID string) (agent.State, error) {
	return s.db.LoadState(ctx, taskID)
}

// SaveState implements agent.Store, upserting the replay checkpoint. It is a
// replacement keyed by taskID; repeating the same save writes no second row.
func (s *Store) SaveState(ctx context.Context, taskID string, st agent.State) error {
	return s.db.SaveState(ctx, taskID, st)
}
