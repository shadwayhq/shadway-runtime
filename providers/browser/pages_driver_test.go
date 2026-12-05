package browser_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/shadwayhq/shadway-runtime/protecteddata"
	"github.com/shadwayhq/shadway-runtime/providers/browser"
	"github.com/shadwayhq/shadway-runtime/providers/browser/internal/steeltest"
)

// fakeDriver stands in for browserd: it records each request and answers
// with a scripted response per verb.
type fakeDriver struct {
	mu      sync.Mutex
	bodies  map[string][]byte
	answers map[string]fakeAnswer
}

type fakeAnswer struct {
	status int
	body   string
}

func newFakeDriver(t *testing.T) (*fakeDriver, *httptest.Server) {
	t.Helper()
	f := &fakeDriver{bodies: make(map[string][]byte), answers: make(map[string]fakeAnswer)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("authorization") != "Bearer driver-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		verb := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.bodies[verb] = body
		a, ok := f.answers[verb]
		f.mu.Unlock()
		if !ok {
			a = fakeAnswer{status: http.StatusOK, body: `{"ok":true}`}
		}
		w.WriteHeader(a.status)
		_, _ = io.WriteString(w, a.body)
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeDriver) answer(verb string, status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[verb] = fakeAnswer{status: status, body: body}
}

func (f *fakeDriver) body(t *testing.T, verb string) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	var out map[string]any
	if err := json.Unmarshal(f.bodies[verb], &out); err != nil {
		t.Fatalf("%s body: %v (%q)", verb, err, f.bodies[verb])
	}
	return out
}

