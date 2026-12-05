package shadway

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
)

// ParamType is the closed set of shapes an action parameter (or output field)
// may take. The set maps 1:1 onto JSON Schema primitives — deliberately, so a
// declared vocabulary can be rendered as LLM tool definitions and, later, as
// an OpenAPI document without translation logic. There is no expression
// language and no recursive schema nesting; richness lives in the channel,
// not the schema.
type ParamType string

const (
	// ParamString is JSON Schema {"type":"string"}.
	ParamString ParamType = "string"
	// ParamInteger is JSON Schema {"type":"integer"}. Because action params
	// arrive as JSON-decoded map[string]any, an integral float64 satisfies it.
	ParamInteger ParamType = "integer"
	// ParamNumber is JSON Schema {"type":"number"}.
	ParamNumber ParamType = "number"
	// ParamBoolean is JSON Schema {"type":"boolean"}.
	ParamBoolean ParamType = "boolean"
	// ParamStringList is JSON Schema {"type":"array","items":{"type":"string"}} —
	// the one composite, common enough (recipient lists) to earn a first-class
	// type instead of an opaque object.
	ParamStringList ParamType = "string_list"
	// ParamObject is JSON Schema {"type":"object"}, opaque: its interior is not
	// machine-validated. Use sparingly and document the contract in prose; a
	// param that can be a scalar or a list should be one of those instead.
	ParamObject ParamType = "object"
	// ParamObjectList is JSON Schema
	// {"type":"array","items":{"type":"object"}}. Object interiors remain
	// opaque, but the array and every item are shape-validated.
	ParamObjectList ParamType = "object_list"
)

// valid reports whether t is a member of the closed set.
func (t ParamType) valid() bool {
	switch t {
	case ParamString, ParamInteger, ParamNumber, ParamBoolean, ParamStringList, ParamObject, ParamObjectList:
		return true
	}
	return false
}

// numeric reports whether t admits Min/Max bounds.
func (t ParamType) numeric() bool { return t == ParamInteger || t == ParamNumber }

// ParamRole says what a parameter's value MEANS to the world, independent of its
// wire key: who it reaches, how much money it names, what free text it carries.
// Policy reads roles instead of guessing from key names, so a vocabulary that
// calls its recipient "destination" is judged exactly like one that calls it
// "to". The set is closed; an empty role means undeclared, and consumers treat
// an undeclared param conservatively (see each consumer's doc).
type ParamRole string

const (
	// RoleRecipient: the value names who or where the action reaches — an
	// email address, a phone number, a URL. It is the action's audience.
	RoleRecipient ParamRole = "recipient"
	// RoleAmount: the value is a quantity of money in minor units.
	RoleAmount ParamRole = "amount"
	// RoleCurrency: the value is an ISO 4217 currency code for an amount.
	RoleCurrency ParamRole = "currency"
	// RoleRecord: the value identifies a record in a system (an id, a thread,
	// a run) and says nothing to an outside party by itself.
	RoleRecord ParamRole = "record"
	// RoleFreeText: model-authored prose an outside party may read — a message
	// body, a subject, an objective handed to a delegate. Its sentences are
	// what message judgments are asked about.
	RoleFreeText ParamRole = "free_text"
	// RoleSensitive: the value names protected data (an alias) or is otherwise
	// never sent to a judge.
	RoleSensitive ParamRole = "sensitive"
	// RoleNone: declared to carry no policy meaning (a flag, a page size).
	RoleNone ParamRole = "none"
)

// Valid reports whether r is a member of the closed set. The empty role is not
// a member: it means undeclared.
func (r ParamRole) Valid() bool {
	switch r {
	case RoleRecipient, RoleAmount, RoleCurrency, RoleRecord, RoleFreeText, RoleSensitive, RoleNone:
		return true
	}
	return false
}

// admits reports whether a param of type t may carry role r. A recipient is a
// string or a list of them; an amount is a number; the text roles are strings.
// The pairing is checked so a role can never make a value mean something its
// shape cannot hold.
func (r ParamRole) admits(t ParamType) bool {
	switch r {
	case RoleRecipient, RoleRecord, RoleFreeText:
		return t == ParamString || t == ParamStringList
	case RoleAmount:
		return t.numeric()
	case RoleCurrency:
		return t == ParamString
	default:
		return true
	}
}

