package ingresshttp_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/provider"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ingresshttp"
)

// fakeInbox records what it holds and fails as scripted.
type fakeInbox struct {
	err  error
	held []ingress.RawEvent
}

func (f *fakeInbox) Accept(_ context.Context, ev ingress.RawEvent) error {
	if f.err != nil {
		return f.err
	}
	f.held = append(f.held, ev)
	return nil
}

// countingRecorder counts inline routes, which reach the recorder.
type countingRecorder struct{ n int }

func (c *countingRecorder) Record(context.Context, shadway.ExternalEvent) error {
	c.n++
	return nil
}

// TestHandlerHoldsVerifiedDeliveries proves that with an inbox the edge
// answers once a verified delivery is held, without routing it inline; that a
// failure to hold is retryable for the vendor; and that an event the inbox
// cannot hold is routed inline exactly as before.
func TestHandlerHoldsVerifiedDeliveries(t *testing.T) {
	withArtifact := validRawEvent()
	withArtifact.Artifacts = []artifact.Pending{{MediaType: "text/plain"}}
	cases := []struct {
		name       string
		ev         ingress.RawEvent
		inboxErr   error
		wantStatus int
		wantHeld   int
		wantInline int
	}{
		{name: "held and acknowledged", ev: validRawEvent(), wantStatus: http.StatusOK, wantHeld: 1},
		{name: "hold failure is retryable", ev: validRawEvent(), inboxErr: errors.New("db down"),
			wantStatus: http.StatusServiceUnavailable},
		{name: "unholdable event routes inline", ev: withArtifact,
			inboxErr:   fmt.Errorf("has artifacts: %w", ingresshttp.ErrNotHeld),
			wantStatus: http.StatusOK, wantInline: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inbox := &fakeInbox{err: tc.inboxErr}
			rec := &countingRecorder{}
			h, err := ingresshttp.New(ingresshttp.Deps{
				Router:      newRouter(t, fakeCorrelator{taskID: "tsk_1"}, rec),
				Translators: map[string]provider.Translator{"email": fakeTranslator{ev: tc.ev, ok: true}},
				Clock:       fixedClock{},
				Logger:      discardLogger(),
				Inbox:       inbox,
			})
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			mux.Handle("POST /ingress/{provider}", h)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/ingress/email", strings.NewReader("{}")))
			if w.Code != tc.wantStatus || len(inbox.held) != tc.wantHeld || rec.n != tc.wantInline {
				t.Fatalf("status %d, held %d, inline %d; want %d, %d, %d",
					w.Code, len(inbox.held), rec.n, tc.wantStatus, tc.wantHeld, tc.wantInline)
			}
		})
	}
}
