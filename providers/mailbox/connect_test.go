package mailbox

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/composiotest"
)

func newTestProvider(t *testing.T, srv *composiotest.Server) *Provider {
	t.Helper()
	p, err := New(Config{
		APIKey:        "sk_test",
		BaseURL:       srv.URL(),
		WebhookSecret: composiotest.WebhookSecret,
		AuthConfigIDs: map[string]string{ToolkitGmail: "ac_gmail_1"},
		Store:         newMemStore(),
		Clock:         fixedClock{now: testNow},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBeginConnect(t *testing.T) {
	t.Parallel()
	srv := composiotest.NewServer()
	t.Cleanup(srv.Close)
	p := newTestProvider(t, srv)

	session, err := p.BeginConnect(context.Background(), "usr_1", ToolkitGmail)
	if err != nil {
		t.Fatal(err)
	}
	if session.AuthURL == "" || session.ConnectionID == "" {
		t.Fatalf("session = %+v", session)
	}
	links := srv.LinkCalls()
	if len(links) != 1 || links[0].UserID != "usr_1" || links[0].AuthConfigID != "ac_gmail_1" {
		t.Fatalf("link calls = %+v", links)
	}

	if _, err := p.BeginConnect(context.Background(), "usr_1", "fastmail"); err == nil {
		t.Fatal("unknown toolkit accepted")
	}
	// The backend requires an auth config on every link; a known toolkit with
	// none configured must be refused locally rather than sent to fail remotely.
	if _, err := p.BeginConnect(context.Background(), "usr_1", ToolkitOutlook); err == nil {
		t.Fatal("toolkit without an auth config accepted")
	}
	if got := srv.LinkCalls(); len(got) != 1 {
		t.Fatalf("refused connects must not reach the backend: %d link calls", len(got))
	}
}

// TestCheckConnection proves the health read the provisioner polls on:
// backend states map onto the normalized status set, the Account is
// reconstructed, and an unknown connection surfaces the backend's 404 as an
// error rather than a false "active".
func TestCheckConnection(t *testing.T) {
	t.Parallel()
	srv := composiotest.NewServer()
	t.Cleanup(srv.Close)
	p := newTestProvider(t, srv)
	ctx := context.Background()

	// The shape GET /connected_accounts/{id} returns: toolkit is an object.
	srv.SetAccount("ca_live", map[string]any{
		"id": "ca_live", "status": "ACTIVE", "toolkit": map[string]any{"slug": "gmail"}, "user_id": "usr_1",
	})
	acct, status, err := p.CheckConnection(ctx, "ca_live")
	if err != nil {
		t.Fatal(err)
	}
	if status != ConnectionActive {
		t.Fatalf("status = %v, want active", status)
	}
	if acct.Toolkit != ToolkitGmail || acct.ConnectionID != "ca_live" || acct.UserID != "usr_1" {
		t.Fatalf("account = %+v", acct)
	}

	srv.SetAccount("ca_waiting", map[string]any{"id": "ca_waiting", "status": "INITIATED"})
	if _, status, err := p.CheckConnection(ctx, "ca_waiting"); err != nil || status != ConnectionPending {
		t.Fatalf("pending check = status:%v err:%v", status, err)
	}

	if _, _, err := p.CheckConnection(ctx, "ca_missing"); err == nil {
		t.Fatal("unknown connection must surface an error, not a usable status")
	}
}

// TestDisconnect proves release is idempotent: a real revocation reaches the
// backend, and a second call against an already-gone connection still reports
// success so a reconciler never wedges.
func TestDisconnect(t *testing.T) {
	t.Parallel()
	srv := composiotest.NewServer()
	t.Cleanup(srv.Close)
	p := newTestProvider(t, srv)
	ctx := context.Background()

	srv.SetAccount("ca_gone", map[string]any{"id": "ca_gone", "status": "ACTIVE"})
	if err := p.Disconnect(ctx, "ca_gone"); err != nil {
		t.Fatal(err)
	}
	if err := p.Disconnect(ctx, "ca_gone"); err != nil {
		t.Fatalf("second disconnect must be a no-op success: %v", err)
	}
	if got := srv.Deletes(); len(got) != 2 {
		t.Fatalf("delete calls = %v, want two attempts", got)
	}
}

func TestEnableInbound(t *testing.T) {
	t.Parallel()
	srv := composiotest.NewServer()
	t.Cleanup(srv.Close)
	p := newTestProvider(t, srv)

	acct := Account{Toolkit: ToolkitGmail, UserID: "usr_1", ConnectionID: "ca_1"}
	// Idempotent by upsert: a second enable is a config refresh, not an error.
	for range 2 {
		if err := p.EnableInbound(context.Background(), acct); err != nil {
			t.Fatal(err)
		}
	}
	calls := srv.TriggerCalls()
	if len(calls) != 2 {
		t.Fatalf("trigger calls = %d", len(calls))
	}
	if calls[0].Slug != "GMAIL_NEW_GMAIL_MESSAGE" || calls[0].Request.ConnectedAccountID != "ca_1" || calls[0].Request.UserID != "usr_1" {
		t.Fatalf("trigger call = %+v", calls[0])
	}
	if err := p.EnableInbound(context.Background(), Account{Toolkit: ToolkitGmail, ConnectionID: "ca_3"}); err == nil {
		t.Fatal("account without a user id accepted")
	}
	if calls[0].Request.TriggerConfig["labelIds"] != "INBOX" {
		t.Fatalf("gmail trigger config = %+v", calls[0].Request.TriggerConfig)
	}

	outlook := Account{Toolkit: ToolkitOutlook, UserID: "usr_1", ConnectionID: "ca_2"}
	if err := p.EnableInbound(context.Background(), outlook); err != nil {
		t.Fatal(err)
	}
	if got := srv.TriggerCalls()[2]; got.Slug != "OUTLOOK_MESSAGE_TRIGGER" {
		t.Fatalf("outlook trigger = %+v", got)
	}

	if err := p.EnableInbound(context.Background(), Account{Toolkit: "fastmail"}); err == nil {
		t.Fatal("unknown toolkit accepted")
	}
}

func TestDescriptorShape(t *testing.T) {
	t.Parallel()
	srv := composiotest.NewServer()
	t.Cleanup(srv.Close)

	d := newTestProvider(t, srv).Descriptor()
	if err := d.Validate(); err != nil {
		t.Fatalf("descriptor invalid: %v", err)
	}
	if d.Translator == nil || len(d.Events) == 0 {
		t.Fatal("ingress half missing despite a webhook secret")
	}

	// Without a webhook secret the provider is execute-only — and still valid.
	p, err := New(Config{APIKey: "k", BaseURL: srv.URL(), Store: newMemStore(), Clock: fixedClock{now: testNow}})
	if err != nil {
		t.Fatal(err)
	}
	d = p.Descriptor()
	if err := d.Validate(); err != nil {
		t.Fatalf("execute-only descriptor invalid: %v", err)
	}
	if d.Translator != nil || d.Events != nil {
		t.Fatal("execute-only descriptor grew an ingress half")
	}
}

func TestNewValidation(t *testing.T) {
	t.Parallel()
	if _, err := New(Config{APIKey: "k", Clock: fixedClock{}}); err == nil {
		t.Fatal("nil Store accepted")
	}
	if _, err := New(Config{APIKey: "k", Store: newMemStore()}); err == nil {
		t.Fatal("nil Clock accepted")
	}
	if _, err := New(Config{Store: newMemStore(), Clock: fixedClock{}}); err == nil {
		t.Fatal("empty APIKey accepted")
	}
}
