package protecteddata

import "errors"

// errMarshalPlaintext is returned by [Plaintext.MarshalJSON]. It turns any
// accidental attempt to serialize a protected value (into a ledger row, a state
// blob, a compiled context, or a log line built with %+v and json) from a silent
// leak into a loud, testable failure.
var errMarshalPlaintext = errors.New("protecteddata: refusing to marshal Plaintext")

// Plaintext holds a materialized protected value for the short moment between
// the broker decrypting it and the sink consuming it. It guarantees
// non-persistence and a short lifetime, not memory zeroization. Go may copy the
// bytes during conversions, so [Plaintext.Clear] is hygiene, not proof.
//
// The type is built to be impossible to serialize or print by accident.
// MarshalJSON always errors. String and GoString return a redaction. Consumers
// must take the raw bytes through [Plaintext.Bytes] and pass them on as []byte
// only. Never route them through fmt, a string conversion, JSON, or a logger.
type Plaintext struct {
	// b is unexported so no other package can build a Plaintext with a struct
	// literal. The broker creates them through NewPlaintext.
	b []byte
}

// NewPlaintext wraps freshly decrypted bytes. It takes ownership of b: the
// caller must not retain or mutate the slice after the call.
func NewPlaintext(b []byte) Plaintext { return Plaintext{b: b} }

// Bytes returns the raw value for a sink to consume. It is the only accessor
// that yields the real bytes. Keep its callers to the small set of sink
// adapters, and never route the result through fmt, string(), or a log.
func (p Plaintext) Bytes() []byte { return p.b }

// Len reports the value's length without exposing it. Safe for a masked display
// or an audit field.
func (p Plaintext) Len() int { return len(p.b) }

// Clear zeroes the underlying bytes. It is best-effort hygiene to cut how long
// the plaintext stays in memory. Call it in a defer once the sink has copied
// what it needs.
func (p Plaintext) Clear() {
	for i := range p.b {
		p.b[i] = 0
	}
}

// MarshalJSON always fails, by design. A Plaintext must never reach a durable or
// model-visible surface. A marshal attempt means a bug in a sink boundary, and
// failing the enclosing operation is the correct, testable outcome.
func (p Plaintext) MarshalJSON() ([]byte, error) { return nil, errMarshalPlaintext }

// String renders a redaction so a Plaintext dropped into a log line or an error
// leaks nothing.
func (p Plaintext) String() string { return "[protected]" }

// GoString renders a redaction for %#v.
func (p Plaintext) GoString() string { return "protecteddata.Plaintext{[protected]}" }
