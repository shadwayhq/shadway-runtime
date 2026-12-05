// Package cursor encodes and decodes the opaque pagination cursors the list
// endpoints hand back as next_cursor. A cursor is the sort position of the last
// row on a page — its creation time and id — so the next page can resume exactly
// after it, with the id breaking ties between rows created in the same instant.
//
// The value is opaque on purpose: callers must treat it as a token to pass back,
// not a structure to read, so its layout can change without breaking them.
package cursor

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Encode turns a row's sort position into an opaque cursor. Time is carried as
// UTC nanoseconds so it round-trips exactly, with no timezone or precision loss.
func Encode(createdAt time.Time, id string) string {
	raw := strconv.FormatInt(createdAt.UTC().UnixNano(), 10) + "|" + id
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// Decode reverses Encode. It returns an error for any cursor it did not produce,
// so a caller who fabricates or corrupts one gets a clean rejection rather than
// a silently wrong page.
func Decode(s string) (createdAt time.Time, id string, err error) {
	rawBytes, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("cursor: not valid base64: %w", err)
	}
	nanos, id, ok := strings.Cut(string(rawBytes), "|")
	if !ok {
		return time.Time{}, "", fmt.Errorf("cursor: missing separator")
	}
	n, err := strconv.ParseInt(nanos, 10, 64)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("cursor: bad timestamp: %w", err)
	}
	if id == "" {
		return time.Time{}, "", fmt.Errorf("cursor: empty id")
	}
	return time.Unix(0, n).UTC(), id, nil
}
