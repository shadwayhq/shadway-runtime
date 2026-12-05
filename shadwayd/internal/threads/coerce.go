package threads

import (
	"bytes"
	"encoding/json"
	"strings"
)

// Models sometimes answer a list field with a single string ("steps": "Email
// them") despite the tool schema. The intent is unambiguous, and failing the
// whole turn over it costs the person their reply, so those fields are lifted
// into lists before strict decoding. Everything else still decodes strictly.

// listFields are the fields, per object of a respond call, whose schema is an
// array of strings. "changes" applies to each change in the list.
var listFields = map[string][]string{
	"job":     {"steps", "capabilities", "apps", "connect", "effects", "unavailable", "guidance"},
	"changes": {"guidance"},
}

// commaLists are fields whose items never contain a comma, so a
// comma-separated string is a list too.
var commaLists = map[string]bool{"capabilities": true, "apps": true, "connect": true, "effects": true, "unavailable": true}

// coerceTurnLists rewrites string-valued list fields in a respond call and
// returns the rewritten call and the names of the fields it changed. Input that
// is not a well-formed call is returned unchanged for the strict decoder to
// reject.
func coerceTurnLists(raw []byte) ([]byte, []string) {
	var call map[string]json.RawMessage
	if json.Unmarshal(raw, &call) != nil {
		return raw, nil
	}
	var changed []string
	if fixed, names := coerceObject(call["job"], listFields["job"]); names != nil {
		call["job"] = fixed
		changed = append(changed, prefixed("job", names)...)
	}
	var changes []json.RawMessage
	if json.Unmarshal(call["changes"], &changes) == nil && len(changes) > 0 {
		dirty := false
		for i, c := range changes {
			if fixed, names := coerceObject(c, listFields["changes"]); names != nil {
				changes[i] = fixed
				changed = append(changed, prefixed("changes", names)...)
				dirty = true
			}
		}
		if dirty {
			encoded, err := json.Marshal(changes)
			if err != nil {
				return raw, nil
			}
			call["changes"] = encoded
		}
	}
	if len(changed) == 0 {
		return raw, nil
	}
	out, err := json.Marshal(call)
	if err != nil {
		return raw, nil
	}
	return out, changed
}

// coerceObject lifts string-valued fields of one object into lists and
// returns the object and the fields it changed, or nil names when none.
func coerceObject(raw json.RawMessage, fields []string) (json.RawMessage, []string) {
	var values map[string]json.RawMessage
	if json.Unmarshal(raw, &values) != nil || values == nil {
		return raw, nil
	}
	var changed []string
	for _, name := range fields {
		value, ok := values[name]
		if !ok || !bytes.HasPrefix(bytes.TrimSpace(value), []byte(`"`)) {
			continue
		}
		var text string
		if json.Unmarshal(value, &text) != nil {
			continue
		}
		items := splitListString(name, text)
		if items == nil {
			items = []string{}
		}
		encoded, err := json.Marshal(items)
		if err != nil {
			continue
		}
		values[name] = encoded
		changed = append(changed, name)
	}
	if changed == nil {
		return raw, nil
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return raw, nil
	}
	return encoded, changed
}

func prefixed(object string, names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = object + "." + n
	}
	return out
}

// splitListString reads a string the model meant as a list: one item per line,
// with list markers removed. A blank string yields nil.
func splitListString(field, text string) []string {
	separators := "\n"
	if commaLists[field] {
		separators = "\n,"
	}
	var items []string
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune(separators, r) }) {
		item := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(part), "-*•"))
		if item != "" {
			items = append(items, item)
		}
	}
	return items
}
