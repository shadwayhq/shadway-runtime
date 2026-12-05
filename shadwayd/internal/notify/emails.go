package notify

import (
	"context"
	"sync"
	"time"
)

// maxCachedEmails bounds the cache so a large roster cannot grow it without
// limit; past it, expired entries are pruned and, failing that, it resets.
const maxCachedEmails = 10_000

// CachedEmails wraps an identity-provider lookup with a short per-process
// cache. One approval in a busy workspace emails every member, and each of
// those lookups is a network call to the identity provider, so the cache keeps
// a burst of events from turning into a burst of identity API calls. The TTL
// is short so an address change takes effect within minutes.
type CachedEmails struct {
	lookup func(ctx context.Context, userID string) (string, error)
	// noEmail matches the lookup's "this person has no verified address"
	// error. Those answers are cached too; every other error is not.
	noEmail func(error) bool
	ttl     time.Duration
	now     func() time.Time

	mu      sync.Mutex
	entries map[string]cachedEmail
}

type cachedEmail struct {
	email   string
	expires time.Time
}

var _ EmailResolver = (*CachedEmails)(nil)

// NewCachedEmails caches lookup's answers for ttl. noEmail reports whether a
// lookup error means the person has no verified address.
func NewCachedEmails(lookup func(context.Context, string) (string, error), noEmail func(error) bool, ttl time.Duration, now func() time.Time) *CachedEmails {
	return &CachedEmails{lookup: lookup, noEmail: noEmail, ttl: ttl, now: now, entries: make(map[string]cachedEmail)}
}

// Email returns the person's verified address, or ErrNoEmail.
func (c *CachedEmails) Email(ctx context.Context, userID string) (string, error) {
	now := c.now()
	c.mu.Lock()
	entry, ok := c.entries[userID]
	c.mu.Unlock()
	if ok && now.Before(entry.expires) {
		if entry.email == "" {
			return "", ErrNoEmail
		}
		return entry.email, nil
	}

	email, err := c.lookup(ctx, userID)
	if err != nil && !c.noEmail(err) {
		return "", err
	}
	if err != nil {
		email = ""
	}
	c.store(userID, email, now)
	if email == "" {
		return "", ErrNoEmail
	}
	return email, nil
}

func (c *CachedEmails) store(userID, email string, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= maxCachedEmails {
		for id, e := range c.entries {
			if !now.Before(e.expires) {
				delete(c.entries, id)
			}
		}
		if len(c.entries) >= maxCachedEmails {
			c.entries = make(map[string]cachedEmail)
		}
	}
	c.entries[userID] = cachedEmail{email: email, expires: now.Add(c.ttl)}
}