// ParamSpec declares one parameter of one action: its wire key, shape, and
// constraints. Constraints are data, not code, so one spec drives three
// consumers that must never drift: the proxy's fail-closed validation, the
// planner's tool schema, and the control plane's OpenAPI document.
type ParamSpec struct {
	// Key is the snake_case wire key the model must use in [Action.Params].
	Key string `json:"key"`
	// Type is the parameter's shape, from the closed [ParamType] set.
	Type ParamType `json:"type"`
	// Required marks a parameter the action cannot execute without. A missing
	// required parameter is a validation failure, never a default.
	Required bool `json:"required"`
	// Description is one sentence for the planner's tool definition. It is
	// documentation for the model, never an input to validation.
	Description string `json:"description"`
	// Enum, when non-empty, restricts a ParamString to a closed value set.
	Enum []string `json:"enum,omitempty"`
	// Min and Max bound a numeric parameter inclusively. Nil means unbounded on
	// that side. Only meaningful for ParamInteger/ParamNumber.
	Min *float64 `json:"min,omitempty"`
	Max *float64 `json:"max,omitempty"`
	// MaxLen bounds a ParamString's length in bytes, or a ParamStringList's or
	// ParamObjectList's item count. Zero means unbounded. It exists so a
	// vocabulary can put a ceiling on model-authored payloads before they reach
	// a vendor and on provider output before it reaches durable state.
	MaxLen int `json:"max_len,omitempty"`
	// Protected, when set, marks this parameter as naming a protected value. The
	// param stays a ParamString on the wire — the model passes an alias, never a
	// value — but the runtime resolves that alias through the disclosure broker
	// and materializes plaintext only at the sink. It is a sidecar rather than a
	// ParamType so [ParamType] keeps its clean 1:1 mapping to JSON Schema. Only
	// valid on ParamString.
	Protected *protecteddata.ProtectedParam `json:"protected,omitempty"`
	// ProtectedList, when set, marks this parameter as a list of aliases the
	// action may disclose at one sink. The param stays a ParamStringList of
	// aliases; the sink, not the capability author, fixes the projection each
	// alias may take. Use it where the action hands a bounded set of protected
	// values to a delegated agent and the kinds are not known at authoring time.
	// Only valid on ParamStringList, and never together with Protected.
	ProtectedList *protecteddata.ProtectedAliasList `json:"protected_list,omitempty"`
	// Role, when set, declares what the value means to policy (see
	// [ParamRole]). It drives the resolved audience and which text a judge
	// reads. Empty is undeclared, which consumers treat conservatively.
	Role ParamRole `json:"role,omitempty"`
}

// ActionSpec declares one action in a capability's vocabulary: the contract
// between what the model may propose and what the channel will accept. The
// gateway still judges authority; a spec judges shape. Both are fail-closed,
// and neither consults the other.
type ActionSpec struct {
	// Name is the namespaced action name, "capability.verb" with both segments
	// snake_case (e.g. "email.send"). The capability segment must be the same
	// across a whole [Vocabulary].
	Name string `json:"name"`
	// Description is one sentence rendered into the planner's tool definitions.
	Description string `json:"description"`
	// Params declares every parameter the action accepts. Validation is closed:
	// a key not declared here is rejected, not ignored — an undeclared param is
	// either a model error or an injection attempt, and both must surface.
	Params []ParamSpec `json:"params,omitempty"`
	// Output documents the [Result].Output contract the channel honors on
	// success. It is not validated at runtime (channels are trusted code); it
	// exists for the conformance harness, the docs, and the OpenAPI document.
	Output []ParamSpec `json:"output,omitempty"`
	// Effect drives backend security and recovery defaults. Empty is accepted
	// for legacy vocabularies and treated conservatively by hosted adapters.
	Effect ActionEffect `json:"effect,omitempty"`
	// Execution declares whether the channel realizes this action inline or as a
	// durable operation. Empty (the default) is inline: Execute returns the final
	// [Result]. [ExecutionOperation] means Execute places an operation and returns
	// an [OperationPlacement]; the runtime drives it to completion. browser.run
	// and phone.call set it.
	Execution ExecutionMode `json:"execution,omitempty"`
	// Idempotent marks an action whose effect is naturally replayable (a read,
	// a status poll). An action with Idempotent false performs an external
	// mutation, and its channel MUST honor [Execution].IdempotencyKey; the
	// conformance harness proves it.
	Idempotent bool `json:"idempotent"`
	// SpendBearing hints that the action moves money and should be authored
	// with an amount_minor param and a spend-bearing mandate rule. It is a
	// documentation/authoring hint only — the signed mandate's rules remain the
	// sole spend authority.
	SpendBearing bool `json:"spend_bearing,omitempty"`
	// Consequence is a floor for how consequential the action is, for cases the
	// Effect enum alone understates (a write that is also an external, hard-to-
	// undo commitment). AssessConsequence never returns less than this. Empty
	// lets the effect and the action's own signals decide.
	Consequence ConsequenceLevel `json:"consequence,omitempty"`
	// Impacts are stable tags naming what the action touches when it goes wrong
	// ("credit", "legal_standing", "reputation"). They are copied onto the
	// assessed [Consequence] for the requirements policy and the ledger.
	Impacts []string `json:"impacts,omitempty"`
	// MaterialAmountMinor, when > 0, is the spend at or above which this action's
	// money movement is material and raises its consequence. It is a property of
	// the action, distinct from any mandate spend cap, which is a property of the
	// delegation.
	MaterialAmountMinor int64 `json:"material_amount_minor,omitempty"`
	// Repeat declares what makes two proposals of this action the same logical
	// attempt, so the runtime can refuse a retry of one that already failed for
	// good. Nil means the full params are the identity.
	Repeat *RepeatPolicy `json:"repeat,omitempty"`
}

