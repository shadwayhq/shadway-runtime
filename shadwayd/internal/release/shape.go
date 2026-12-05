package release

import (
	"slices"
	"strconv"
	"strings"
	"time"
)

// Shape is the bounded form a released fact may take. The shape is the runtime's
// guarantee against a leak: a boolean carries one bit, a date carries a day, an enum
// carries one choice from a fixed set. Because the gate coerces a derived value to
// its declared shape and rejects anything that does not fit, the model cannot widen
// what crosses by answering in prose. Free-form text is deliberately absent from the
// bounded set: it never auto-releases.
type Shape string

const (
	// ShapeBoolean is a yes/no answer, the narrowest and most common declassification.
	ShapeBoolean Shape = "boolean"
	// ShapeNumber is a single numeric value (a count, an amount).
	ShapeNumber Shape = "number"
	// ShapeDate is a single calendar date, released in ISO 8601 (YYYY-MM-DD).
	ShapeDate Shape = "date"
	// ShapeEnum is one member of a caller-supplied fixed set.
	ShapeEnum Shape = "enum"
	// ShapeShortID is a short opaque identifier a counterparty needs verbatim (a
	// confirmation or order number), bounded in length so it cannot smuggle prose.
	ShapeShortID Shape = "short_id"
	// ShapeText is free-form prose. It is not a bounded shape; declaring it never
	// auto-releases, so it is only ever a signal that this answer needs approval.
	ShapeText Shape = "text"
	// ShapeNone is the absence of a declared shape: no derivation was requested.
	ShapeNone Shape = ""
)

// maxShortIDLen bounds a short-id release. A confirmation or order number is a
// handful of characters; anything longer is prose wearing an id's clothes.
const maxShortIDLen = 64

// Bounded reports whether a fact of this shape may cross the confidentiality boundary
// once derived. Text and None never do.
func (s Shape) Bounded() bool {
	switch s {
	case ShapeBoolean, ShapeNumber, ShapeDate, ShapeEnum, ShapeShortID:
		return true
	default:
		return false
	}
}

// ParseShape maps a caller-supplied string onto a Shape, defaulting to ShapeNone for
// anything unrecognized so an unknown declaration blocks rather than releases.
func ParseShape(s string) Shape {
	switch Shape(strings.ToLower(strings.TrimSpace(s))) {
	case ShapeBoolean:
		return ShapeBoolean
	case ShapeNumber:
		return ShapeNumber
	case ShapeDate:
		return ShapeDate
	case ShapeEnum:
		return ShapeEnum
	case ShapeShortID:
		return ShapeShortID
	case ShapeText:
		return ShapeText
	default:
		return ShapeNone
	}
}

// coerce enforces the bounded shape on a derived value. It returns the value in its
// canonical released form and true when the value fits the shape, or false when it
// does not — the runtime's structural guarantee that only a bounded fact crosses,
// independent of what the model intended.
func coerce(value any, shape Shape, enum []string) (any, bool) {
	switch shape {
	case ShapeBoolean:
		return coerceBoolean(value)
	case ShapeNumber:
		return coerceNumber(value)
	case ShapeDate:
		return coerceDate(value)
	case ShapeEnum:
		return coerceEnum(value, enum)
	case ShapeShortID:
		return coerceShortID(value)
	default:
		return nil, false
	}
}

func coerceBoolean(value any) (any, bool) {
	switch v := value.(type) {
	case bool:
		return v, true
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "yes", "y":
			return true, true
		case "false", "no", "n":
			return false, true
		}
	}
	return nil, false
}

func coerceNumber(value any) (any, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	case string:
		if n, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
			return n, true
		}
	}
	return nil, false
}

func coerceDate(value any) (any, bool) {
	s, ok := value.(string)
	if !ok {
		return nil, false
	}
	s = strings.TrimSpace(s)
	// A date and nothing more: parse strictly as a calendar day and re-render it, so a
	// timestamp or a prose sentence carrying a date does not slip through.
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return nil, false
	}
	return t.Format("2006-01-02"), true
}

func coerceEnum(value any, enum []string) (any, bool) {
	s, ok := value.(string)
	if !ok {
		return nil, false
	}
	s = strings.TrimSpace(s)
	if slices.Contains(enum, s) {
		return s, true
	}
	return nil, false
}

func coerceShortID(value any) (any, bool) {
	s, ok := value.(string)
	if !ok {
		return nil, false
	}
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxShortIDLen || strings.ContainsAny(s, "\n\r") {
		return nil, false
	}
	return s, true
}
