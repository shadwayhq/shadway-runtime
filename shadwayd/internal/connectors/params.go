package connectors

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Str reads an optional string parameter.
func Str(params map[string]any, key string) string {
	switch v := params[key].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case nil:
		return ""
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

// Need reads a required string parameter.
func Need(params map[string]any, key, label string) (string, error) {
	v := Str(params, key)
	if v == "" {
		return "", Errorf(CodeBadInput, "%s is required.", label)
	}
	return v, nil
}

// Int reads an optional non-negative integer parameter; ok is false when it
// is absent.
func Int(params map[string]any, key string) (n int, ok bool, err error) {
	switch v := params[key].(type) {
	case nil:
		return 0, false, nil
	case float64:
		if v < 0 || v != math.Trunc(v) {
			return 0, false, Errorf(CodeBadInput, "%s must be a whole number.", key)
		}
		return int(v), true, nil
	case int:
		return v, true, nil
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || i < 0 {
			return 0, false, Errorf(CodeBadInput, "%s must be a whole number.", key)
		}
		return i, true, nil
	}
	return 0, false, Errorf(CodeBadInput, "%s must be a whole number.", key)
}

// Bool reads an optional boolean parameter.
func Bool(params map[string]any, key string) (value, ok bool) {
	v, ok := params[key].(bool)
	return v, ok
}

// List reads a list of strings, accepting one string or a list.
func List(params map[string]any, key string) []string {
	switch v := params[key].(type) {
	case string:
		var out []string
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return v
	}
	return nil
}
