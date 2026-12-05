package judge

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"
)

// Cached memoizes successful judgments by hash(model, request). The model alias
// is part of the key and the answering version is recorded on every judgment, so
// changing the configured model never serves an old verdict. Only successful
// answers are cached: a failure is retried on the next ask. The cache is bounded
// (LRU) and entries expire, so a model that improves is picked up.
type Cached struct {
	inner shadway.Judge
	model string
	size  int
	ttl   time.Duration
	now   func() time.Time

	mu    sync.Mutex
	order *list.List
	items map[string]*list.Element
}

type cacheEntry struct {
	key     string
	value   shadway.Judgment
	expires time.Time
}

var _ shadway.Judge = (*Cached)(nil)

// NewCached wraps inner. A non-positive size disables caching and returns
// inner unchanged.
func NewCached(inner shadway.Judge, model string, size int, ttl time.Duration, now func() time.Time) shadway.Judge {
	if inner == nil || size <= 0 {
		return inner
	}
	if now == nil {
		now = time.Now
	}
	return &Cached{inner: inner, model: model, size: size, ttl: ttl, now: now, order: list.New(), items: make(map[string]*list.Element, size)}
}

// CacheKey is the verdict cache key: the configured model and the exact
// request, questions included.
func CacheKey(model string, req shadway.JudgeRequest) string {
	raw, _ := json.Marshal(req) // a validated request always marshals
	sum := sha256.Sum256(append([]byte(model+"\x00"), raw...))
	return hex.EncodeToString(sum[:])
}

// Judge implements [shadway.Judge].
func (c *Cached) Judge(ctx context.Context, req shadway.JudgeRequest) (shadway.Judgment, error) {
	key := CacheKey(c.model, req)
	if j, ok := c.get(key); ok {
		return j, nil
	}
	j, err := c.inner.Judge(ctx, req)
	if err != nil {
		return j, err
	}
	c.put(key, j)
	return j, nil
}

func (c *Cached) get(key string) (shadway.Judgment, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return shadway.Judgment{}, false
	}
	e := entryOf(el)
	if c.ttl > 0 && !c.now().Before(e.expires) {
		c.order.Remove(el)
		delete(c.items, key)
		return shadway.Judgment{}, false
	}
	c.order.MoveToFront(el)
	return e.value, true
}

func (c *Cached) put(key string, j shadway.Judgment) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.order.Remove(el)
	}
	c.items[key] = c.order.PushFront(&cacheEntry{key: key, value: j, expires: c.now().Add(c.ttl)})
	for c.order.Len() > c.size {
		oldest := c.order.Back()
		c.order.Remove(oldest)
		delete(c.items, entryOf(oldest).key)
	}
}

// entryOf reads a list element's entry. Only *cacheEntry values are stored, so
// the zero entry is unreachable; it expires immediately if it ever appears.
func entryOf(el *list.Element) *cacheEntry {
	if e, ok := el.Value.(*cacheEntry); ok {
		return e
	}
	return &cacheEntry{}
}
