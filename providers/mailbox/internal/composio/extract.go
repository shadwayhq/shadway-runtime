package composio

// Tolerant extraction over the vendor's response payloads. Toolkit responses
// are JSON objects whose exact key casing and nesting have drifted across
// vendor revisions; each helper accepts the known spellings, first hit wins.
// A miss returns the zero value — the mailers treat missing identity fields
// as "absent", never as an excuse to invent one.

import (
	"strconv"
	"strings"
	"time"
)

// str returns the first non-empty string under any of keys.
func str(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// hasAnyKey reports whether any of keys is present with a non-null value,
// telling "the field is absent" apart from "the field is empty".
func hasAnyKey(m map[string]any, keys ...string) bool {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			return true
		}
	}
	return false
}

// messageID returns the first RFC 5322 message-id header under any of keys,
// canonicalized so the bare id compares equal to the same id extracted from an
// In-Reply-To or References header — here or in the email provider that sent it.
func messageID(m map[string]any, keys ...string) string {
	return canonicalMessageID(str(m, keys...))
}

// messageIDList returns the ids under any of keys (a References header), each
// canonicalized the same way.
func messageIDList(m map[string]any, keys ...string) []string {
	ids := strList(m, keys...)
	for i, id := range ids {
		ids[i] = canonicalMessageID(id)
	}
	return ids
}

// canonicalMessageID normalizes an RFC 5322 Message-ID to one form, so the value
// a reply carries in In-Reply-To reduces to the same bytes the email provider
// stored for the send it answers — the cross-provider reply bridge matches on
// exact equality, and this MUST stay identical to that provider's canonicalizer.
//
// Strip surrounding angle brackets and whitespace, preserve the local part's
// case (case-sensitive per RFC 5321), and lower-case the domain
// (case-insensitive). An input with no '@' is returned bracket-stripped only.
func canonicalMessageID(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "<")
	s = strings.TrimSuffix(s, ">")
	s = strings.TrimSpace(s)
	at := strings.LastIndexByte(s, '@')
	if at < 0 {
		return s
	}
	return s[:at+1] + strings.ToLower(s[at+1:])
}

// objList returns the array of objects under any of keys.
func objList(m map[string]any, keys ...string) []map[string]any {
	for _, k := range keys {
		items, ok := m[k].([]any)
		if !ok {
			continue
		}
		out := make([]map[string]any, 0, len(items))
		for _, item := range items {
			if obj, ok := item.(map[string]any); ok {
				out = append(out, obj)
			}
		}
		return out
	}
	return nil
}

// strList returns the strings under any of keys, accepting a bare string, a
// comma-separated string, or an array of strings.
func strList(m map[string]any, keys ...string) []string {
	for _, k := range keys {
		switch v := m[k].(type) {
		case string:
			if v == "" {
				continue
			}
			parts := strings.Split(v, ",")
			out := make([]string, 0, len(parts))
			for _, p := range parts {
				if p = strings.TrimSpace(p); p != "" {
					out = append(out, p)
				}
			}
			return out
		case []any:
			out := make([]string, 0, len(v))
			for _, item := range v {
				if s, ok := item.(string); ok && s != "" {
					out = append(out, s)
				}
			}
			return out
		}
	}
	return nil
}

// intValue returns the first integer under any of keys, accepting a number or
// a numeric string. A miss returns zero — an absent declared size is "unknown",
// never an error.
func intValue(m map[string]any, keys ...string) int64 {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			return int64(v)
		case int64:
			return v
		case int:
			return int64(v)
		case string:
			if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				return n
			}
		}
	}
	return 0
}

// timestamp parses the first parseable time under any of keys: RFC 3339, or
// epoch seconds/milliseconds carried as a number or numeric string.
func timestamp(m map[string]any, keys ...string) time.Time {
	for _, k := range keys {
		switch v := m[k].(type) {
		case string:
			if t, err := time.Parse(time.RFC3339, v); err == nil {
				return t
			}
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				return fromEpoch(n)
			}
		case float64:
			return fromEpoch(int64(v))
		}
	}
	return time.Time{}
}

// fromEpoch treats magnitudes above 1e12 as milliseconds (epoch seconds
// won't reach that for tens of thousands of years).
func fromEpoch(n int64) time.Time {
	if n > 1e12 {
		return time.UnixMilli(n).UTC()
	}
	return time.Unix(n, 0).UTC()
}
