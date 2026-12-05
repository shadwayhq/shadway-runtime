package connectors

import (
	"strings"
)

// GuessRole proposes an input role for a column the connector discovered in
// a connected account (a sheet's header, a table's column). It is a
// starting point the builder shows and a person can change; the classifier
// reads the role the person accepted.
func GuessRole(name string) string {
	n := strings.ToLower(name)
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(n, w) {
				return true
			}
		}
		return false
	}
	switch {
	case has("currency", "ccy"):
		return RoleCurrency
	case has("amount", "total", "price", "cost", "balance", "payment", "invoice value", "subtotal", "tax", "fee"):
		return RoleAmount
	case has("email", "e-mail", "recipient", "phone", "mobile"):
		return RoleRecipient
	case has("ssn", "social security", "tax id", "tin", "password", "account number", "routing", "iban", "dob", "date of birth"):
		return RoleSensitive
	case has("note", "comment", "description", "message", "body", "summary"):
		return RoleFreeText
	}
	return RoleRecord
}
