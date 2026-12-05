package email_test

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime/providers/email"
	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resendtest"
)

type guardedSendStore struct {
	*memStore
	allowed bool
}

func (s *guardedSendStore) AuthorizeEmailDispatch(context.Context, string, []string, []string, []string) (bool, error) {
	return s.allowed, nil
}

func TestRecipientGuardPreservesReplayAndBlocksUncertainRedispatch(t *testing.T) {
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	store := &guardedSendStore{memStore: newMemStore()}
	p, err := email.New(email.Config{APIKey: "test", BaseURL: srv.URL(), Store: store, Clock: memClock{now: testNow}})
	if err != nil {
		t.Fatal(err)
	}
	channel := p.Descriptor().Channel
	ctx := context.Background()
	denied, err := channel.Execute(ctx, sendExec("exec:task:0:0"))
	if err != nil || denied.Err != "recipient_not_permitted" || srv.Dispatches() != 0 {
		t.Fatalf("denied=%+v %v", denied, err)
	}
	store.allowed = true
	sent, err := channel.Execute(ctx, sendExec("exec:task:0:1"))
	if err != nil || !sent.OK || srv.Dispatches() != 1 {
		t.Fatalf("send=%+v %v", sent, err)
	}
	store.allowed = false
	replay, err := channel.Execute(ctx, sendExec("exec:task:0:1"))
	if err != nil || !replay.OK || srv.Dispatches() != 1 {
		t.Fatalf("recorded send changed after revocation: %+v %v", replay, err)
	}
	store.allowed = true
	srv.FailNextSend(503, "unavailable")
	uncertain, err := channel.Execute(ctx, sendExec("exec:task:0:2"))
	if err != nil || !uncertain.Indeterminate {
		t.Fatalf("uncertain=%+v %v", uncertain, err)
	}
	store.allowed = false
	uncertain, err = channel.Execute(ctx, sendExec("exec:task:0:2"))
	if err != nil || !uncertain.Indeterminate || srv.Dispatches() != 1 {
		t.Fatalf("uncertain send redispatched after revocation: %+v %v", uncertain, err)
	}
}
