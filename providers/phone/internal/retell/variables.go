package retell

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
)

// CallVariables is the compiled call context handed to the voice agent as
// Retell dynamic variables. Text holds the model-authored and mandate-derived
// strings. Protected holds broker-materialized projections, kept as bytes for
// the whole trip so a protected value never becomes a Go string, an interface
// value, or a log line on its way to the wire.
//
// Both maps share one JSON object, so a protected key that collided with a text
// key would silently overwrite it. The channel namespaces protected keys to make
// that impossible; this type still writes text first so the intent is explicit.
type CallVariables struct {
	Text      map[string]string
	Protected map[string][]byte
}

// MarshalJSON writes one flat object of string values. Protected bytes are
// escaped straight into the buffer rather than converted to a Go string. Keys
// are sorted so an encoded body is byte-stable, which is what makes a wire-level
// test meaningful.
func (v CallVariables) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	first := true
	for _, key := range sortedKeys(v.Text) {
		writeVariable(&b, &first, key, []byte(v.Text[key]))
	}
	for _, key := range sortedKeys(v.Protected) {
		writeVariable(&b, &first, key, v.Protected[key])
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

func sortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func writeVariable(b *bytes.Buffer, first *bool, key string, value []byte) {
	if !*first {
		b.WriteByte(',')
	}
	*first = false
	writeJSONString(b, []byte(key))
	b.WriteByte(':')
	writeJSONString(b, value)
}

// writeJSONString escapes raw bytes as a JSON string directly into b. It is the
// one encoder protected bytes pass through, so it must not build an intermediate
// string.
func writeJSONString(b *bytes.Buffer, raw []byte) {
	b.WriteByte('"')
	for _, c := range raw {
		switch c {
		case '\\', '"':
			b.WriteByte('\\')
			b.WriteByte(c)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if c < 0x20 {
				fmt.Fprintf(b, `\u%04x`, c)
			} else {
				b.WriteByte(c)
			}
		}
	}
	b.WriteByte('"')
}

// UnmarshalJSON reads a flat object of string values into Text. Nothing on the
// wire says which values were protected, and a decoded body is never a sink, so
// everything lands in Text. It exists so a round trip through a test backend or
// a future read endpoint decodes without error.
func (v *CallVariables) UnmarshalJSON(raw []byte) error {
	var text map[string]string
	if err := json.Unmarshal(raw, &text); err != nil {
		return err
	}
	v.Text = text
	v.Protected = nil
	return nil
}
