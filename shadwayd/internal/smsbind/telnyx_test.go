package smsbind

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/sms"
)

func newTestClient(t *testing.T, handler http.HandlerFunc) *telnyxClient {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c, err := newTelnyxClient(Config{TelnyxAPIKey: "key", MessagingProfileID: "mp_1", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSendUsesSealedSenderIdentity(t *testing.T) {
	cases := map[string]struct {
		credRef  string
		wantFrom string
	}{
		"credential ref": {credRef: "+15550002", wantFrom: "+15550002"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var got map[string]string
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewDecoder(r.Body).Decode(&got)
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
					"id": "message_1", "type": "SMS", "from": map[string]string{"phone_number": tc.credRef},
					"to":    []map[string]string{{"status": "queued", "phone_number": "+15550100"}},
					"parts": 2, "cost": map[string]string{"amount": "0.005100001", "currency": "USD"},
				}})
			})
			message, err := c.Send(context.Background(), shadway.Credentials{Ref: tc.credRef},
				sms.SendRequest{To: "+15550100", Body: "hi", IdempotencyKey: "k"})
			if err != nil {
				t.Fatal(err)
			}
			if got["from"] != tc.wantFrom || got["messaging_profile_id"] != "" || got["type"] != "SMS" {
				t.Errorf("from=%q profile=%q, want %q and no profile", got["from"], got["messaging_profile_id"], tc.wantFrom)
			}
			if message.ID != "message_1" || message.Status != "queued" || message.Type != "SMS" || message.From != tc.credRef || message.To != "+15550100" || message.Parts != 2 || message.CostNanoUSD == nil || *message.CostNanoUSD != 5_100_001 {
				t.Errorf("message = %+v", message)
			}
		})
	}
}

func TestTelnyxUnknownCostStaysUnknown(t *testing.T) {
	cases := []struct {
		name string
		cost map[string]string
	}{
		{name: "missing"},
		{name: "different currency", cost: map[string]string{"amount": "0.01", "currency": "EUR"}},
		{name: "fractional nanodollar", cost: map[string]string{"amount": "0.0000000001", "currency": "USD"}},
		{name: "negative", cost: map[string]string{"amount": "-0.01", "currency": "USD"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := messagePayload{ID: "message"}
			if tc.cost != nil {
				encoded, err := json.Marshal(map[string]any{"id": "message", "cost": tc.cost})
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(encoded, &payload); err != nil {
					t.Fatal(err)
				}
			}
			if message := payload.message(); message.CostNanoUSD != nil {
				t.Fatalf("unknown cost was recorded as known: %+v", message)
			}
		})
	}
}

func TestSendWithNoIdentityFailsClosed(t *testing.T) {
	c := newTestClient(t, func(http.ResponseWriter, *http.Request) {
		t.Fatal("unbound SMS sender reached Telnyx despite configured profile")
	})
	if _, err := c.Send(context.Background(), shadway.Credentials{}, sms.SendRequest{To: "+15550100", Body: "hi"}); err == nil {
		t.Fatal("send with no tenant-bound from number must fail before any request")
	}
}

func TestOwnershipOTPUsesDedicatedPlatformSender(t *testing.T) {
	var body map[string]string
	client := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"id": "verification-1", "type": "SMS", "parts": 1,
		}})
	})
	binding := &Binding{client: client}
	if err := binding.SendOwnershipOTP(context.Background(), "+14155550000", "+14155552671", "123456", "proof-1"); err != nil {
		t.Fatal(err)
	}
	if body["from"] != "+14155550000" || body["to"] != "+14155552671" || body["type"] != "SMS" || body["messaging_profile_id"] != "" {
		t.Fatalf("verification routing=%v", body)
	}
}

func TestGetMessageReadsRecipientStatus(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/messages/message_1" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{
			"id": "message_1", "type": "SMS", "parts": 2,
			"from": map[string]string{"phone_number": "+14155550000"},
			"to":   []map[string]string{{"status": "delivered", "phone_number": "+14155552671"}},
		}})
	})
	message, err := c.GetMessage(context.Background(), shadway.Credentials{}, "message_1")
	if err != nil || message.Status != "delivered" || message.Type != "SMS" || message.Parts != 2 || message.From != "+14155550000" || message.To != "+14155552671" {
		t.Fatalf("message = %+v err = %v", message, err)
	}
}

func TestSendSurfacesTelnyxErrorDetail(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{
			{"title": "Unprocessable Entity", "detail": "to is invalid"},
		}})
	})
	_, err := c.Send(context.Background(), shadway.Credentials{Ref: "+15550002"},
		sms.SendRequest{To: "bogus", Body: "hi"})
	if err == nil || !strings.Contains(err.Error(), "to is invalid") {
		t.Fatalf("err = %v, want the vendor detail carried", err)
	}
}

func TestTelnyxBlockRuleIsOptOut(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":[{"code":"40300","title":"Blocked due to STOP message","detail":"existing block rule"}]}`))
	})
	_, err := c.Send(context.Background(), shadway.Credentials{Ref: "+15550002"}, sms.SendRequest{To: "+15550100", Body: "hi"})
	if !errors.Is(err, sms.ErrRecipientOptedOut) {
		t.Fatalf("err = %v, want ErrRecipientOptedOut", err)
	}
}
