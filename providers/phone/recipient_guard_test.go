package phone_test

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime/providers/phone"
	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retelltest"
)

type guardedCallStore struct {
	*memStore
	allowed bool
}

func (s *guardedCallStore) AuthorizePhoneDispatch(context.Context, string, string) (bool, error) {
	return s.allowed, nil
}

func TestRecipientDenialPrecedesCallPlacement(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	store := &guardedCallStore{memStore: newMemStore()}
	channel := newChannel(t, srv, store)
	execution := callExecution(phone.PackNumber(phone.Number{E164: "+13025550123"}))
	result, err := channel.Execute(context.Background(), execution)
	if err != nil || result.Err != "recipient_not_permitted" || srv.Dispatches() != 0 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	store.allowed = true
	result, err = channel.Execute(context.Background(), execution)
	if err != nil || result.Err != "recipient_not_permitted" || srv.Dispatches() != 0 {
		t.Fatalf("denied operation changed on replay: %+v %v", result, err)
	}
}
