package connectors

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// Poller is implemented by connectors with triggers. Every trigger polls:
// poll triggers on their interval, webhook triggers as the backstop and when
// a webhook nudges them.
type Poller interface {
	// Poll returns the changes since cursor and the cursor to resume from.
	// An empty cursor establishes a baseline: it returns the current cursor
	// and no events, so a new trigger does not fire for history.
	Poll(ctx context.Context, conn Connection, w Watch, cursor string) (PollResult, error)
}

// Watch is one watched trigger: its key and the parameters that say what to
// watch (which table, folder or calendar).
type Watch struct {
	Trigger string            `json:"trigger"`
	Params  map[string]string `json:"params,omitempty"`
}

// PollResult is one poll's changes.
type PollResult struct {
	Events []TriggerEvent
	Cursor string
	// More reports that the cursor has not caught up; poll again now.
	More bool
}

// TriggerEvent is one change. Key is stable across redeliveries of the same
// change and differs between changes, so it is the dedupe key.
type TriggerEvent struct {
	Trigger string         `json:"trigger"`
	ItemID  string         `json:"item_id"`
	Key     string         `json:"key"`
	Data    map[string]any `json:"data,omitempty"`
}

// Subscriber is implemented by connectors whose triggers can be pushed.
// A delivery only nudges the trigger's poll; the poll is what yields events,
// so a missed or duplicated delivery changes nothing but latency.
type Subscriber interface {
	Subscribe(ctx context.Context, conn Connection, w Watch, target WebhookTarget) (Subscription, error)
	Renew(ctx context.Context, conn Connection, sub Subscription, until time.Time) (Subscription, error)
	Unsubscribe(ctx context.Context, conn Connection, sub Subscription) error
	// Accept authenticates one delivery against the subscription's secret
	// and says how to answer it. It must verify before it parses.
	Accept(sub Subscription, secret string, d Delivery) (Acceptance, error)
}

// WebhookTarget is where and how a vendor should deliver.
type WebhookTarget struct {
	// ID is our subscription id; some vendors echo it back (channel id).
	ID string
	// URL is the public, unguessable delivery URL.
	URL string
	// Secret is the shared value the vendor echoes (clientState, channel
	// token). It is derived, never stored in plain text.
	Secret string
	// Until is when the subscription should expire.
	Until time.Time
}

// Subscription is a vendor-side subscription as we track it.
type Subscription struct {
	ID          string        `json:"id"`
	Trigger     string        `json:"trigger"`
	VendorID    string        `json:"vendor_id"`
	ResourceID  string        `json:"resource_id,omitempty"`
	Resource    string        `json:"resource,omitempty"`
	ExpiresAt   time.Time     `json:"expires_at"`
	RenewBefore time.Duration `json:"-"`
}

// Delivery is one inbound webhook request.
type Delivery struct {
	Header http.Header
	Query  url.Values
	Body   []byte
}

// Acceptance says how to answer a delivery. Nudge asks for an immediate poll.
type Acceptance struct {
	Status      int
	ContentType string
	Body        []byte
	Nudge       bool
}

// Tester is implemented by connectors that can probe a connection live.
type Tester interface {
	Test(ctx context.Context, conn Connection) (TestResult, error)
}

// TestResult is a connection test. Missing lists permissions the connection
// lacks, in plain language; Account is who the connection acts as.
type TestResult struct {
	OK      bool                `json:"ok"`
	Account string              `json:"account,omitempty"`
	Message string              `json:"message"`
	Missing []MissingPermission `json:"missing,omitempty"`
}

// MissingPermission is one permission the connection needs and lacks.
type MissingPermission struct {
	Scope   string `json:"scope"`
	Purpose string `json:"purpose"`
}
