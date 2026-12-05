package phonebind

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/phone"
)

// toolManifest is the single definition of what a live call may invoke. It holds
// the platform's offerable action universe (every activated managed action) and
// narrows it to one call's granted namespaces minus that mandate's prohibitions.
// The same narrowed list is stamped as the runner's pre-authorization ceiling
// (bounds["tools"]) and rendered into the voice agent's prompt as the
// {{shadway_tool_manifest}} dynamic variable, so the enforced ceiling and the
// advertised offer can never drift apart.
//
// It is an advisory ceiling, not the authority: every invocation still runs the
// full compile → grant → gateway pipeline against the real action name, so a stale
// or coarse manifest never grants anything the pipeline would refuse.
type toolManifest struct {
	specs map[string]shadway.ActionSpec
	names []string // sorted offerable names, for deterministic iteration
}

// selfPlacementActions are the actions a live phone call is never offered. Placing
// another phone.call from inside a call is the recursion the child-placement guard
// refuses (invocation_service.childPlacementRefusal), so it is not advertised as a
// tool either — the manifest mirrors the guard rather than tempting a retry.
var selfPlacementActions = map[string]bool{phone.ActionCall: true}

// newToolManifest builds the manifest over the activated action specs the app
// gathered from every configured managed provider. The recursion-excluded actions
// are dropped here, so the offerable universe never contains them whatever a call's
// grant is.
func newToolManifest(offered []shadway.ActionSpec) *toolManifest {
	t := &toolManifest{specs: make(map[string]shadway.ActionSpec, len(offered))}
	for _, spec := range offered {
		if selfPlacementActions[spec.Name] {
			continue
		}
		if _, dup := t.specs[spec.Name]; dup {
			continue
		}
		t.specs[spec.Name] = spec
		t.names = append(t.names, spec.Name)
	}
	sort.Strings(t.names)
	return t
}

// offer returns the sorted action names a call scoped to these namespaces, minus
// these prohibitions, may invoke. An action is offered only when its capability
// namespace is among the granted ones and its name is not prohibited.
//
// Empty namespaces mean the placement carried no delegation to scope against (a
// legacy or test path). The manifest then declines to speak: it returns nil so the
// claim omits the tools key entirely and the runner falls through to the full
// pipeline, rather than stamping an empty ceiling that would deny every invocation.
func (t *toolManifest) offer(namespaces, prohibitions []string) []string {
	if t == nil || len(namespaces) == 0 {
		return nil
	}
	granted := sliceToSet(namespaces)
	denied := sliceToSet(prohibitions)
	out := make([]string, 0, len(t.names))
	for _, name := range t.names {
		if denied[name] {
			continue
		}
		if !granted[shadway.Action{Name: name}.Capability()] {
			continue
		}
		out = append(out, name)
	}
	return out
}

// filter narrows an already-offered name set by a possibly-tightened prohibition
// list, for a mid-call authority amendment. Granted namespaces cannot widen mid-call
// under the attenuation model, so re-filtering the claim-time set by the new
// prohibitions is the whole update — no namespace scope is needed again.
func (t *toolManifest) filter(names, prohibitions []string) []string {
	if len(names) == 0 {
		return nil
	}
	denied := sliceToSet(prohibitions)
	out := make([]string, 0, len(names))
	for _, name := range names {
		if denied[name] {
			continue
		}
		out = append(out, name)
	}
	return out
}

// render compiles the offered names into the compact per-action schema the voice
// agent reads to call each tool correctly: one "name(required, optional?)" line per
// action, optional params marked with a trailing "?". An empty set renders to the
// empty string, which the callers treat as "advertise nothing".
func (t *toolManifest) render(names []string) string {
	if t == nil || len(names) == 0 {
		return ""
	}
	lines := make([]string, 0, len(names))
	for _, name := range names {
		spec, ok := t.specs[name]
		if !ok {
			continue
		}
		lines = append(lines, renderSpec(spec))
	}
	return strings.Join(lines, "\n")
}

// renderSpec renders one action as "name(p1, p2?)", required params bare and
// optional ones suffixed with "?", in the spec's declared order.
func renderSpec(spec shadway.ActionSpec) string {
	var b strings.Builder
	b.WriteString(spec.Name)
	b.WriteByte('(')
	for i, p := range spec.Params {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(p.Key)
		if !p.Required {
			b.WriteByte('?')
		}
	}
	b.WriteByte(')')
	return b.String()
}

// claimBounds is the bounds envelope stamped on a phone operation at claim: the
// commit authority the mid-call commitment gate reads, plus the tool ceiling the
// invocation runner enforces. A nil tools list (undeterminable scope) omits the key
// so the runner falls through; a non-nil list — empty included — stamps the ceiling,
// and an explicit empty list offers nothing.
func claimBounds(tools []string) []byte {
	m := map[string]any{"commit": map[string]any{"may_commit": true}}
	if tools != nil {
		m["tools"] = tools
	}
	b, _ := json.Marshal(m)
	return b
}

// boundsTools reads the claim-time tool ceiling back out of an operation's bounds.
// It returns nil when no ceiling was stamped, so a mid-call refresh over a call that
// advertised no manifest advertises none again.
func boundsTools(bounds []byte) []string {
	if len(bounds) == 0 {
		return nil
	}
	var env struct {
		Tools []string `json:"tools"`
	}
	if err := json.Unmarshal(bounds, &env); err != nil {
		return nil
	}
	return env.Tools
}

func sliceToSet(values []string) map[string]bool {
	set := make(map[string]bool, len(values))
	for _, v := range values {
		set[v] = true
	}
	return set
}
