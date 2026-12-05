package recipebind

import (
	"strconv"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
)

// loopFrame is one level of For-each nesting: the loop's step id and the item
// and index of the iteration in progress.
type loopFrame struct {
	parent *loopFrame
	node   string
	item   any
	index  int
	count  int
}

// scope renders the frame chain as the journal's scope label ("each[3]").
func (f *loopFrame) scope() string {
	if f == nil {
		return ""
	}
	var parts []string
	for fr := f; fr != nil; fr = fr.parent {
		parts = append(parts, fr.node+"["+strconv.Itoa(fr.index)+"]")
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, "/")
}

// valueScope is the runtime environment formulas read: each step's latest
// output, and the item and index of every loop in progress.
type valueScope struct {
	outputs map[string]map[string]any
	frame   *loopFrame
}

var _ recipe.ValueEnv = (*valueScope)(nil)

func newValueScope() *valueScope {
	return &valueScope{outputs: map[string]map[string]any{}}
}

// with returns a view of the scope inside frame.
func (v *valueScope) with(frame *loopFrame) *valueScope {
	return &valueScope{outputs: v.outputs, frame: frame}
}

func (v *valueScope) set(node string, out map[string]any) {
	v.outputs[node] = out
}

// LookupValue resolves "step.field" and "loop.item.field". A path through a
// value that is not a record, or to a step that never ran, is empty.
func (v *valueScope) LookupValue(path []string) any {
	if len(path) == 0 {
		return nil
	}
	for fr := v.frame; fr != nil; fr = fr.parent {
		if fr.node != path[0] || len(path) < 2 {
			continue
		}
		switch path[1] {
		case "item":
			return dig(fr.item, path[2:])
		case "index":
			if len(path) == 2 {
				return float64(fr.index)
			}
			return nil
		case "count":
			if len(path) == 2 {
				return float64(fr.count)
			}
			return nil
		}
	}
	out, ok := v.outputs[path[0]]
	if !ok {
		return nil
	}
	if len(path) == 1 {
		return out
	}
	return dig(out[path[1]], path[2:])
}

// dig walks record fields.
func dig(v any, rest []string) any {
	for _, key := range rest {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[key]
	}
	return v
}
