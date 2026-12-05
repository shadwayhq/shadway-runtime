package smsbind

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

type reconcileFake struct {
	fakeInboundStore
	known []string
}

func (f *reconcileFake) MissingProviderMessageIDs(_ context.Context, ids []string) ([]string, error) {
	var out []string
	for _, id := range ids {
		if !slices.Contains(f.known, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

// TestReconcileRecoversOnlyLostTexts proves the reconciler records texts it
// never saw, skips ones it has, and tolerates records Telnyx no longer
// serves.
func TestReconcileRecoversOnlyLostTexts(t *testing.T) {
	var query string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v2/detail_records":
			query = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]string{{"uuid": "msg_seen"}, {"uuid": "msg_lost"}, {"uuid": "msg_gone"}},
				"meta": map[string]int{"total_pages": 1},
			})
		case r.URL.Path == "/v2/messages/msg_lost":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
				"id": "msg_lost", "direction": "inbound", "type": "SMS", "text": "Are you open Sunday?",
				"from":        map[string]string{"phone_number": "+14155552671"},
				"to":          []map[string]string{{"phone_number": "+14155550199"}},
				"received_at": "2026-09-26T10:00:00Z",
			}})
		case strings.HasPrefix(r.URL.Path, "/v2/messages/"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errors":[{"title":"not found"}]}`))
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
		}
	})
	store := &reconcileFake{known: []string{"msg_seen"}}
	now := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	r := &Reconciler{client: c, store: store, clock: fixedClock{now: now}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	n, err := r.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 || len(store.records) != 1 || store.records[0].ProviderMessageID != "msg_lost" ||
		store.records[0].Body != "Are you open Sunday?" || store.records[0].ContactAddress != "+14155552671" {
		t.Fatalf("recovered %d, records = %+v", n, store.records)
	}
	for _, want := range []string{"filter%5Bdirection%5D=inbound", "filter%5Brecord_type%5D=messaging", "2026-09-24T12%3A00%3A00Z", "2026-09-26T11%3A30%3A00Z"} {
		if !strings.Contains(query, want) {
			t.Errorf("query %q missing %q", query, want)
		}
	}
}