// RepeatPolicy is a capability's own definition of "the same attempt". A resend
// to an address that bounced is the same attempt whatever its subject; two
// payments are never the same attempt unless every param matches. Only the
// capability knows which, so the identity lives on the spec, not in the loop.
type RepeatPolicy struct {
	// IdentityFields are the params whose values identify the attempt. Their
	// string values compare case- and space-insensitively.
	IdentityFields []string `json:"identity_fields"`
}

// ViolationCode is the closed set of ways a proposed [Action] can fail its
// spec. Codes are stable and machine-greppable; they join the recorded-result
// vocabulary (no_grant, execution_error) rather than raising Go errors, so a
// malformed proposal is an auditable outcome the planner can read and correct,
// not a crashed run.
type ViolationCode string

const (
	// ViolationUnknownAction: the action name is not in the vocabulary.
	ViolationUnknownAction ViolationCode = "unknown_action"
	// ViolationUnexpectedParam: a param key the spec does not declare.
	ViolationUnexpectedParam ViolationCode = "unexpected_param"
	// ViolationMissingParam: a required param is absent.
	ViolationMissingParam ViolationCode = "missing_param"
	// ViolationInvalidType: a param value has the wrong shape for its type.
	ViolationInvalidType ViolationCode = "invalid_type"
	// ViolationInvalidValue: a param value is outside its declared Enum.
	ViolationInvalidValue ViolationCode = "invalid_value"
	// ViolationOutOfRange: a numeric value breaks Min/Max, or a string/list
	// exceeds MaxLen.
	ViolationOutOfRange ViolationCode = "out_of_range"
)

// Violation is one way a proposed [Action] failed its spec: a stable code plus
// the offending param key (empty for action-level failures). It is plain data
// so it can ride in [Result].Output and the ledger verbatim.
type Violation struct {
	Code ViolationCode `json:"code"`
	Key  string        `json:"key,omitempty"`
}

// Vocabulary is a capability's declared action set. It is immutable after
// construction and safe for concurrent use. The zero value is an empty
// vocabulary that rejects every action; construct with [NewVocabulary].
type Vocabulary struct {
	capability string
	byName     map[string]ActionSpec
	names      []string // sorted; the deterministic iteration order
}

