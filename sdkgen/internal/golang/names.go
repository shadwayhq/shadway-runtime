package golang

import "strings"

// The contract authors wire names in snake_case and schema names in PascalCase.
// The Go SDK presents exported identifiers, so these helpers cross that boundary.
// Type names are kept verbatim from the contract (they already arrive PascalCase,
// e.g. Mandate, ApiKey, MandateID), which keeps a $ref and its declaration spelled
// the same. Field names are derived fresh from snake_case wire names, so those go
// through Go's initialism rules (ID, URL, API) to read idiomatically in hand-written
// call sites.

// initialisms are the all-caps words Go style expects. The set is the subset of the
// common Go lint list that actually occurs in the Shadway contract's field names.
var initialisms = map[string]bool{
	"ID":   true,
	"URL":  true,
	"URI":  true,
	"API":  true,
	"HTTP": true,
	"JSON": true,
	"SHA":  true,
	"TTL":  true,
	"PII":  true,
	"SDK":  true,
	"SSE":  true,
	"TLS":  true,
	"DNS":  true,
	"UUID": true,
}

// exportedName renders a wire snake_case name as an exported Go identifier, applying
// the initialism rules so created_at -> CreatedAt and mandate_id -> MandateID.
func exportedName(wire string) string {
	parts := splitWords(wire)
	for i, p := range parts {
		if up := strings.ToUpper(p); initialisms[up] {
			parts[i] = up
			continue
		}
		parts[i] = capitalize(p)
	}
	return strings.Join(parts, "")
}

// enumConstName builds the exported constant for one enum value, e.g. MandateStatus
// + waiting_external -> MandateStatusWaitingExternal. Dots (event type tags like
// mandate.created) and other separators are treated as word breaks. The empty-string
// value (a "not yet classified" sentinel some enums allow) has no word to append, so
// it becomes <Type>Empty rather than colliding with the type name itself.
func enumConstName(typeName, value string) string {
	suffix := exportedName(value)
	if suffix == "" {
		suffix = "Empty"
	}
	return typeName + suffix
}

// splitWords breaks a name on the separators the contract uses (underscores,
// hyphens, dots, spaces) and on existing camelCase boundaries, so recomposition is
// consistent whatever the input casing.
func splitWords(name string) []string {
	var words []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			words = append(words, cur.String())
			cur.Reset()
		}
	}
	runes := []rune(name)
	for i, r := range runes {
		switch {
		case r == '_' || r == '-' || r == ' ' || r == '.':
			flush()
		case isUpper(r) && i > 0 && !isUpper(runes[i-1]):
			flush()
			cur.WriteRune(r)
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return words
}

func capitalize(w string) string {
	if w == "" {
		return w
	}
	return strings.ToUpper(w[:1]) + strings.ToLower(w[1:])
}

func isUpper(r rune) bool { return r >= 'A' && r <= 'Z' }

// goString renders a Go double-quoted string literal.
func goString(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`)
	return `"` + r.Replace(s) + `"`
}
