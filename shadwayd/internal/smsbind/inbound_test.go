package smsbind

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

type fakeInboundStore struct {
	records  []storage.InboundRecord
	statuses map[string]string
	err      error
}

func (f *fakeInboundStore) RecordInbound(_ context.Context, rec storage.InboundRecord) (storage.InboundResult, error) {
	if f.err != nil {
		return storage.InboundResult{}, f.err
	}
	f.records = append(f.records, rec)
	return storage.InboundResult{}, nil
}

func (f *fakeInboundStore) SetDeliveryStatus(_ context.Context, id, status string) error {
	if f.statuses == nil {
		f.statuses = map[string]string{}
	}
	f.statuses[id] = status
	return f.err
}

type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time { return c.now }

const inboundBody = `{"data":{"event_type":"message.received","id":"evt_1","payload":{"id":"msg_1","type":"SMS",
	"text":"Is Tuesday ok?","parts":1,"from":{"phone_number":"(415) 555-2671"},
	"to":[{"phone_number":"+14155550199"}],"received_at":"2026-09-26T12:00:00Z"}}}`

func serveWebhook(t *testing.T, store inboundStore, body string, sign bool) int {
	t.Helper()
	v, key := newTestVerifier(t)
	now := time.Date(2026, 9, 26, 12, 0, 1, 0, time.UTC)
	h, err := NewWebhookHandler(v, store, fixedClock{now: now}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/ingress/sms", strings.NewReader(body))
	if sign {
		req.Header = SignWebhook(key, []byte(body), now)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestWebhookRecordsInboundCanonically(t *testing.T) {
	store := &fakeInboundStore{}
	if code := serveWebhook(t, store, inboundBody, true); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if len(store.records) != 1 {
		t.Fatalf("recorded %d messages, want 1", len(store.records))
	}
	got := store.records[0]
	if got.ContactAddress != "+14155552671" || got.WorkspaceAddress != "+14155550199" || got.Body != "Is Tuesday ok?" {
		t.Errorf("record = %+v", got)
	}
	if want := time.Date(2026, 9, 26, 12, 0, 1, 0, time.UTC).Add(BurstWindow); !got.RouteAt.Equal(want) {
		t.Errorf("route at %v, want %v", got.RouteAt, want)
	}
}

func TestWebhookStatusContract(t *testing.T) {
	cases := map[string]struct {
		store *fakeInboundStore
		body  string
		sign  bool
		want  int
	}{
		"unsigned":        {store: &fakeInboundStore{}, body: inboundBody, want: http.StatusUnauthorized},
		"malformed":       {store: &fakeInboundStore{}, body: `{"data":{}}`, sign: true, want: http.StatusBadRequest},
		"storage failure": {store: &fakeInboundStore{err: errors.New("db down")}, body: inboundBody, sign: true, want: http.StatusServiceUnavailable},
		"unowned number":  {store: &fakeInboundStore{err: storage.ErrNotFound}, body: inboundBody, sign: true, want: http.StatusOK},
		"ignored event":   {store: &fakeInboundStore{}, body: `{"data":{"event_type":"message.sent","id":"evt_2","payload":{}}}`, sign: true, want: http.StatusOK},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := serveWebhook(t, tc.store, tc.body, tc.sign); got != tc.want {
				t.Errorf("status = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestWebhookRecordsDeliveryStatus(t *testing.T) {
	store := &fakeInboundStore{}
	body := `{"data":{"event_type":"message.finalized","id":"evt_3","payload":{"id":"msg_9","to":[{"phone_number":"+1","status":"delivered"}]}}}`
	if code := serveWebhook(t, store, body, true); code != http.StatusOK {
		t.Fatalf("status = %d", code)
	}
	if store.statuses["msg_9"] != "delivered" {
		t.Errorf("statuses = %v", store.statuses)
	}
}
