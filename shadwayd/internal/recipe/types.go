package recipe

import (
	"math"
	"strconv"
	"time"
)

// FieldType is the closed set of value shapes a port, a declared field, or an
// expression may carry. It is deliberately coarse: a builder maps "the
// invoice total" to "the Amount column", and the checks that matter are the
// ones a person understands (a number cannot go where a yes/no belongs).
type FieldType string

// The field types. Any is the escape hatch for data whose shape the builder
// has not described (a raw API body); it is accepted everywhere and checked
// nowhere, so a graph leaning on it trades safety for flexibility knowingly.
const (
	TypeText    FieldType = "text"
	TypeNumber  FieldType = "number"
	TypeBoolean FieldType = "boolean"
	TypeDate    FieldType = "date"
	TypeList    FieldType = "list"
	TypeRecord  FieldType = "record"
	TypeAny     FieldType = "any"
	// TypeNull is the type of the null literal only; no field declares it.
	TypeNull FieldType = "null"
)

// Valid reports whether t is a type a field may declare.
func (t FieldType) Valid() bool {
	switch t {
	case TypeText, TypeNumber, TypeBoolean, TypeDate, TypeList, TypeRecord, TypeAny:
		return true
	default:
		return false
	}
}

// label is the plain-language name of a type, for problems a person reads.
func (t FieldType) label() string {
	switch t {
	case TypeText:
		return "text"
	case TypeNumber:
		return "a number"
	case TypeBoolean:
		return "yes/no"
	case TypeDate:
		return "a date"
	case TypeList:
		return "a list"
	case TypeRecord:
		return "a record"
	case TypeNull:
		return "empty"
	default:
		return "any value"
	}
}

// Accepts reports whether a value of type got may flow into a slot declared as
// t. Any flows everywhere and accepts everything; empty (null) fits any slot
// (required-ness is checked separately); numbers, yes/no and dates render into
// text; and an ISO date written as text fills a date. Everything else must
// match exactly.
func (t FieldType) Accepts(got FieldType) bool {
	if t == got || t == TypeAny || got == TypeAny || got == TypeNull {
		return true
	}
	switch t {
	case TypeText:
		return got == TypeNumber || got == TypeBoolean || got == TypeDate
	case TypeDate:
		return got == TypeText
	default:
		return false
	}
}

// Role is the input role a field plays, read by the classifier and the
// audience resolver. It mirrors the runtime ParamSpec role vocabulary so a
// recipe's inputs judge the same way a built-in action's params do.
type Role string

// The input roles.
const (
	RoleNone      Role = ""
	RoleRecipient Role = "recipient"
	RoleAmount    Role = "amount"
	RoleCurrency  Role = "currency"
	RoleRecord    Role = "record"
	RoleFreeText  Role = "free_text"
	RoleSensitive Role = "sensitive"
)

// valid reports whether r is a known role (empty means none).
func (r Role) valid() bool {
	switch r {
	case RoleNone, RoleRecipient, RoleAmount, RoleCurrency, RoleRecord, RoleFreeText, RoleSensitive:
		return true
	default:
		return false
	}
}

// Field declares one named, typed value: an input the action takes, a column a
// trigger item carries, a field a look-up returns, or an answer a person gives.
type Field struct {
	Name        string    `json:"name"`
	Type        FieldType `json:"type"`
	Required    bool      `json:"required,omitempty"`
	Description string    `json:"description,omitempty"`
	Role        Role      `json:"role,omitempty"`
}

// typeOfValue reports the field type of a decoded runtime value. JSON numbers
// arrive as float64; integers from Go callers are accepted too so a test or an
// adapter need not pre-convert.
func typeOfValue(v any) FieldType {
	switch v.(type) {
	case nil:
		return TypeNull
	case string:
		return TypeText
	case bool:
		return TypeBoolean
	case float64, float32, int, int32, int64:
		return TypeNumber
	case time.Time:
		return TypeDate
	case []any:
		return TypeList
	case map[string]any:
		return TypeRecord
	default:
		return TypeAny
	}
}

// toNumber widens a numeric runtime value to float64.
func toNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

// renderText is the text form of a runtime value, used by concatenation and the
// text() function. Numbers render without a trailing ".0" so "Order " & 12
// reads "Order 12", the way a spreadsheet shows it.
func renderText(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	case bool:
		if v {
			return "true"
		}
		return "false"
	case time.Time:
		return v.UTC().Format(time.RFC3339)
	default:
		if n, ok := toNumber(v); ok {
			if n == math.Trunc(n) && math.Abs(n) < 1e15 {
				return strconv.FormatInt(int64(n), 10)
			}
			return strconv.FormatFloat(n, 'f', -1, 64)
		}
		return ""
	}
}

// RenderText is the text form of a runtime value, as formulas render it.
func RenderText(v any) string { return renderText(v) }