func newPages(t *testing.T, driverURL string) browser.Pages {
	t.Helper()
	p, err := browser.New(browser.Config{
		APIKey: steeltest.APIKey, BaseURL: "http://steel.invalid",
		Store: newMemStore(), Clock: memClock{},
		Driver: browser.DriverConfig{URL: driverURL, Token: "driver-token"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.Pages() == nil {
		t.Fatal("Pages() is nil with a driver configured")
	}
	return p.Pages()
}

var testLease = browser.Lease{SessionID: "sess-1", Token: "lease-1"}

func TestPagesUnsetWithoutDriver(t *testing.T) {
	p, err := browser.New(browser.Config{APIKey: steeltest.APIKey, Store: newMemStore(), Clock: memClock{}})
	if err != nil {
		t.Fatal(err)
	}
	if p.Pages() != nil {
		t.Fatal("Pages() should be nil without a driver")
	}
}

func TestPagesAttachSendsSteelCDPEndpoint(t *testing.T) {
	f, srv := newFakeDriver(t)
	pg := newPages(t, srv.URL)
	if err := pg.Attach(context.Background(), testLease); err != nil {
		t.Fatal(err)
	}
	b := f.body(t, "attach")
	cdp, _ := b["cdp_url"].(string)
	if !strings.Contains(cdp, "sessionId=sess-1") || !strings.Contains(cdp, "apiKey=") || b["lease"] != "lease-1" {
		t.Fatalf("attach body = %v", b)
	}
}

func TestPagesObserveMapsDialogAndTabs(t *testing.T) {
	f, srv := newFakeDriver(t)
	f.answer("observe", http.StatusOK, `{"snapshot_id":"","url":"https://shop.example/pay","tabs":[{"tab_id":"t1","url":"https://shop.example/pay","active":true}],
		"dialog":{"type":"confirm","message":"Confirm payment of $40?","tab_id":"t1","act_id":"eff-3"},"settled":true,"settle_ms":120}`)
	o, err := newPages(t, srv.URL).Observe(context.Background(), testLease, browser.ObserveSpec{Sensitive: true})
	if err != nil {
		t.Fatal(err)
	}
	if o.Dialog == nil || o.Dialog.ActID != "eff-3" || o.Dialog.Message != "Confirm payment of $40?" {
		t.Fatalf("dialog = %+v", o.Dialog)
	}
	if len(o.Tabs) != 1 || !o.Tabs[0].Active || o.Settle.Milliseconds() != 120 {
		t.Fatalf("observation = %+v", o)
	}
	if f.body(t, "observe")["sensitive"] != true {
		t.Fatal("sensitive flag not sent")
	}
}

func TestPagesFrameDecodesTheImage(t *testing.T) {
	f, srv := newFakeDriver(t)
	// "/9j/" is base64 for a JPEG's opening bytes.
	f.answer("frame", http.StatusOK, `{"image":"/9j/4A==","width":1280,"height":800,"url":"https://shop.example/pay","title":"Pay"}`)
	fr, err := newPages(t, srv.URL).Frame(context.Background(), testLease)
	if err != nil {
		t.Fatal(err)
	}
	if len(fr.JPEG) < 3 || fr.JPEG[0] != 0xff || fr.JPEG[1] != 0xd8 || fr.Width != 1280 || fr.URL != "https://shop.example/pay" {
		t.Fatalf("frame = %+v", fr)
	}
	if f.body(t, "frame")["lease"] != testLease.Token {
		t.Fatal("lease not sent")
	}
}

func TestPagesPerformSendsExpectAndMapsCandidate(t *testing.T) {
	f, srv := newFakeDriver(t)
	f.answer("act", http.StatusOK, `{"outcome":"not_applied","error_code":"target_changed",
		"candidate":{"snapshot_id":"s9","element":{"ref":"e22","role":"button","name":"Continue","frame_origin":"https://shop.example"}},
		"observation":{"snapshot_id":"s9","tree":"- button \"Continue\" [ref=e22]","tree_hash":"ab"}}`)
	res, err := newPages(t, srv.URL).Perform(context.Background(), testLease, "s8", browser.RefAct{
		Kind: browser.RefClick, ActID: "eff-1", Ref: "e14",
		Expect: browser.ElementDigest{Role: "button", Name: "Continue", FrameOrigin: "https://shop.example"},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != browser.OutcomeNotApplied || res.Code != browser.RefusedTargetChanged {
		t.Fatalf("result = %+v", res)
	}
	if res.Candidate == nil || res.Candidate.Element.Ref != "e22" || !res.Candidate.Element.Available {
		t.Fatalf("candidate = %+v", res.Candidate)
	}
	act, _ := f.body(t, "act")["action"].(map[string]any)
	exp, _ := act["expect"].(map[string]any)
	if act["ref"] != "e14" || act["act_id"] != "eff-1" || exp["name"] != "Continue" || exp["frame_origin"] != "https://shop.example" {
		t.Fatalf("act body = %v", act)
	}
}

func TestPagesDialogAnswer(t *testing.T) {
	f, srv := newFakeDriver(t)
	f.answer("act", http.StatusOK, `{"outcome":"applied"}`)
	pg := newPages(t, srv.URL)
	if _, err := pg.Perform(context.Background(), testLease, "", browser.RefAct{Kind: browser.RefDialog, Accept: true}, false); err != nil {
		t.Fatal(err)
	}
	act, _ := f.body(t, "act")["action"].(map[string]any)
	d, _ := act["dialog"].(map[string]any)
	if d["action"] != "accept" || act["expect"] != nil {
		t.Fatalf("dialog act = %v", act)
	}
}

func TestPagesUnreachableActIsNotApplied(t *testing.T) {
	// Grab a free port and close it: nothing listens there.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	res, err := newPages(t, "http://"+addr).Perform(context.Background(), testLease, "s1", browser.RefAct{Kind: browser.RefNavigate, URL: "https://example.com"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != browser.OutcomeNotApplied || res.Code != browser.RefusedUnreachable {
		t.Fatalf("result = %+v", res)
	}
}

func TestPagesErrorClasses(t *testing.T) {
	cases := []struct {
		name string
		body string
		is   func(error) bool
	}{
		{name: "lease lost", body: `{"error":{"code":"lease_mismatch","message":"x"}}`, is: browser.IsLeaseLost},
		{name: "detached", body: `{"error":{"code":"session_unknown","message":"x"}}`, is: browser.IsDetached},
		{name: "stale", body: `{"error":{"code":"stale_snapshot","message":"x"}}`, is: browser.IsStaleSnapshot},
		{name: "gone", body: `{"error":{"code":"target_gone","message":"x"}}`, is: browser.IsTargetGone},
		{name: "slow", body: `{"error":{"code":"timeout","message":"x"}}`, is: browser.IsSlow},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, srv := newFakeDriver(t)
			f.answer("describe", http.StatusConflict, tc.body)
			_, err := newPages(t, srv.URL).Describe(context.Background(), testLease, "s1", "e1")
			if err == nil || !tc.is(err) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestPagesFillProtectedSendsValueOnlyInBody(t *testing.T) {
	f, srv := newFakeDriver(t)
	f.answer("protected_fill", http.StatusOK, `{"outcome":"applied","observation":{"snapshot_id":"s3","tree":"- textbox \"Card number\" [ref=f1e3]: \"[redacted]\""}}`)
	secret := []byte(`42"42\4242`)
	res, err := newPages(t, srv.URL).FillProtected(context.Background(), testLease, browser.Target{
		SnapshotID: "s2", Ref: "f1e3",
		Expect: browser.ElementDigest{Role: "textbox", Name: "Card number", FrameOrigin: "https://js.stripe.com"},
	}, protecteddata.NewPlaintext(secret))
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != browser.OutcomeApplied {
		t.Fatalf("result = %+v", res)
	}
	b := f.body(t, "protected_fill")
	if b["value"] != string(secret) || b["ref"] != "f1e3" || b["lease"] != "lease-1" {
		t.Fatalf("body = %v", b)
	}
	if strings.Contains(res.Message, "4242") {
		t.Fatal("result echoes the value")
	}
}
