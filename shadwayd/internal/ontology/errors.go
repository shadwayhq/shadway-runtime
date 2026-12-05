package ontology

// Error is a compile or transition failure classified for the HTTP boundary. The
// compiler is pure and must not know the wire error catalog, so it reports a small
// closed set of domain codes and the offending request field; the service maps
// each to its status and envelope.
type Error struct {
	// Code is the domain classification the service switches on.
	Code Code
	// Param is the JSON path into the request body that is at fault, set for
	// CodeInvalidParameter (e.g. "authority.spend.approval_threshold"). Empty
	// otherwise.
	Param string
	// Msg is a human-readable explanation, safe to surface to the caller.
	Msg string
}

func (e *Error) Error() string {
	if e.Param != "" {
		return string(e.Code) + " at " + e.Param + ": " + e.Msg
	}
	return string(e.Code) + ": " + e.Msg
}

// Code is the closed set of ways compilation or a lifecycle transition can fail.
type Code string

const (
	// CodeInvalidRequest is malformed authority with no single field to blame
	// (e.g. a mandate that grants no capability). The service answers 400.
	CodeInvalidRequest Code = "invalid_request"
	// CodeInvalidParameter is one bad field, named in [Error.Param]. The service
	// answers 400 with that param.
	CodeInvalidParameter Code = "invalid_parameter"
	// CodeInvalidState is a lifecycle command illegal from the mandate's current
	// status. The service answers 409.
	CodeInvalidState Code = "invalid_state"
	// CodeInternal is an inconsistency that can only come from the service
	// mis-assembling the compiler's input, never from caller data. The service
	// answers 500 — blaming the caller would be a lie.
	CodeInternal Code = "internal"
)

// paramErr builds an invalid-parameter error for the named request field.
func paramErr(param, msg string) *Error {
	return &Error{Code: CodeInvalidParameter, Param: param, Msg: msg}
}