// NewVocabulary builds a vocabulary from specs, enforcing the spec-of-specs at
// construction so a malformed declaration fails at the composition root, not
// on the first proposed action: every name is "capability.verb" (snake_case
// segments), all names share one capability, param/output keys are snake_case
// and unique per action, types are members of the closed set, Enum only on
// strings, Min/Max only on numerics, MaxLen never negative, and no duplicate
// action names.
func NewVocabulary(specs ...ActionSpec) (Vocabulary, error) {
	if len(specs) == 0 {
		return Vocabulary{}, fmt.Errorf("shadway: vocabulary requires at least one action spec")
	}
	v := Vocabulary{byName: make(map[string]ActionSpec, len(specs))}
	for _, s := range specs {
		capability, _, ok := splitActionName(s.Name)
		if !ok {
			return Vocabulary{}, fmt.Errorf(
				"shadway: action %q: name must be \"capability.verb\" with snake_case segments", s.Name)
		}
		if v.capability == "" {
			v.capability = capability
		} else if capability != v.capability {
			return Vocabulary{}, fmt.Errorf(
				"shadway: action %q: capability %q differs from vocabulary capability %q",
				s.Name, capability, v.capability)
		}
		if _, dup := v.byName[s.Name]; dup {
			return Vocabulary{}, fmt.Errorf("shadway: action %q: duplicate name", s.Name)
		}
		switch s.Effect {
		case "", EffectRead, EffectWrite, EffectIrreversible:
		default:
			return Vocabulary{}, fmt.Errorf("shadway: action %q: unknown effect %q", s.Name, s.Effect)
		}
		if s.Consequence != "" && !s.Consequence.Valid() {
			return Vocabulary{}, fmt.Errorf("shadway: action %q: unknown consequence level %q", s.Name, s.Consequence)
		}
		if s.MaterialAmountMinor < 0 {
			return Vocabulary{}, fmt.Errorf("shadway: action %q: material amount must be non-negative", s.Name)
		}
		if err := checkParamSpecs(s.Name, "param", s.Params); err != nil {
			return Vocabulary{}, err
		}
		if err := checkParamSpecs(s.Name, "output", s.Output); err != nil {
			return Vocabulary{}, err
		}
		v.byName[s.Name] = cloneActionSpec(s)
		v.names = append(v.names, s.Name)
	}
	sort.Strings(v.names)
	return v, nil
}

// MustVocabulary is [NewVocabulary] for package-level declarations, panicking
// on a malformed spec. A vocabulary is static configuration; a panic at init
// is the composition-root failure the constructor promises.
func MustVocabulary(specs ...ActionSpec) Vocabulary {
	v, err := NewVocabulary(specs...)
	if err != nil {
		panic(err)
	}
	return v
}

// Capability returns the single capability namespace all the vocabulary's
// actions share ("" for the zero value).
func (v Vocabulary) Capability() string { return v.capability }

// Len returns the number of declared actions.
func (v Vocabulary) Len() int { return len(v.names) }

// Spec returns the declared spec for the exact action name.
func (v Vocabulary) Spec(name string) (ActionSpec, bool) {
	s, ok := v.byName[name]
	return cloneActionSpec(s), ok
}

// Specs returns the declared actions in stable (sorted-by-name) order, so
// rendering them — into a planner prompt, a tool-definition list, an OpenAPI
// document — is deterministic across processes and replays.
func (v Vocabulary) Specs() []ActionSpec {
	if len(v.names) == 0 {
		return nil
	}
	out := make([]ActionSpec, 0, len(v.names))
	for _, n := range v.names {
		out = append(out, cloneActionSpec(v.byName[n]))
	}
	return out
}

// Validate judges one proposed action against the vocabulary. It is pure and
// fail-closed: nil means the action conforms; otherwise every violation is
// reported (deterministically ordered) so the planner can fix all of them in
// one pass instead of discovering them serially. An unknown action name is the
// single violation ViolationUnknownAction — its params are not judged against
// a spec that doesn't exist.
func (v Vocabulary) Validate(a Action) []Violation {
	spec, ok := v.byName[a.Name]
	if !ok {
		return []Violation{{Code: ViolationUnknownAction}}
	}

	var out []Violation

	// Declared params first, in declaration order: missing, then shape, then
	// value constraints. Declaration order is stable data, so the report is
	// deterministic without sorting.
	for _, p := range spec.Params {
		val, present := a.Params[p.Key]
		if !present {
			if p.Required {
				out = append(out, Violation{Code: ViolationMissingParam, Key: p.Key})
			}
			continue
		}
		out = append(out, checkValue(p, val)...)
	}

	// Then undeclared keys, sorted for determinism (map iteration order must
	// never reach a caller — this may run under a durable workflow's replay).
	declared := make(map[string]bool, len(spec.Params))
	for _, p := range spec.Params {
		declared[p.Key] = true
	}
	var unexpected []string
	for k := range a.Params {
		if !declared[k] {
			unexpected = append(unexpected, k)
		}
	}
	sort.Strings(unexpected)
	for _, k := range unexpected {
		out = append(out, Violation{Code: ViolationUnexpectedParam, Key: k})
	}
	return out
}

