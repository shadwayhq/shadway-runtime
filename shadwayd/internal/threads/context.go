package threads

import (
	"slices"
	"strings"
	"unicode/utf8"
)

// conversationMemory carries what the person said before the recent window.
// It is rebuilt on every save and sent with every turn, so it is bounded: the
// newest earlier messages matter most, and one long paste must not crowd out
// the rest or push the whole context past contextByteLimit.
func conversationMemory(messages []Message) string {
	const prefix = "Earlier user message: "
	var entries []string
	size := 0
	older := messages[:max(0, len(messages)-recentMessageLimit)]
	for i := len(older) - 1; i >= 0; i-- {
		if older[i].Role != "user" {
			continue
		}
		entry := prefix + truncateUTF8(older[i].Text, memoryMessageLimit) + "\n"
		if size+len(entry) > memoryByteLimit {
			break
		}
		entries = append(entries, entry)
		size += len(entry)
	}
	slices.Reverse(entries)
	return strings.Join(entries, "")
}

// truncateUTF8 cuts text to at most limit bytes without splitting a rune.
func truncateUTF8(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := limit - len("…")
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut] + "…"
}

const (
	recentMessageLimit = 12
	contextByteLimit   = 128 << 10
	memoryByteLimit    = 16 << 10
	memoryMessageLimit = 2 << 10
)
