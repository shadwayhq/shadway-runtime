package smsbind

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/sms"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipients"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// maxWebhookBodyBytes bounds a delivery before it is read. Telnyx messaging
// events are a few kilobytes; MMS media arrive as URLs, not bytes.
const maxWebhookBodyBytes = 256 << 10

// BurstWindow is how long a new inbound message waits before the router may
// pick it up. People split one thought across several texts; the delay lets
// the router hand them to a job as one batch rather than one job per text.
const BurstWindow = 8 * time.Second

// inboundStore is the storage the webhook edge writes through.
type inboundStore interface {
	RecordInbound(context.Context, storage.InboundRecord) (storage.InboundResult, error)
	SetDeliveryStatus(context.Context, string, string) error
}

// WebhookHandler serves POST /ingress/sms. It only verifies and records: the
// delivery is committed with its routing job in one transaction and answered
// at once, because Telnyx retries anything slower than two seconds and
// routing (reopening or starting a job) can take longer than that.
type WebhookHandler struct {
	verifier *Verifier
	store    inboundStore
	clock    shadway.Clock
	log      *slog.Logger
}

var _ http.Handler = (*WebhookHandler)(nil)

// NewWebhookHandler builds the edge. All arguments are required.
func NewWebhookHandler(verifier *Verifier, store inboundStore, clock shadway.Clock, log *slog.Logger) (*WebhookHandler, error) {
	if verifier == nil || store == nil || clock == nil || log == nil {
		return nil, errors.New("smsbind: webhook handler needs a verifier, store, clock, and logger")
	}
	return &WebhookHandler{verifier: verifier, store: store, clock: clock, log: log}, nil
}

// ServeHTTP maps one delivery to a status. A bad signature or body is 4xx, so
// Telnyx stops; a storage failure is 503, so it redelivers; everything
// authentic, including messages we cannot place, is 200.
func (h *WebhookHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	now := h.clock.Now()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxWebhookBodyBytes))
	if err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if err := h.verifier.Verify(r.Header, body, now); err != nil {
		h.log.Warn("sms: reject webhook", "err", err)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	hook, err := ParseWebhook(body)
	if err != nil {
		h.log.Warn("sms: malformed webhook", "err", err)
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	switch hook.Kind {
	case WebhookInbound:
		err = h.recordInbound(r.Context(), hook.Inbound, now)
	case WebhookDelivery:
		err = h.store.SetDeliveryStatus(r.Context(), hook.Delivery.ID, hook.Delivery.Status)
	}
	if err != nil {
		h.log.Error("sms: record webhook", "event", hook.EventID, "err", err)
		http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (h *WebhookHandler) recordInbound(ctx context.Context, msg sms.InboundMessage, now time.Time) error {
	_, err := recordInbound(ctx, h.store, h.log, msg, now)
	return err
}

// recordInbound stores one verified inbound message and queues it for
// routing. The webhook edge and the reconciler share it, so a message
// recovered after Telnyx gave up on its webhook is recorded identically.
// recorded is false for a duplicate or a message no workspace can own.
func recordInbound(ctx context.Context, store inboundStore, log *slog.Logger, msg sms.InboundMessage, now time.Time) (bool, error) {
	to, err := recipients.CanonicalDestination("phone", msg.To)
	if err != nil {
		log.Warn("sms: inbound to a non-US number", "message", msg.ID)
		return false, nil
	}
	// A short code or foreign sender has no canonical US form. It is still
	// recorded under its raw address so the thread is complete; routing
	// declines to auto-answer it.
	from, err := recipients.CanonicalDestination("phone", msg.From)
	if err != nil {
		from = msg.From
	}
	media, err := json.Marshal(mediaRecords(msg.Media))
	if err != nil {
		return false, err
	}
	res, err := store.RecordInbound(ctx, storage.InboundRecord{
		ProviderMessageID: msg.ID, WorkspaceAddress: to, ContactAddress: from,
		Body: msg.Body, Media: media, Parts: msg.Parts, Keyword: string(msg.Keyword), GroupThread: len(msg.CC) > 0,
		OccurredAt: msg.ReceivedAt, RouteAt: now.Add(BurstWindow),
	})
	if errors.Is(err, storage.ErrNotFound) {
		// Authentic, but to a number no workspace holds (released, or never
		// ours). Nothing can own it; acknowledge so Telnyx stops.
		log.Warn("sms: inbound to an unowned number", "message", msg.ID)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if res.Duplicate {
		log.Info("sms: duplicate inbound", "message", msg.ID)
		return false, nil
	}
	return true, nil
}

type mediaRecord struct {
	URL         string `json:"url"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
}

func mediaRecords(media []sms.Media) []mediaRecord {
	out := make([]mediaRecord, 0, len(media))
	for _, m := range media {
		out = append(out, mediaRecord{URL: m.URL, ContentType: m.ContentType, Size: m.Size, SHA256: m.SHA256})
	}
	return out
}