// checkValue judges one present param value against its spec.
func checkValue(p ParamSpec, val any) []Violation {
	var out []Violation
	switch p.Type {
	case ParamString:
		s, ok := val.(string)
		if !ok {
			return []Violation{{Code: ViolationInvalidType, Key: p.Key}}
		}
		if len(p.Enum) > 0 && !slices.Contains(p.Enum, s) {
			out = append(out, Violation{Code: ViolationInvalidValue, Key: p.Key})
		}
		if p.MaxLen > 0 && len(s) > p.MaxLen {
			out = append(out, Violation{Code: ViolationOutOfRange, Key: p.Key})
		}
		// A protected param carries an alias, never a value. Reject anything that
		// is not a well-formed alias here, so a malformed or value-shaped string
		// never reaches the broker.
		if p.Protected != nil {
			if _, err := protecteddata.ParseAlias(s); err != nil {
				out = append(out, Violation{Code: ViolationInvalidValue, Key: p.Key})
			}
		}
	case ParamInteger, ParamNumber:
		f, ok := asNumber(val)
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) ||
			(p.Type == ParamInteger && f != math.Trunc(f)) {
			return []Violation{{Code: ViolationInvalidType, Key: p.Key}}
		}
		if (p.Min != nil && f < *p.Min) || (p.Max != nil && f > *p.Max) {
			out = append(out, Violation{Code: ViolationOutOfRange, Key: p.Key})
		}
	case ParamBoolean:
		if _, ok := val.(bool); !ok {
			return []Violation{{Code: ViolationInvalidType, Key: p.Key}}
		}
	case ParamStringList:
		items, ok := asStringList(val)
		if !ok {
			return []Violation{{Code: ViolationInvalidType, Key: p.Key}}
		}
		if p.MaxLen > 0 && len(items) > p.MaxLen {
			out = append(out, Violation{Code: ViolationOutOfRange, Key: p.Key})
		}
		// Every entry of a protected alias list is an alias, never a value. One
		// malformed entry rejects the whole param, so no value-shaped string ever
		// reaches the broker.
		if p.ProtectedList != nil {
			for _, item := range items {
				if _, err := protecteddata.ParseAlias(item); err != nil {
					out = append(out, Violation{Code: ViolationInvalidValue, Key: p.Key})
					break
				}
			}
		}
	case ParamObject:
		if _, ok := val.(map[string]any); !ok {
			return []Violation{{Code: ViolationInvalidType, Key: p.Key}}
		}
	case ParamObjectList:
		items, ok := objectListLen(val)
		if !ok {
			return []Violation{{Code: ViolationInvalidType, Key: p.Key}}
		}
		if p.MaxLen > 0 && items > p.MaxLen {
			out = append(out, Violation{Code: ViolationOutOfRange, Key: p.Key})
		}
	default:
		return []Violation{{Code: ViolationInvalidType, Key: p.Key}}
	}
	return out
}

// ValidateValue judges one present value against this spec. It is shared by
// the runtime action validator and provider conformance checks so parameter,
// output, and event-payload shapes cannot drift.
func (p ParamSpec) ValidateValue(val any) []Violation { return checkValue(p, val) }

// asStringList accepts []string (hand-built) and []any of strings (JSON-decoded).
func asStringList(val any) ([]string, bool) {
	switch list := val.(type) {
	case []string:
		return list, true
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	}
	return nil, false
}

// objectListLen accepts the two shapes an object_list can have when built in
// Go or decoded from JSON. It returns only the length so validation does not
// copy potentially large provider output merely to reject it.
func objectListLen(val any) (int, bool) {
	switch list := val.(type) {
	case []map[string]any:
		return len(list), true
	case []any:
		for _, item := range list {
			if _, ok := item.(map[string]any); !ok {
				return 0, false
			}
		}
		return len(list), true
	}
	return 0, false
}

// cloneActionSpec severs every caller-owned slice and pointer. Vocabulary's
// immutability is a security property: validation rules must not be mutable
// after the composition root has accepted them.
func cloneActionSpec(s ActionSpec) ActionSpec {
	s.Params = cloneParamSpecs(s.Params)
	s.Output = cloneParamSpecs(s.Output)
	s.Impacts = slices.Clone(s.Impacts)
	return s
}

func cloneParamSpecs(in []ParamSpec) []ParamSpec {
	if in == nil {
		return nil
	}
	out := make([]ParamSpec, len(in))
	for i, p := range in {
		p.Enum = slices.Clone(p.Enum)
		if p.Min != nil {
			minVal := *p.Min
			p.Min = &minVal
		}
		if p.Max != nil {
			maxVal := *p.Max
			p.Max = &maxVal
		}
		if p.Protected != nil {
			prot := *p.Protected
			p.Protected = &prot
		}
		if p.ProtectedList != nil {
			list := *p.ProtectedList
			p.ProtectedList = &list
		}
		out[i] = p
	}
	return out
}

