// Package secretjson escapes broker-owned bytes straight into a request body
// without first converting them to a Go string, so a protected value never
// becomes an immutable, un-clearable string in the runtime's memory.
package secretjson

import (
	"bytes"
	"fmt"
)

// WriteString writes raw to b as a JSON string literal.
func WriteString(b *bytes.Buffer, raw []byte) {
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
