// Package mandatecache remembers which signed mandate documents this process has
// already decoded and verified, so a guard that re-checks authority before every
// consequential step pays for the signature check once per document instead of
// once per step.
//
// The cache is sound only because of what it is keyed on. A mandate's signed
// authority lives in mandate_config_versions, which is append-only: a
// (mandate id, config version) pair names one document forever, and an amendment
// writes a new version rather than changing an old one. The verifier's key set is
// fixed for the life of the process. So the outcome of decoding and verifying a
// given key can never change, and caching it cannot serve stale authority.
//
// What the cache deliberately does NOT hold is anything that can change: which
// version is current, whether the task was paused or canceled, expiry, spend.
// Callers read those fresh on every check (a single small row) and only then ask
// the cache for the document at the version they just read. A cancel, pause or
// amend is therefore observed on the very next check, with no invalidation
// message to lose.
package mandatecache

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/shadwayhq/shadway-runtime"
)

// DefaultSize bounds the cache when New is given no size. One entry is one
// decoded mandate (a few KiB); 4096 comfortably covers every task a worker is
// actively driving.
const DefaultSize = 4096

// ErrUnverified wraps the reason a document failed to decode or verify. Such a
// failure is permanent for its key, so it is cached like a success: a tampered
// or unverifiable version keeps failing without re-running the check.
var ErrUnverified = errors.New("mandatecache: mandate does not verify")

// Key names one immutable signed configuration of a mandate.
type Key struct {
	MandateID string
	Version   int32
}

// Loader fetches the signed document for a key on a miss. A loader error is
// transient (a database hiccup) and is never cached.
type Loader func(ctx context.Context) ([]byte, error)

// Cache is a bounded LRU of verified mandates, safe for concurrent use.
//
// Returned mandates are shared between callers and must be treated as
// read-only; copy any slice before modifying it.
type Cache struct {
	verifier shadway.Signer
	size     int

	mu    sync.Mutex
	order *list.List // front = most recently used; values are *entry
	items map[Key]*list.Element

	hits   atomic.Int64
	misses atomic.Int64
}

type entry struct {
	key     Key
	mandate shadway.Mandate
	err     error
}

// New returns a cache that verifies documents with verifier. size <= 0 selects
// DefaultSize.
func New(verifier shadway.Signer, size int) *Cache {
	if size <= 0 {
		size = DefaultSize
	}
	return &Cache{
		verifier: verifier,
		size:     size,
		order:    list.New(),
		items:    make(map[Key]*list.Element, size),
	}
}

// Verified returns the decoded, signature-verified mandate for key, calling load
// only when this process has not seen key before. A document that fails to
// decode or verify returns an error wrapping ErrUnverified.
//
// Two goroutines missing on the same key at once may both load and verify it;
// the results are identical, so the duplicate costs one extra check and never a
// wrong answer.
func (c *Cache) Verified(ctx context.Context, key Key, load Loader) (shadway.Mandate, error) {
	if e, ok := c.get(key); ok {
		c.hits.Add(1)
		return e.mandate, e.err
	}
	c.misses.Add(1)
	doc, err := load(ctx)
	if err != nil {
		return shadway.Mandate{}, err
	}
	e := c.verify(key, doc)
	c.put(e)
	return e.mandate, e.err
}

// Stats reports cumulative hits and misses, for metrics and tests.
func (c *Cache) Stats() (hits, misses int64) {
	return c.hits.Load(), c.misses.Load()
}

// Len reports how many keys are cached.
func (c *Cache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

func (c *Cache) verify(key Key, doc []byte) *entry {
	e := &entry{key: key}
	var m shadway.Mandate
	if err := json.Unmarshal(doc, &m); err != nil {
		e.err = fmt.Errorf("%w: decode: %v", ErrUnverified, err)
		return e
	}
	if err := m.Verify(c.verifier); err != nil {
		e.err = fmt.Errorf("%w: %v", ErrUnverified, err)
		return e
	}
	e.mandate = m
	return e
}

func (c *Cache) get(key Key) (*entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(el)
	e, ok := el.Value.(*entry)
	return e, ok
}

func (c *Cache) put(e *entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[e.key]; ok {
		// A concurrent miss already stored this key; the outcome is the same.
		c.order.MoveToFront(el)
		return
	}
	c.items[e.key] = c.order.PushFront(e)
	for c.order.Len() > c.size {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		if old, ok := oldest.Value.(*entry); ok {
			delete(c.items, old.key)
		}
	}
}
