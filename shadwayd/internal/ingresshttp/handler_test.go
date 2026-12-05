package ingresshttp_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/provider"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ingresshttp"
)

type fixedClock struct{}

func (fixedClock) Now() time.Time { return time.Unix(1700000000, 0).UTC() }

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// fakeTranslator returns a scripted translation, standing in for a provider's
// verify-and-parse without a real signature or body.
type fakeTranslator struct {
	ev  ingress.RawEvent
	ok  bool
	err error
}

func (f fakeTranslator) Translate(context.Context, http.Header, []byte, time.Time) (ingress.RawEvent, bool, error) {
	return f.ev, f.ok, f.err
}

// fakeDedupe always elects the caller — enough to reach correlation and recording.
type fakeDedupe struct{}

func (fakeDedupe) Claim(context.Context, string, string) (ingress.Claim, error) {
	return ingress.Claim{State: ingress.ClaimAcquired, Token: "tok"}, nil
}
func (fakeDedupe) Complete(context.Context, string, string, string) error { return nil }
func (fakeDedupe) Release(context.Context, string, string, string) error  { return nil }

type fakeCorrelator struct {
	taskID string
}

func (f fakeCorrelator) Correlate(context.Context, string, []string) (string, string, error) {
	return f.taskID, "", nil
}

type fakeRecorder struct{ err error }

func (f fakeRecorder) Record(context.Context, shadway.ExternalEvent) error { return f.err }

type fakeWaker struct{}

func (fakeWaker) Wake(string, string, string, agent.Signal) error { return nil }

func validRawEvent() ingress.RawEvent {
	return ingress.RawEvent{
		Provider: "email", ProviderEventID: "evt_1",
		Capability: "email", Kind: "email.delivered",
		CorrelationKeys: []string{"message:re_1"},
	}
}

func newRouter(t *testing.T, correlator ingress.Correlator, recorder ingress.Recorder) *ingress.Router {
	t.Helper()
	r, err := ingress.New(ingress.Deps{
		Correlator: correlator, Dedupe: fakeDedupe{}, Recorder: recorder, Waker: fakeWaker{},
	})
	if err != nil {
		t.Fatalf("ingress.New: %v", err)
	}
	return r
}

func TestHandlerStatusMapping(t *testing.T) {
	cases := []struct {
		name       string
		provider   string
		translator provider.Translator
		correlator ingress.Correlator
		recorder   ingress.Recorder
		wantStatus int
	}{
		{
			name: "unknown provider", provider: "sms",
			translator: fakeTranslator{}, correlator: fakeCorrelator{}, recorder: fakeRecorder{},
			wantStatus: http.StatusNotFound,
		},
		{
			name: "bad signature is permanent", provider: "email",
			translator: fakeTranslator{err: fmt.Errorf("bad signature")},
			correlator: fakeCorrelator{}, recorder: fakeRecorder{},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "ingress not ready is retryable", provider: "email",
			translator: fakeTranslator{err: fmt.Errorf("no secret: %w", provider.ErrIngressNotReady)},
			correlator: fakeCorrelator{}, recorder: fakeRecorder{},
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name: "authentic but unrouted is acknowledged", provider: "email",
			translator: fakeTranslator{ok: false},
			correlator: fakeCorrelator{}, recorder: fakeRecorder{},
			wantStatus: http.StatusOK,
		},
		{
			name: "routed to a task", provider: "email",
			translator: fakeTranslator{ev: validRawEvent(), ok: true},
			correlator: fakeCorrelator{taskID: "tsk_1"}, recorder: fakeRecorder{},
			wantStatus: http.StatusOK,
		},
		{
			name: "orphaned event is acknowledged", provider: "email",
			translator: fakeTranslator{ev: validRawEvent(), ok: true},
			correlator: fakeCorrelator{taskID: ""}, recorder: fakeRecorder{},
			wantStatus: http.StatusOK,
		},
		{
			name: "recorder failure is retryable", provider: "email",
			translator: fakeTranslator{ev: validRawEvent(), ok: true},
			correlator: fakeCorrelator{taskID: "tsk_1"}, recorder: fakeRecorder{err: fmt.Errorf("db down")},
			wantStatus: http.StatusServiceUnavailable,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, err := ingresshttp.New(ingresshttp.Deps{
				Router:      newRouter(t, tc.correlator, tc.recorder),
				Translators: map[string]provider.Translator{"email": tc.translator},
				Clock:       fixedClock{},
				Logger:      discardLogger(),
			})
			if err != nil {
				t.Fatalf("ingresshttp.New: %v", err)
			}
			mux := http.NewServeMux()
			mux.Handle("POST /ingress/{provider}", h)

			req := httptest.NewRequest(http.MethodPost, "/ingress/"+tc.provider, strings.NewReader("{}"))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
		})
	}
}
