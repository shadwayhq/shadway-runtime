package service

import (
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/cursor"
)

// Every list endpoint paginates the same way: an opaque cursor over a stable
// (created_at, id) sort, fetching one row past the page size to learn whether
// another page exists. These two helpers hold that shared shape so each resource
// service only says what it lists, not how the keyset math works.

// decodeAfter turns an opaque cursor into its (created_at, id) bounds, or the nil
// pair when there is no cursor. A cursor we did not issue is reported as
// ErrInvalidCursor so the handler can answer 400 on the `after` parameter.
func decodeAfter(after string) (*time.Time, *string, error) {
	if after == "" {
		return nil, nil, nil
	}
	t, id, err := cursor.Decode(after)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidCursor, err)
	}
	return &t, &id, nil
}

// paginate trims a limit+1 result set down to one page and reports whether more
// follow. key extracts the sort position of a row so the next cursor points at
// the last row actually returned. Callers request limit+1 rows; the extra one,
// if present, is the proof of a further page and is dropped here.
func paginate[T any](rows []T, limit int, key func(T) (time.Time, string)) (page []T, hasMore bool, next string) {
	if len(rows) <= limit {
		return rows, false, ""
	}
	page = rows[:limit]
	last := page[len(page)-1]
	createdAt, id := key(last)
	return page, true, cursor.Encode(createdAt, id)
}
