package smsbind

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/sms"
)

const (
	// reconcileInterval is how often the reconciler looks for lost texts.
	reconcileInterval = time.Hour
	// reconcileWindow is how far back it looks. Telnyx keeps message text
	// for ten days; two days covers any outage the webhook retries missed
	// with room to spare.
	reconcileWindow = 48 * time.Hour
	// reconcileSettle skips the newest texts, whose webhooks may still be in
	// Telnyx's retry schedule.
	reconcileSettle = 30 * time.Minute
	// reconcileMaxPages bounds one pass. A backlog larger than this drains
	// over later passes rather than in one burst of API calls.
	reconcileMaxPages = 20
	detailPageSize    = 50
)

// reconcileStore is what the reconciler reads and writes.
type reconcileStore interface {
	inboundStore
	MissingProviderMessageIDs(ctx context.Context, ids []string) ([]string, error)
}

// Reconciler recovers inbound texts whose webhooks Telnyx gave up on. It
// lists recent inbound message records, finds the ones never recorded, and
// fetches and records each through the same path the webhook uses, so a
// recovered text routes like any other. Recording is idempotent on the
// vendor message id, so a text the webhook delivers late is never doubled.
type Reconciler struct {
	client *telnyxClient
	store  reconcileStore
	clock  shadway.Clock
	log    *slog.Logger

	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

// NewReconciler builds a stopped reconciler over the binding's Telnyx client.
func (b *Binding) NewReconciler(store reconcileStore, clock shadway.Clock, log *slog.Logger) *Reconciler {
	return &Reconciler{client: b.client, store: store, clock: clock, log: log, done: make(chan struct{})}
}

// Start runs a pass every reconcileInterval until Stop. Safe to call twice.
func (r *Reconciler) Start() {
	r.once.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		r.cancel = cancel
		go r.loop(ctx)
	})
}

// Stop cancels the loop and waits for a pass in progress to end.
func (r *Reconciler) Stop() {
	if r.cancel == nil {
		return
	}
	r.cancel()
	<-r.done
}

func (r *Reconciler) loop(ctx context.Context) {
	defer close(r.done)
	ticker := time.NewTicker(reconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if n, err := r.RunOnce(ctx); err != nil {
				if ctx.Err() == nil {
					r.log.Warn("sms: reconcile", "recovered", n, "err", err)
				}
			} else if n > 0 {
				r.log.Info("sms: reconcile recovered texts", "recovered", n)
			}
		}
	}
}

// RunOnce reconciles one window and reports how many texts it recovered.
func (r *Reconciler) RunOnce(ctx context.Context) (int, error) {
	now := r.clock.Now().UTC()
	from, to := now.Add(-reconcileWindow), now.Add(-reconcileSettle)
	recovered := 0
	for page := 1; page <= reconcileMaxPages; page++ {
		ids, pages, err := r.client.listInboundRecords(ctx, from, to, page)
		if err != nil {
			return recovered, err
		}
		missing, err := r.store.MissingProviderMessageIDs(ctx, ids)
		if err != nil {
			return recovered, err
		}
		for _, id := range missing {
			msg, err := r.client.getInboundMessage(ctx, id)
			if errors.Is(err, errMessageGone) {
				// Past Telnyx's retention, or not a message id at all.
				continue
			}
			if err != nil {
				return recovered, err
			}
			ok, err := recordInbound(ctx, r.store, r.log, msg, now)
			if err != nil {
				return recovered, err
			}
			if ok {
				recovered++
			}
		}
		if page >= pages {
			break
		}
	}
	return recovered, nil
}

// errMessageGone means Telnyx no longer has a message (or never did).
var errMessageGone = errors.New("smsbind: message not available")

// listInboundRecords returns one page of inbound message ids received in
// [from, to), and the total page count.
func (c *telnyxClient) listInboundRecords(ctx context.Context, from, to time.Time, page int) ([]string, int, error) {
	q := url.Values{}
	q.Set("filter[record_type]", "messaging")
	q.Set("filter[direction]", "inbound")
	q.Set("filter[created_at][gte]", from.Format(time.RFC3339))
	q.Set("filter[created_at][lt]", to.Format(time.RFC3339))
	q.Set("sort", "created_at")
	q.Set("page[number]", strconv.Itoa(page))
	q.Set("page[size]", strconv.Itoa(detailPageSize))
	var out struct {
		Data []struct {
			UUID string `json:"uuid"`
		} `json:"data"`
		Meta struct {
			TotalPages int `json:"total_pages"`
		} `json:"meta"`
	}
	if err := c.do(ctx, http.MethodGet, "/v2/detail_records?"+q.Encode(), nil, &out); err != nil {
		return nil, 0, err
	}
	ids := make([]string, 0, len(out.Data))
	for _, d := range out.Data {
		if d.UUID != "" {
			ids = append(ids, d.UUID)
		}
	}
	return ids, out.Meta.TotalPages, nil
}

// getInboundMessage fetches one received message with its text and media.
// Telnyx serves it for ten days after receipt.
func (c *telnyxClient) getInboundMessage(ctx context.Context, id string) (sms.InboundMessage, error) {
	var out struct {
		Data messageRecord `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/v2/messages/"+url.PathEscape(id), nil, &out); err != nil {
		var status *statusError
		if errors.As(err, &status) && (status.code == http.StatusNotFound || status.code == http.StatusGone) {
			return sms.InboundMessage{}, errMessageGone
		}
		return sms.InboundMessage{}, err
	}
	if out.Data.Direction != "" && out.Data.Direction != "inbound" {
		return sms.InboundMessage{}, errMessageGone
	}
	return out.Data.inbound(time.Time{})
}
