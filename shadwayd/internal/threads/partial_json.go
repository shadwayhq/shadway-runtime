package threads

import (
	"encoding/json"
	"strconv"
	"unicode/utf8"
)

// streamedStringField returns the decoded prefix of a top-level string field
// in a JSON object that may still be arriving. Providers stream tool arguments
// as unfinished JSON, and the person should read the reply field as it is
// written. The result only grows as raw grows: an escape sequence that is cut
// off is held back until it is complete, never decoded partially.
func streamedStringField(raw, name string) string {
	depth := 0
	expectKey := false
	for i := 0; i < len(raw); i++ {
		switch raw[i] {
		case '{', '[':
			depth++
			expectKey = raw[i] == '{' && depth == 1
		case '}', ']':
			depth--
		case ',':
			expectKey = depth == 1
		case '"':
			end, complete := stringEnd(raw, i+1)
			if !complete {
				return ""
			}
			if !expectKey || depth != 1 {
				i = end
				continue
			}
			expectKey = false
			key := raw[i : end+1]
			i = end
			if key != `"`+name+`"` {
				continue
			}
			value := skipSpace(raw, i+1)
			if value >= len(raw) || raw[value] != ':' {
				return ""
			}
			value = skipSpace(raw, value+1)
			if value >= len(raw) || raw[value] != '"' {
				return ""
			}
			return decodePrefix(raw[value+1:])
		}
	}
	return ""
}

// stringEnd finds the closing quote of a JSON string whose content starts at
// from. It reports false when the string has not finished arriving.
func stringEnd(raw string, from int) (int, bool) {
	for i := from; i < len(raw); i++ {
		switch raw[i] {
		case '\\':
			i++
		case '"':
			return i, true
		}
	}
	return 0, false
}

func skipSpace(raw string, i int) int {
	for i < len(raw) && (raw[i] == ' ' || raw[i] == '\n' || raw[i] == '\r' || raw[i] == '\t') {
		i++
	}
	return i
}

// decodePrefix decodes string content up to its closing quote, or up to the
// last complete character when the quote has not arrived yet.
func decodePrefix(content string) string {
	end := 0
	for end < len(content) && content[end] != '"' {
		if content[end] != '\\' {
			end++
			continue
		}
		size := escapeSize(content[end:])
		if size == 0 {
			break
		}
		end += size
	}
	// A multi-byte character can also be split across chunks.
	start := end
	for start > 0 && end-start < utf8.UTFMax && !utf8.RuneStart(content[start-1]) {
		start--
	}
	if start > 0 && !utf8.FullRuneInString(content[start-1:end]) {
		end = start - 1
	}
	var decoded string
	if err := json.Unmarshal([]byte(`"`+content[:end]+`"`), &decoded); err != nil {
		return ""
	}
	return decoded
}

// escapeSize is the byte length of the complete escape at the start of s, or
// zero when it is still arriving. A UTF-16 high surrogate waits for its pair
// so a character outside the BMP is never shown as a replacement rune.
func escapeSize(s string) int {
	if len(s) < 2 {
		return 0
	}
	if s[1] != 'u' {
		return 2
	}
	if len(s) < 6 {
		return 0
	}
	unit, err := strconv.ParseUint(s[2:6], 16, 16)
	if err != nil || unit < 0xD800 || unit > 0xDBFF {
		return 6
	}
	if len(s) < 12 {
		return 0
	}
	return 12
}

// arrivedFields returns the top-level fields of a JSON object that may still
// be arriving, each as its raw value, once that value is complete. Fields
// arrive in order, so it stops at the first one still arriving. It checks
// structure only; the strict decoder judges the values.
func arrivedFields(raw string) map[string]string {
	out := make(map[string]string)
	i := skipSpace(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return out
	}
	i++
	for {
		i = skipSpace(raw, i)
		if i >= len(raw) || raw[i] != '"' {
			return out
		}
		end, complete := stringEnd(raw, i+1)
		if !complete {
			return out
		}
		var key string
		if json.Unmarshal([]byte(raw[i:end+1]), &key) != nil {
			return out
		}
		i = skipSpace(raw, end+1)
		if i >= len(raw) || raw[i] != ':' {
			return out
		}
		i = skipSpace(raw, i+1)
		next, complete := valueEnd(raw, i)
		if !complete {
			return out
		}
		out[key] = raw[i:next]
		i = skipSpace(raw, next)
		if i >= len(raw) || raw[i] != ',' {
			return out
		}
		i++
	}
}

// valueEnd returns the index just past the JSON value that starts at from,
// and false while it is still arriving. A number or literal is complete only
// once a delimiter follows it: "12" may yet become "123".
func valueEnd(raw string, from int) (int, bool) {
	if from >= len(raw) {
		return 0, false
	}
	switch raw[from] {
	case '"':
		end, complete := stringEnd(raw, from+1)
		return end + 1, complete
	case '{', '[':
		depth := 0
		for i := from; i < len(raw); i++ {
			switch raw[i] {
			case '"':
				end, complete := stringEnd(raw, i+1)
				if !complete {
					return 0, false
				}
				i = end
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
		}
		return 0, false
	}
	for i := from; i < len(raw); i++ {
		switch raw[i] {
		case ',', '}', ']', ' ', '\n', '\r', '\t':
			return i, true
		}
	}
	return 0, false
}
