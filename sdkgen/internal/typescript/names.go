package typescript

import "strings"

// The contract authors wire names in snake_case and schema names in PascalCase.
// The SDK presents camelCase properties and PascalCase types, so these helpers are
// the single place that crosses that boundary. Keeping the mapping here (rather
// than sprinkled through the renderers) means the codec and model layers agree on
// exactly one spelling for every name.

// pascal converts a wire or snake name to PascalCase. Schema names already arrive
// PascalCase, so this is a no-op for them and a real conversion for anything
// snake_cased.
func pascal(name string) string {
	parts := splitWords(name)
	for i, p := range parts {
		parts[i] = capitalize(p)
	}
	return strings.Join(parts, "")
}

// camel converts a wire name to camelCase for a public property.
func camel(name string) string {
	p := pascal(name)
	if p == "" {
		return p
	}
	return strings.ToLower(p[:1]) + p[1:]
}

// propName renders an object property. camelCase identifiers are emitted bare; a
// name that is not a safe identifier is quoted so the emitted TS stays valid.
func propName(wire string) string {
	name := camel(wire)
	if isSafeIdent(name) {
		return name
	}
	return quote(wire)
}

// quote renders a TypeScript string literal, escaping the characters that would
// break out of the quotes.
func quote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\t", `\t`)
	return `"` + r.Replace(s) + `"`
}

// splitWords breaks a name on the separators the contract uses (underscores,
// hyphens, and existing case boundaries) so recomposition is consistent whatever
// the input casing.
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
		case r == '_' || r == '-' || r == ' ':
			flush()
		case isUpper(r) && i > 0 && !isUpper(runes[i-1]):
			// camelCase boundary: "nextCursor" -> next, Cursor.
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

// isSafeIdent reports whether name can be emitted as a bare object key: a
// camelCase-style identifier of letters and digits starting with a letter.
func isSafeIdent(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		alpha := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_' || r == '$'
		digit := r >= '0' && r <= '9'
		if i == 0 && !alpha {
			return false
		}
		if i > 0 && !alpha && !digit {
			return false
		}
	}
	return true
}
