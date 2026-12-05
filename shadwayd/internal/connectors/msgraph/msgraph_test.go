package msgraph_test

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/msgraph"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/msgraph/graphtest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/webhook"
)

type bearer struct{ base http.RoundTripper }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+graphtest.Token)
	return b.base.RoundTrip(r)
}

func client(g *graphtest.Server) connectors.Connection {
	return connectors.Connection{ID: "c1", HTTP: &http.Client{Transport: bearer{base: g.Client().Transport}}}
}

func TestAcceptHandshakeAndClientState(t *testing.T) {
	sub := connectors.Subscription{VendorID: "sub-9"}
	cases := []struct {
		name       string
		d          connectors.Delivery
		wantErr    bool
		wantStatus int
		wantBody   string
		wantNudge  bool
	}{
		{name: "validation handshake", d: connectors.Delivery{Query: url.Values{"validationToken": {"tok 123"}}}, wantStatus: 200, wantBody: "tok 123"},
		{name: "valid notification", d: connectors.Delivery{Body: []byte(`{"value":[{"subscriptionId":"sub-9","clientState":"s3cret","changeType":"updated"}]}`)}, wantStatus: 202, wantNudge: true},
		{name: "wrong client state", d: connectors.Delivery{Body: []byte(`{"value":[{"subscriptionId":"sub-9","clientState":"nope"}]}`)}, wantErr: true},
		{name: "one bad item poisons the batch", d: connectors.Delivery{Body: []byte(`{"value":[{"subscriptionId":"sub-9","clientState":"s3cret"},{"subscriptionId":"sub-9","clientState":"x"}]}`)}, wantErr: true},
		{name: "other subscription", d: connectors.Delivery{Body: []byte(`{"value":[{"subscriptionId":"sub-1","clientState":"s3cret"}]}`)}, wantErr: true},
		{name: "empty", d: connectors.Delivery{}, wantErr: true},
		{name: "garbage", d: connectors.Delivery{Body: []byte(`not json`)}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			acc, err := msgraph.Accept(sub, "s3cret", tc.d)
			if tc.wantErr {
				if err != webhook.ErrUnverified {
					t.Fatalf("err = %v, want unverified", err)
				}
				return
			}
			if err != nil || acc.Status != tc.wantStatus || string(acc.Body) != tc.wantBody || acc.Nudge != tc.wantNudge {
				t.Fatalf("acc = %+v err = %v", acc, err)
			}
		})
	}
}

func TestSubscriptionLifecycle(t *testing.T) {
	g := graphtest.New(t)
	c := msgraph.Client(msgraph.Options{BaseURL: g.BaseURL()}, client(g))
	until := time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC)
	sub, err := msgraph.Subscribe(context.Background(), c, "new_message", "me/mailFolders('inbox')/messages", "created",
		connectors.WebhookTarget{ID: "cnw_1", URL: "https://api.test/ingress/connectors/hook_1", Secret: "s3cret", Until: until})
	if err != nil || sub.VendorID == "" || !sub.ExpiresAt.Equal(until) || sub.ID != "cnw_1" {
		t.Fatalf("subscribe: %+v %v", sub, err)
	}
	stored := g.Subscriptions()[sub.VendorID]
	if stored["clientState"] != "s3cret" || stored["lifecycleNotificationUrl"] != "https://api.test/ingress/connectors/hook_1" {
		t.Fatalf("stored subscription = %v", stored)
	}
	renewed, err := msgraph.Renew(context.Background(), c, sub, until.Add(48*time.Hour))
	if err != nil || !renewed.ExpiresAt.Equal(until.Add(48*time.Hour)) || renewed.VendorID != sub.VendorID {
		t.Fatalf("renew: %+v %v", renewed, err)
	}
	if err := msgraph.Unsubscribe(context.Background(), c, sub); err != nil {
		t.Fatal(err)
	}
	if _, err := msgraph.Renew(context.Background(), c, sub, until); connectors.CodeOf(err) != connectors.CodeNotFound {
		t.Fatalf("renewing a deleted subscription must be not_found so it is recreated: %v", err)
	}
	if err := msgraph.Unsubscribe(context.Background(), c, sub); err != nil {
		t.Fatalf("unsubscribing twice is fine: %v", err)
	}
}

func TestMapError(t *testing.T) {
	cases := []struct {
		body string
		want connectors.Code
	}{
		{`{"error":{"code":"itemNotFound","message":"x"}}`, connectors.CodeNotFound},
		{`{"error":{"code":"nameAlreadyExists"}}`, connectors.CodeRejected},
		{`{"error":{"code":"Authorization_RequestDenied"}}`, connectors.CodeRejected},
		{`{"error":{"code":"InvalidArgument"}}`, connectors.CodeBadInput},
		{`{"error":{"code":"activityLimitReached"}}`, connectors.CodeUnavailable},
	}
	for _, tc := range cases {
		if got := msgraph.MapError(400, nil, []byte(tc.body)); got == nil || got.Code != tc.want {
			t.Errorf("%s → %v, want %s", tc.body, got, tc.want)
		}
	}
	if msgraph.MapError(500, nil, []byte(`<html>`)) != nil {
		t.Error("a non-Graph body falls back to the status mapping")
	}
}

func TestDeltaPollBaselineThenChanges(t *testing.T) {
	g := graphtest.New(t)
	c := msgraph.Client(msgraph.Options{BaseURL: g.BaseURL()}, client(g))
	ctx := context.Background()
	items, cursor, more, err := msgraph.DeltaPoll(ctx, c, "/me/mailFolders/inbox/messages/delta", "")
	if err != nil || len(items) != 0 || more || cursor == "" {
		t.Fatalf("baseline: %d %q %v %v", len(items), cursor, more, err)
	}
	g.AddInboxMessage("PO 1001")
	items, next, _, err := msgraph.DeltaPoll(ctx, c, "/me/mailFolders/inbox/messages/delta", cursor)
	if err != nil || len(items) != 1 || next == cursor {
		t.Fatalf("changes: %d %v", len(items), err)
	}
	items, _, _, _ = msgraph.DeltaPoll(ctx, c, "/me/mailFolders/inbox/messages/delta", next)
	if len(items) != 0 {
		t.Fatalf("no repeat: %d", len(items))
	}
}
