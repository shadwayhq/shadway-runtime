package sse

import (
	"net/http"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/apierror"
)

// streamRetryAfter is the backoff a refused stream is told to wait. Streams are
// long-lived, so a short retry lets a client reconnect as soon as another closes
// without hammering the handshake.
const streamRetryAfter = 5 * time.Second

// writeStreamAtCapacity refuses a stream that would exceed a connection cap,
// using the same rate_limited envelope and Retry-After a client already handles.
func writeStreamAtCapacity(w http.ResponseWriter, r *http.Request) {
	apierror.Write(w, r, apierror.New(apierror.CodeRateLimited,
		"Too many open event streams. Close one and reconnect.").WithRetryAfter(streamRetryAfter))
}

// connLimits caps how many event streams may be open at once, per organization,
// per API key, and per instance. A zero on any dimension means that dimension is
// unlimited. These are SOFT, per-instance caps: they exist so one tenant (or one
// runaway client) cannot exhaust an instance's connection budget and starve
// everyone else, not to enforce a contractual number.
type connLimits struct {
	PerOrg int
	PerKey int
	Total  int
}

// connLimiter tracks live stream counts and admits or refuses a new one. A stream
// is long-lived, so the count is what matters, not a rate: acquire on handshake,
// release when the handler returns.
type connLimiter struct {
	limits connLimits

	mu     sync.Mutex
	total  int
	perOrg map[string]int
	perKey map[string]int
}

func newConnLimiter(limits connLimits) *connLimiter {
	return &connLimiter{
		limits: limits,
		perOrg: make(map[string]int),
		perKey: make(map[string]int),
	}
}

// acquire admits one stream for (orgID, keyID) or refuses it. On admission it
// returns a release the handler must defer; release is idempotent, so a double
// call cannot drive a counter negative. The most specific full dimension decides,
// so a per-key flood is refused before it can eat the org's or the instance's
// budget.
func (c *connLimiter) acquire(orgID, keyID string) (release func(), ok bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.limits.Total > 0 && c.total >= c.limits.Total {
		return nil, false
	}
	if c.limits.PerOrg > 0 && c.perOrg[orgID] >= c.limits.PerOrg {
		return nil, false
	}
	if c.limits.PerKey > 0 && c.perKey[keyID] >= c.limits.PerKey {
		return nil, false
	}

	c.total++
	c.perOrg[orgID]++
	c.perKey[keyID]++

	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.total--
			if c.perOrg[orgID]--; c.perOrg[orgID] <= 0 {
				delete(c.perOrg, orgID)
			}
			if c.perKey[keyID]--; c.perKey[keyID] <= 0 {
				delete(c.perKey, keyID)
			}
		})
	}, true
}
