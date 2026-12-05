package recipe

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// function is one formula function: its arity, how it types its arguments
// (check returns the result type, or a message completing "name() ..."), and
// how it evaluates. Every function is total and bounded: no clock, no
// randomness, no I/O, so a formula is a pure function of the firing's values.
type function struct {
	minArgs, maxArgs int // maxArgs < 0 means variadic
	check            func(args []FieldType) (FieldType, string)
	eval             func(args []any) (any, error)
}

func (f function) arity() string {
	switch {
	case f.maxArgs < 0:
		return fmt.Sprintf("at least %d value%s", f.minArgs, plural(f.minArgs))
	case f.minArgs == f.maxArgs:
		return fmt.Sprintf("%d value%s", f.minArgs, plural(f.minArgs))
	default:
		return fmt.Sprintf("%d to %d values", f.minArgs, f.maxArgs)
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// FunctionNames lists the formula functions, sorted, for the builder's help.
func FunctionNames() []string {
	names := make([]string, 0, len(functions))
	for name := range functions {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// functions is the closed formula library. Adding one is a deliberate change:
// each must stay pure and bounded.
var functions = map[string]function{
	"upper": textToText(strings.ToUpper),
	"lower": textToText(strings.ToLower),
	"trim":  textToText(strings.TrimSpace),
	"len": {minArgs: 1, maxArgs: 1,
		check: func(a []FieldType) (FieldType, string) {
			if a[0] == TypeNumber || a[0] == TypeBoolean || a[0] == TypeRecord {
				return "", "counts text or a list"
			}
			return TypeNumber, ""
		},
		eval: func(a []any) (any, error) {
			switch v := a[0].(type) {
			case nil:
				return float64(0), nil
			case string:
				return float64(len([]rune(v))), nil
			case []any:
				return float64(len(v)), nil
			default:
				return nil, errors.New("counts text or a list")
			}
		}},
	"left":  textSlice(func(r []rune, n int) []rune { return r[:n] }),
	"right": textSlice(func(r []rune, n int) []rune { return r[len(r)-n:] }),
	"contains": textPredicate(func(s, sub string) bool {
		return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
	}),
	"starts_with": textPredicate(func(s, p string) bool {
		return strings.HasPrefix(strings.ToLower(s), strings.ToLower(p))
	}),
	"ends_with": textPredicate(func(s, p string) bool {
		return strings.HasSuffix(strings.ToLower(s), strings.ToLower(p))
	}),
	"replace": {minArgs: 3, maxArgs: 3,
		check: allTextLike(TypeText),
		eval: func(a []any) (any, error) {
			if a[1] != nil && renderText(a[1]) == "" {
				return nil, errors.New("needs something to replace")
			}
			out := strings.ReplaceAll(renderText(a[0]), renderText(a[1]), renderText(a[2]))
			if len(out) > maxTextLen {
				return nil, errors.New("the result is too long")
			}
			return out, nil
		}},
	"text": {minArgs: 1, maxArgs: 1,
		check: func(a []FieldType) (FieldType, string) {
			if a[0] == TypeList || a[0] == TypeRecord {
				return "", "turns a single value into text"
			}
			return TypeText, ""
		},
		eval: func(a []any) (any, error) { return renderText(a[0]), nil }},
	"number": {minArgs: 1, maxArgs: 1,
		check: func(a []FieldType) (FieldType, string) {
			if a[0] == TypeList || a[0] == TypeRecord || a[0] == TypeBoolean || a[0] == TypeDate {
				return "", "reads a number from text"
			}
			return TypeNumber, ""
		},
		eval: func(a []any) (any, error) {
			if a[0] == nil {
				return nil, nil
			}
			if f, ok := toNumber(a[0]); ok {
				return f, nil
			}
			s := strings.TrimSpace(strings.ReplaceAll(renderText(a[0]), ",", ""))
			s = strings.TrimPrefix(s, "$")
			f, err := strconv.ParseFloat(s, 64)
			if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
				return nil, fmt.Errorf("%q is not a number", renderText(a[0]))
			}
			return f, nil
		}},
	"round": {minArgs: 1, maxArgs: 2,
		check: allNumbers(TypeNumber),
		eval: func(a []any) (any, error) {
			x, ok := toNumber(a[0])
			if !ok {
				return nil, nil
			}
			places := 0.0
			if len(a) == 2 {
				places, _ = toNumber(a[1])
			}
			if places < 0 || places > 10 {
				return nil, errors.New("rounds to between 0 and 10 places")
			}
			p := math.Pow(10, math.Trunc(places))
			return math.Round(x*p) / p, nil
		}},
	"abs": {minArgs: 1, maxArgs: 1,
		check: allNumbers(TypeNumber),
		eval: func(a []any) (any, error) {
			x, ok := toNumber(a[0])
			if !ok {
				return nil, nil
			}
			return math.Abs(x), nil
		}},
	"min": numberFold(math.Min),
	"max": numberFold(math.Max),
	"sum": {minArgs: 1, maxArgs: 1,
		check: func(a []FieldType) (FieldType, string) {
			if !TypeList.Accepts(a[0]) {
				return "", "adds up a list of numbers"
			}
			return TypeNumber, ""
		},
		eval: func(a []any) (any, error) {
			list, _ := a[0].([]any)
			total := 0.0
			for _, v := range list {
				if v == nil {
					continue
				}
				f, ok := toNumber(v)
				if !ok {
					return nil, errors.New("adds up only numbers")
				}
				total += f
			}
			return total, nil
		}},
	"join": {minArgs: 2, maxArgs: 2,
		check: func(a []FieldType) (FieldType, string) {
			if !TypeList.Accepts(a[0]) || !TypeText.Accepts(a[1]) {
				return "", "joins a list with a separator"
			}
			return TypeText, ""
		},
		eval: func(a []any) (any, error) {
			list, _ := a[0].([]any)
			parts := make([]string, 0, len(list))
			for _, v := range list {
				parts = append(parts, renderText(v))
			}
			out := strings.Join(parts, renderText(a[1]))
			if len(out) > maxTextLen {
				return nil, errors.New("the result is too long")
			}
			return out, nil
		}},
	"first": {minArgs: 1, maxArgs: 1,
		check: func(a []FieldType) (FieldType, string) {
			if !TypeList.Accepts(a[0]) {
				return "", "takes a list"
			}
			return TypeAny, ""
		},
		eval: func(a []any) (any, error) {
			list, _ := a[0].([]any)
			if len(list) == 0 {
				return nil, nil
			}
			return normalize(list[0]), nil
		}},
	"is_empty": {minArgs: 1, maxArgs: 1,
		check: func([]FieldType) (FieldType, string) { return TypeBoolean, "" },
		eval: func(a []any) (any, error) {
			switch v := a[0].(type) {
			case nil:
				return true, nil
			case string:
				return strings.TrimSpace(v) == "", nil
			case []any:
				return len(v) == 0, nil
			case map[string]any:
				return len(v) == 0, nil
			default:
				return false, nil
			}
		}},
	"coalesce": {minArgs: 1, maxArgs: -1,
		check: func(a []FieldType) (FieldType, string) { return unify(a) },
		eval: func(a []any) (any, error) {
			for _, v := range a {
				if v != nil {
					return v, nil
				}
			}
			return nil, nil
		}},
	"if": {minArgs: 3, maxArgs: 3,
		check: func(a []FieldType) (FieldType, string) {
			if !TypeBoolean.Accepts(a[0]) {
				return "", "needs a yes/no test first"
			}
			return unify(a[1:])
		},
		eval: func(a []any) (any, error) {
			if b, _ := a[0].(bool); b {
				return a[1], nil
			}
			return a[2], nil
		}},
}

func textToText(fn func(string) string) function {
	return function{minArgs: 1, maxArgs: 1,
		check: allTextLike(TypeText),
		eval: func(a []any) (any, error) {
			if a[0] == nil {
				return nil, nil
			}
			return fn(renderText(a[0])), nil
		}}
}

func textSlice(cut func(r []rune, n int) []rune) function {
	return function{minArgs: 2, maxArgs: 2,
		check: func(a []FieldType) (FieldType, string) {
			if !TypeText.Accepts(a[0]) || !TypeNumber.Accepts(a[1]) {
				return "", "takes text and a count"
			}
			return TypeText, ""
		},
		eval: func(a []any) (any, error) {
			r := []rune(renderText(a[0]))
			n, _ := toNumber(a[1])
			count := int(math.Max(0, math.Min(float64(len(r)), math.Trunc(n))))
			return string(cut(r, count)), nil
		}}
}

func textPredicate(fn func(s, t string) bool) function {
	return function{minArgs: 2, maxArgs: 2,
		check: allTextLike(TypeBoolean),
		eval: func(a []any) (any, error) {
			return fn(renderText(a[0]), renderText(a[1])), nil
		}}
}

func numberFold(fn func(a, b float64) float64) function {
	return function{minArgs: 1, maxArgs: -1,
		check: allNumbers(TypeNumber),
		eval: func(a []any) (any, error) {
			var out *float64
			for _, v := range a {
				f, ok := toNumber(v)
				if !ok {
					continue
				}
				if out == nil {
					out = &f
					continue
				}
				r := fn(*out, f)
				out = &r
			}
			if out == nil {
				return nil, nil
			}
			return *out, nil
		}}
}

func allTextLike(result FieldType) func([]FieldType) (FieldType, string) {
	return func(a []FieldType) (FieldType, string) {
		for _, t := range a {
			if !TypeText.Accepts(t) {
				return "", "works on text"
			}
		}
		return result, ""
	}
}

func allNumbers(result FieldType) func([]FieldType) (FieldType, string) {
	return func(a []FieldType) (FieldType, string) {
		for _, t := range a {
			if !TypeNumber.Accepts(t) {
				return "", "works on numbers"
			}
		}
		return result, ""
	}
}

// unify is the common type of alternatives: equal types keep it, null folds
// into the other side, and anything else widens to any.
func unify(ts []FieldType) (FieldType, string) {
	out := TypeNull
	for _, t := range ts {
		switch {
		case out == TypeNull:
			out = t
		case t == TypeNull || t == out:
		default:
			return TypeAny, ""
		}
	}
	return out, ""
}
