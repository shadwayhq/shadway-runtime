package service

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ManagedCapabilitySpec is one managed provider's contribution to the built-in
// catalog: its full action vocabulary (every action is cataloged) and the subset
// whose execution is enabled. Binding a provider is deliberately not enough to
// run its actions — an action runs only if it is on Activate, so a provider can
// declare an action in its descriptor while the catalog keeps it unavailable.
type ManagedCapabilitySpec struct {
	Vocabulary shadway.Vocabulary
	Activate   []string
}

// SyncManagedCapabilities upserts the built-in capabilities for a tenant from a
// set of managed providers and flips execution_mode to available for the
// activated actions only. It is idempotent: an unchanged contract is a no-op, a
// changed one appends a revision, and re-running never enables an action that is
// not on an Activate list. Callers run it on entitlement grant.
func SyncManagedCapabilities(ctx context.Context, store *storage.Store, orgID, mode string, specs []ManagedCapabilitySpec) error {
	for _, spec := range specs {
		for _, action := range spec.Vocabulary.Specs() {
			newCap, err := capabilityFromActionSpec(action)
			if err != nil {
				return err
			}
			newCap.OrgID, newCap.Mode = orgID, mode
			if _, err := store.UpsertBuiltInCapability(ctx, newCap); err != nil {
				return err
			}
		}
		for _, name := range spec.Activate {
			if err := store.SetCapabilityExecutionMode(ctx, orgID, mode, name, "available"); err != nil {
				return fmt.Errorf("service: activate managed capability %s: %w", name, err)
			}
		}
	}
	return nil
}

// capabilityFromActionSpec derives a built-in capability's stored contract from a
// provider action spec. The action spec carries the schemas, effect, and
// idempotency; risk and verification are derived conservatively from the effect,
// since the vocabulary does not declare them.
func capabilityFromActionSpec(a shadway.ActionSpec) (storage.NewCapability, error) {
	input, err := jsonSchema(a.Params)
	if err != nil {
		return storage.NewCapability{}, fmt.Errorf("service: build input schema for %s: %w", a.Name, err)
	}
	output, err := jsonSchema(a.Output)
	if err != nil {
		return storage.NewCapability{}, fmt.Errorf("service: build output schema for %s: %w", a.Name, err)
	}
	effect := string(a.Effect)
	if effect == "" {
		effect = defaultEffect
	}
	return storage.NewCapability{
		Name: a.Name, Description: a.Description,
		Risk: defaultRisk, Effect: effect,
		InputSchema: input, OutputSchema: output, Authorize: []byte("{}"),
		Verify: verifyForEffect(effect), Idempotency: idempotencyOf(a.Idempotent),
		SchemaHash: schemaHash(input, output),
		// The consequence floor the ActionResolver reads to assess each action.
		// The vocabulary is the source of truth; a nil Impacts stores as the
		// empty array the column defaults to.
		Consequence: string(a.Consequence), Impacts: a.Impacts, MaterialAmountMinor: a.MaterialAmountMinor,
	}, nil
}

// verifyForEffect picks the capability verification policy: a write is checked
// read-after-write (email's highest-consequence path), a read needs none.
func verifyForEffect(effect string) string {
	if effect == string(shadway.EffectRead) {
		return "none"
	}
	return "read_after_write"
}

// idempotencyOf maps an action's replay-safety onto the capability vocabulary: a
// naturally replayable action (a read, a status poll) is native; a mutation that
// must honor an idempotency key is keyed.
func idempotencyOf(idempotent bool) string {
	if idempotent {
		return "native"
	}
	return "keyed"
}

// jsonSchema renders a parameter list as a canonical JSON Schema object. Building
// from a Go map makes json.Marshal sort keys, so equal vocabularies hash equally
// — the property the stored schema hash depends on.
func jsonSchema(params []shadway.ParamSpec) ([]byte, error) {
	properties := make(map[string]any, len(params))
	required := make([]string, 0, len(params))
	for _, p := range params {
		properties[p.Key] = propertySchema(p)
		if p.Required {
			required = append(required, p.Key)
		}
	}
	schema := map[string]any{
		"type":       "object",
		"properties": properties,
		// A tool accepts exactly its declared params: nothing else. This is what
		// lets the vendor reject a wrong-tool call (a send body handed to a read
		// tool) at the grammar level, and the runtime schema check reject it before
		// dispatch. The __shadway grounding sidecar is added to the advertised copy
		// at request time, so it is a declared property there and never trips this.
		"additionalProperties": false,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// propertySchema renders one parameter as its JSON Schema fragment. ParamType
// maps 1:1 onto JSON Schema primitives; the declared constraints are carried so
// the fragment is a faithful, deterministic fingerprint of the contract.
func propertySchema(p shadway.ParamSpec) map[string]any {
	frag := map[string]any{}
	switch p.Type {
	case shadway.ParamStringList:
		frag["type"] = "array"
		frag["items"] = map[string]any{"type": "string"}
	case shadway.ParamObjectList:
		frag["type"] = "array"
		frag["items"] = map[string]any{"type": "object"}
	default:
		frag["type"] = string(p.Type)
	}
	if desc := protectedDescription(p); desc != "" {
		frag["description"] = desc
	}
	if p.Protected != nil {
		// Carry the protected sidecar into the schema as an extension keyword, the
		// only channel by which the disclosure kind and projection survive schema
		// compilation and reach the resolver at execution time. The value stays a
		// string alias to the model; this metadata is for the runtime, not the model.
		frag["x-protected"] = map[string]any{
			"kind":       string(p.Protected.Kind),
			"projection": string(p.Protected.Projection),
		}
	}
	if p.ProtectedList != nil {
		// Same channel as x-protected, for the list-shaped sidecar. Only the sink
		// travels: the projection each alias may take is the sink's policy, decided
		// at authorization time against the value the alias resolves to.
		frag["x-protected-list"] = map[string]any{"sink": string(p.ProtectedList.Sink)}
	}
	if p.Role != "" {
		// The input role travels the same way as x-protected: an extension
		// keyword the runtime reads back to decide audience and which text a
		// judge reads, instead of guessing from key names.
		frag["x-role"] = string(p.Role)
	}
	if len(p.Enum) > 0 {
		frag["enum"] = p.Enum
	}
	if p.Min != nil {
		frag["minimum"] = *p.Min
	}
	if p.Max != nil {
		frag["maximum"] = *p.Max
	}
	if p.MaxLen > 0 {
		// MaxLen bounds a string's length and a list's item count; place it on the
		// key JSON Schema uses for each shape.
		if p.Type == shadway.ParamStringList || p.Type == shadway.ParamObjectList {
			frag["maxItems"] = p.MaxLen
		} else {
			frag["maxLength"] = p.MaxLen
		}
	}
	return frag
}

// protectedDescription returns the description the model sees for a parameter. A
// protected param takes an alias from the task's protected inventory, never the
// value, so its schema says exactly that. The value never reaches the model, so
// the schema is the only place to state the contract.
func protectedDescription(p shadway.ParamSpec) string {
	hint := ""
	switch {
	case p.Protected != nil:
		hint = "Pass the alias for this value from your protected inventory, not the value itself."
	case p.ProtectedList != nil:
		hint = "Pass aliases from your protected inventory, never values. Only a masked projection of each one reaches the other side."
	default:
		return p.Description
	}
	if p.Description == "" {
		return hint
	}
	return p.Description + " " + hint
}
