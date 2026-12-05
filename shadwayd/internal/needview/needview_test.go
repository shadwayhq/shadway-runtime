package needview

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestHeldEmailShowsItsDraft(t *testing.T) {
	need := storage.OperationNeed{Kind: "commitment", Fields: []byte(
		`{"action":"mailbox.reply","params":{"to":["greta@northwind.com"],"body":"Yes, section 4 covers them.","thread_id":"t1"}}`)}
	e := Project(need, "test").Email
	if e == nil || e.Body != "Yes, section 4 covers them." || len(e.To) != 1 || e.Thread == nil || *e.Thread != "t1" {
		t.Fatalf("email = %+v, want the draft", e)
	}
	call := storage.OperationNeed{Kind: "commitment", Fields: []byte(`{"action":"phone.call","params":{"to":"+15550100"}}`)}
	if Project(call, "test").Email != nil {
		t.Fatal("a held call has no email draft")
	}
}
