package phone_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/phone"
)

// Deleting the vendor's copy of a call hits Retell's delete endpoint, and a call
// Retell no longer holds reads as already deleted rather than as a failure.
func TestDeleteCall(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		getStatus int
		wantErr   bool
	}{
		{name: "deleted", status: http.StatusNoContent},
		{name: "already gone", status: http.StatusNotFound},
		{name: "refused, call gone", status: http.StatusUnprocessableEntity, getStatus: http.StatusNotFound},
		{name: "refused, call still there", status: http.StatusUnprocessableEntity, getStatus: http.StatusOK, wantErr: true},
		{name: "server error", status: http.StatusInternalServerError, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodDelete && r.URL.Path == "/v2/delete-call/call_1":
					w.WriteHeader(tc.status)
				case r.Method == http.MethodGet && r.URL.Path == "/v2/get-call/call_1" && tc.getStatus != 0:
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.getStatus)
					_, _ = w.Write([]byte(`{"call_id":"call_1","call_status":"ended"}`))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusTeapot)
				}
			}))
			t.Cleanup(srv.Close)
			p, err := phone.New(phone.Config{
				APIKey: "test", BaseURL: srv.URL, Store: newMemStore(),
				Clock: memClock{now: time.Now()},
			})
			if err != nil {
				t.Fatal(err)
			}
			err = p.CallRecords().DeleteCall(context.Background(), "call_1")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, want error %v", err, tc.wantErr)
			}
		})
	}
}
