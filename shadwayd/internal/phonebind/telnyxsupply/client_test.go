package telnyxsupply_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/phonebind/telnyxsupply"
)

// fakeTelnyx is a minimal Telnyx v2 backend: search returns one number, orders
// activate immediately unless held pending, owned numbers list by digits.
type fakeTelnyx struct {
	t            *testing.T
	pendingOrder bool
	garbledOrder bool              // the order is accepted but its body does not decode
	owned        map[string]string // e164 -> id
	lastOrder    map[string]any
}

func (f *fakeTelnyx) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v2/available_phone_numbers", func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("filter[country_code]"); got != "US" {
			f.t.Errorf("country_code = %q, want US", got)
		}
		if got := r.URL.Query()["filter[features][]"]; len(got) != 2 {
			f.t.Errorf("features = %v, want voice and sms", got)
		}
		writeJSON(w, map[string]any{"data": []map[string]string{{"phone_number": "+14155550100"}}})
	})
	mux.HandleFunc("POST /v2/number_orders", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&f.lastOrder)
		if !f.pendingOrder {
			f.owned["+14155550100"] = "pnid_1"
		}
		if f.garbledOrder {
			_, _ = w.Write([]byte("not json"))
			return
		}
		writeJSON(w, map[string]any{"data": map[string]string{"id": "order_1", "status": "pending"}})
	})
	mux.HandleFunc("GET /v2/phone_numbers", func(w http.ResponseWriter, r *http.Request) {
		filter := r.URL.Query().Get("filter[phone_number]")
		var data []map[string]string
		for e164, id := range f.owned {
			// Telnyx matches digits only; a "+" in the filter returns nothing.
			if filter == e164[1:] {
				data = append(data, map[string]string{"id": id, "phone_number": e164})
			}
		}
		writeJSON(w, map[string]any{"data": data})
	})
	mux.HandleFunc("DELETE /v2/phone_numbers/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != "pnid_1" {
			w.WriteHeader(http.StatusNotFound)
			writeJSON(w, map[string]any{"errors": []map[string]string{{"title": "Not Found"}}})
			return
		}
		writeJSON(w, map[string]any{"data": map[string]string{}})
	})
	return mux
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func newClient(t *testing.T, f *fakeTelnyx) *telnyxsupply.Client {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	c, err := telnyxsupply.New(telnyxsupply.Config{
		APIKey: "key", ConnectionID: "conn_1", MessagingProfileID: "mp_1", BaseURL: srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestPurchaseAttachesConnectionAndAdoptsActivatedNumber(t *testing.T) {
	f := &fakeTelnyx{t: t, owned: map[string]string{}}
	c := newClient(t, f)

	nums, err := c.Search(context.Background(), "", "415")
	if err != nil || len(nums) != 1 {
		t.Fatalf("search: %v %v", nums, err)
	}
	got, err := c.Purchase(context.Background(), "+14155550100")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "pnid_1" {
		t.Errorf("purchased id = %q, want the account phone-number id", got.ID)
	}
	if f.lastOrder["connection_id"] != "conn_1" || f.lastOrder["messaging_profile_id"] != "mp_1" {
		t.Errorf("order must attach voice and messaging in the same call: %v", f.lastOrder)
	}
}

func TestPurchaseStillActivatingReportsOrderPending(t *testing.T) {
	f := &fakeTelnyx{t: t, pendingOrder: true, owned: map[string]string{}}
	c := newClient(t, f)
	got, err := c.Purchase(context.Background(), "+14155550100")
	if !errors.Is(err, telnyxsupply.ErrOrderPending) {
		t.Fatalf("err = %v, want ErrOrderPending", err)
	}
	if got.OrderID != "order_1" || got.ID != "" {
		t.Fatalf("purchased = %+v, want the order id and no number id", got)
	}
}

// An accepted order is never reported as a failure, even when its body does not
// decode: the caller would retry and order the number a second time.
func TestPurchaseAcceptedOrderWithUnreadableBodyStillReportsPending(t *testing.T) {
	f := &fakeTelnyx{t: t, pendingOrder: true, garbledOrder: true, owned: map[string]string{}}
	c := newClient(t, f)
	_, err := c.Purchase(context.Background(), "+14155550100")
	if !errors.Is(err, telnyxsupply.ErrOrderPending) {
		t.Fatalf("err = %v, want ErrOrderPending", err)
	}
}

func TestFindOwnedMatchesExactE164Only(t *testing.T) {
	f := &fakeTelnyx{t: t, owned: map[string]string{"+14155550100": "pnid_1"}}
	c := newClient(t, f)
	got, err := c.FindOwnedByE164(context.Background(), "+14155550100")
	if err != nil || got.ID != "pnid_1" {
		t.Fatalf("owned = %+v err = %v", got, err)
	}
	missing, err := c.FindOwnedByE164(context.Background(), "+14155550999")
	if err != nil || missing.ID != "" {
		t.Fatalf("missing = %+v err = %v, want empty id", missing, err)
	}
}

func TestReleaseTreatsNotFoundAsSuccess(t *testing.T) {
	f := &fakeTelnyx{t: t, owned: map[string]string{"+14155550100": "pnid_1"}}
	c := newClient(t, f)
	if err := c.Release(context.Background(), "pnid_1"); err != nil {
		t.Fatal(err)
	}
	if err := c.Release(context.Background(), "pnid_gone"); err != nil {
		t.Fatalf("a 404 release must succeed, got %v", err)
	}
}
