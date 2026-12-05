package phone_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/phone"
)

func TestGetCallPreservesExactBundledCost(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v2/get-call/call_1" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"call_id":"call_1","call_status":"ended",` +
			`"start_timestamp":1787227200000,"end_timestamp":1787227260123,` +
			`"duration_ms":60123,"call_cost":{"combined_cost":3.446600000125,` +
			`"product_costs":[{"product":"voice_engine","cost":2.0}]}}`))
	}))
	t.Cleanup(srv.Close)
	p, err := phone.New(phone.Config{
		APIKey: "test", BaseURL: srv.URL, Store: newMemStore(),
		Clock: memClock{now: time.Now()},
	})
	if err != nil {
		t.Fatal(err)
	}
	call, err := p.LiveControl().GetCall(context.Background(), "call_1")
	if err != nil {
		t.Fatal(err)
	}
	if call.StartTimestamp == nil || *call.StartTimestamp != 1787227200000 ||
		call.EndTimestamp == nil || *call.EndTimestamp != 1787227260123 ||
		call.DurationMs == nil || *call.DurationMs != 60123 ||
		call.ProviderCostCents == nil || *call.ProviderCostCents != "3.446600000125" {
		t.Fatalf("final call=%+v", call)
	}
}