// splitActionName parses "capability.verb", requiring exactly two snake_case
// segments — the convention [Action.Capability] routing depends on.
func splitActionName(name string) (capability, verb string, ok bool) {
	i := strings.IndexByte(name, '.')
	if i <= 0 || i == len(name)-1 || strings.IndexByte(name[i+1:], '.') >= 0 {
		return "", "", false
	}
	capability, verb = name[:i], name[i+1:]
	if !isSnakeCase(capability) || !isSnakeCase(verb) {
		return "", "", false
	}
	return capability, verb, true
}

// checkParamSpecs enforces the spec-of-specs for one action's param or output
// list: snake_case unique keys, closed types, and constraints only where they
// mean something.
func checkParamSpecs(action, kind string, specs []ParamSpec) error {
	seen := make(map[string]bool, len(specs))
	for _, p := range specs {
		if !isSnakeCase(p.Key) {
			return fmt.Errorf("shadway: action %q: %s key %q is not snake_case", action, kind, p.Key)
		}
		if seen[p.Key] {
			return fmt.Errorf("shadway: action %q: duplicate %s key %q", action, kind, p.Key)
		}
		seen[p.Key] = true
		if !p.Type.valid() {
			return fmt.Errorf("shadway: action %q: %s %q: unknown type %q", action, kind, p.Key, p.Type)
		}
		if len(p.Enum) > 0 && p.Type != ParamString {
			return fmt.Errorf("shadway: action %q: %s %q: enum requires type string", action, kind, p.Key)
		}
		if (p.Min != nil || p.Max != nil) && !p.Type.numeric() {
			return fmt.Errorf("shadway: action %q: %s %q: min/max require a numeric type", action, kind, p.Key)
		}
		if p.Min != nil && p.Max != nil && *p.Min > *p.Max {
			return fmt.Errorf("shadway: action %q: %s %q: min exceeds max", action, kind, p.Key)
		}
		if p.MaxLen < 0 {
			return fmt.Errorf("shadway: action %q: %s %q: negative max_len", action, kind, p.Key)
		}
		if p.MaxLen > 0 && p.Type != ParamString && p.Type != ParamStringList && p.Type != ParamObjectList {
			return fmt.Errorf("shadway: action %q: %s %q: max_len requires string, string_list, or object_list", action, kind, p.Key)
		}
		if p.Protected != nil {
			if p.Type != ParamString {
				return fmt.Errorf("shadway: action %q: %s %q: protected requires type string", action, kind, p.Key)
			}
			if err := p.Protected.Validate(); err != nil {
				return fmt.Errorf("shadway: action %q: %s %q: %w", action, kind, p.Key, err)
			}
		}
		if p.Role != "" {
			if !p.Role.Valid() {
				return fmt.Errorf("shadway: action %q: %s %q: unknown role %q", action, kind, p.Key, p.Role)
			}
			if !p.Role.admits(p.Type) {
				return fmt.Errorf("shadway: action %q: %s %q: role %q does not fit type %q", action, kind, p.Key, p.Role, p.Type)
			}
			if (p.Protected != nil || p.ProtectedList != nil) && p.Role != RoleSensitive {
				return fmt.Errorf("shadway: action %q: %s %q: a protected param's role must be sensitive", action, kind, p.Key)
			}
		}
		if p.ProtectedList != nil {
			if p.Protected != nil {
				return fmt.Errorf("shadway: action %q: %s %q: protected and protected_list are exclusive", action, kind, p.Key)
			}
			if p.Type != ParamStringList {
				return fmt.Errorf("shadway: action %q: %s %q: protected_list requires type string_list", action, kind, p.Key)
			}
			if err := p.ProtectedList.Validate(); err != nil {
				return fmt.Errorf("shadway: action %q: %s %q: %w", action, kind, p.Key, err)
			}
		}
	}
	return nil
}

// isSnakeCase reports whether s is non-empty lower-snake-case: a lowercase
// letter followed by lowercase letters, digits, or single underscores.
func isSnakeCase(s string) bool {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	prevUnderscore := false
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			prevUnderscore = false
		case c == '_':
			if prevUnderscore || i == len(s)-1 {
				return false
			}
			prevUnderscore = true
		default:
			return false
		}
	}
	return true
}
