package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/phone"
)

// fakeConsentRecorder accepts every delivery and keeps the last answer.
type fakeConsentRecorder struct {
	got      phone.RecordConsent
	recorded bool
}

func (f *fakeConsentRecorder) VerifyConsent(context.Context, http.Header, []byte, time.Time) error {
	return nil
}

func (f *fakeConsentRecorder) RecordConsent(_ context.Context, c phone.RecordConsent, _ time.Time) error {
	f.got, f.recorded = c, true
	return nil
}

// Retell posts the whole call object, transcript included, with every custom
// function call. A long call's consent answer must not be refused for size.
func TestPhoneConsentAcceptsLongCallBody(t *testing.T) {
	rec := &fakeConsentRecorder{}
	h := &phoneConsentHandler{recorder: rec, clock: fakeClock{}, log: discardLogger()}
	transcript := strings.Repeat("agent: hello there. user: hi. ", 4000) // ~120 KiB
	body := `{"name":"shadway_record_consent","call":{"call_id":"call_1","transcript":"` + transcript + `"},"args":{"agreed":true}}`
	if len(body) <= 64<<10 {
		t.Fatalf("body is %d bytes; the test needs more than 64 KiB", len(body))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/ingress/phone/consent", strings.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
	}
	if !rec.recorded || !rec.got.Agreed {
		t.Fatalf("consent not recorded as agreed: %+v", rec.got)
	}
}

// A body past the shared function limit is still refused before parsing.
func TestPhoneConsentRejectsOversizedBody(t *testing.T) {
	rec := &fakeConsentRecorder{}
	h := &phoneConsentHandler{recorder: rec, clock: fakeClock{}, log: discardLogger()}
	body := strings.Repeat("x", maxActionBodyBytes+1)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/ingress/phone/consent", strings.NewReader(body)))
	if w.Code != http.StatusBadRequest || rec.recorded {
		t.Fatalf("status = %d recorded = %v, want 400 and nothing recorded", w.Code, rec.recorded)
	}
}
