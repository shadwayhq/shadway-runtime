package mailbox

import (
	"context"
	"testing"
)

type guardedMailboxStore struct {
	*memStore
	calls int
	to    []string
}

func (s *guardedMailboxStore) AuthorizeEmailDispatch(_ context.Context, _ string, to, _, _ []string) (bool, error) {
	s.calls++
	s.to = append([]string(nil), to...)
	return false, nil
}

func TestReplyCannotBypassRecipientGuard(t *testing.T) {
	mailer := &fakeMailer{}
	store := &guardedMailboxStore{memStore: newMemStore()}
	channel := newTestChannel(mailer, store.memStore)
	channel.store = store
	execution := sendExecution()
	execution.Action.Name = ActionReply
	execution.Action.Params["thread_id"] = "thread"
	result, err := channel.Execute(context.Background(), execution)
	if err != nil || result.Err != "recipient_not_permitted" || mailer.replies != 0 || store.calls != 1 || len(store.to) != 2 {
		t.Fatalf("result=%+v err=%v replies=%d guard=%+v", result, err, mailer.replies, store)
	}
}
