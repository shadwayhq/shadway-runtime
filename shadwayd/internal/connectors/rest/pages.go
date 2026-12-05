package rest

import (
	"context"
)

// Page is one page of a paginated listing and the token for the next one.
// An empty Next ends the listing.
type Page[T any] struct {
	Items []T
	Next  string
}

// Collect follows a paginated listing until it ends or limit items are
// gathered. truncated reports that the listing had more. Each fetch receives
// the previous page's Next ("" for the first page), which may be a cursor, an
// offset or a full next-page URL depending on the vendor.
func Collect[T any](ctx context.Context, limit int, fetch func(ctx context.Context, next string) (Page[T], error)) (items []T, truncated bool, err error) {
	next := ""
	for {
		page, err := fetch(ctx, next)
		if err != nil {
			return nil, false, err
		}
		for _, item := range page.Items {
			if limit > 0 && len(items) >= limit {
				return items, true, nil
			}
			items = append(items, item)
		}
		if page.Next == "" || page.Next == next {
			return items, false, nil
		}
		if limit > 0 && len(items) >= limit {
			return items, true, nil
		}
		next = page.Next
	}
}
