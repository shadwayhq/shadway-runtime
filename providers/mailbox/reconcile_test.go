package mailbox

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/composio"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/composiotest"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/mail"
)

func newTestReconciler(m *fakeMailer, store *memStore, now time.Time) *reconciler {
	return &reconciler{
		mailers: map[string]mailer{ToolkitGmail: m},
		store:   store,
		clock:   fixedClock{now: now},
	}
}

// indeterminateSend is the transport account the proxy hands the reconciler
// after a maybe-sent failure.
var indeterminateSend = shadway.Result{OK: false, Err: ErrCodeSendIndeterminate, Indeterminate: true}

func attemptingRecord(at time.Time) SendRecord {
	return SendRecord{
		IdempotencyKey: testKey, TaskID: "t-quote-abc", Action: ActionSend,
		Status: SendAttempting, To: []string{"supplier@x.com"}, Subject: "quote request",
		AttemptedAt: at,
	}
}

func TestReconcileSendOutcomes(t *testing.T) {
	t.Parallel()

	t.Run("probe finds it: confirmed, record promoted, facts emitted", func(t *testing.T) {
		t.Parallel()
		m := &fakeMailer{probeFound: &mail.Receipt{MessageID: "m1", ThreadID: "t1"}}
		store := newMemStore()
		store.records[testKey] = attemptingRecord(testNow.Add(-time.Minute))
		r := newTestReconciler(m, store, testNow)

		obs, err := r.Reconcile(context.Background(), sendExecution(), indeterminateSend, nil)
		if err != nil {
			t.Fatal(err)
		}
		if obs.Status != shadway.ObservationConfirmed {
			t.Fatalf("obs = %+v", obs)
		}
		if obs.Output["message_id"] != "m1" || obs.Output["thread_id"] != "t1" {
			t.Fatalf("Output = %+v", obs.Output)
		}
		if got := store.records[testKey]; got.Status != SendSent || got.MessageID != "m1" {
			t.Fatalf("record not promoted: %+v", got)
		}
	})

	t.Run("nothing found inside the visibility window: unknown", func(t *testing.T) {
		t.Parallel()
		store := newMemStore()
		store.records[testKey] = attemptingRecord(testNow.Add(-time.Minute))
		r := newTestReconciler(&fakeMailer{}, store, testNow)

		obs, err := r.Reconcile(context.Background(), sendExecution(), indeterminateSend, nil)
		if err != nil || obs.Status != shadway.ObservationUnknown {
			t.Fatalf("obs = %+v, %v", obs, err)
		}
	})

	t.Run("nothing found after the settle window: refuted", func(t *testing.T) {
		t.Parallel()
		store := newMemStore()
		store.records[testKey] = attemptingRecord(testNow.Add(-settleDelay - time.Minute))
		r := newTestReconciler(&fakeMailer{}, store, testNow)

		obs, err := r.Reconcile(context.Background(), sendExecution(), indeterminateSend, nil)
		if err != nil || obs.Status != shadway.ObservationRefuted {
			t.Fatalf("obs = %+v, %v", obs, err)
		}
	})

	t.Run("no intent record: refuted", func(t *testing.T) {
		t.Parallel()
		r := newTestReconciler(&fakeMailer{}, newMemStore(), testNow)
		obs, err := r.Reconcile(context.Background(), sendExecution(), indeterminateSend, errors.New("boom"))
		if err != nil || obs.Status != shadway.ObservationRefuted {
			t.Fatalf("obs = %+v, %v", obs, err)
		}
	})

	t.Run("broken probe: unknown with the failure as evidence", func(t *testing.T) {
		t.Parallel()
		m := &fakeMailer{probeErr: errors.New("search exploded")}
		store := newMemStore()
		store.records[testKey] = attemptingRecord(testNow.Add(-time.Minute))
		r := newTestReconciler(m, store, testNow)

		obs, err := r.Reconcile(context.Background(), sendExecution(), indeterminateSend, nil)
		if err != nil || obs.Status != shadway.ObservationUnknown {
			t.Fatalf("obs = %+v, %v", obs, err)
		}
		if obs.Evidence == "" {
			t.Fatal("unknown without evidence")
		}
	})

	t.Run("promotion failure still confirms", func(t *testing.T) {
		t.Parallel()
		m := &fakeMailer{probeFound: &mail.Receipt{MessageID: "m1"}}
		store := newMemStore()
		store.records[testKey] = attemptingRecord(testNow.Add(-time.Minute))
		r := newTestReconciler(m, store, testNow)
		store.failPut = errors.New("db hiccup")

		obs, err := r.Reconcile(context.Background(), sendExecution(), indeterminateSend, nil)
		if err != nil || obs.Status != shadway.ObservationConfirmed {
			t.Fatalf("obs = %+v, %v", obs, err)
		}
	})
}

// sentRecord is a clean send's record: promoted with the id the send call
// returned, which is what VerifyReadAfterWrite reconciles straight after.
func sentRecord(at time.Time) SendRecord {
	rec := attemptingRecord(at)
	rec.Status = SendSent
	rec.MessageID = "m1"
	rec.ThreadID = "t1"
	return rec
}

// TestReconcileReadAfterWriteByID: under VerifyReadAfterWrite the proxy
// reconciles clean successes too. A send with a captured id is confirmed by
// reading that id back from the mailbox — not rubber-stamped from its own
// receipt, and not left to a search that lags the send by minutes.
func TestReconcileReadAfterWriteByID(t *testing.T) {
	t.Parallel()

	t.Run("read back in sent mail: confirmed immediately without searching", func(t *testing.T) {
		t.Parallel()
		m := &fakeMailer{fetchFound: &mail.Receipt{MessageID: "m1", ThreadID: "t1"}}
		store := newMemStore()
		rec := sentRecord(testNow.Add(-time.Second))
		store.records[testKey] = rec
		r := newTestReconciler(m, store, testNow)

		obs, err := r.Reconcile(context.Background(), sendExecution(), sentResult(rec), nil)
		if err != nil || obs.Status != shadway.ObservationConfirmed {
			t.Fatalf("obs = %+v, %v", obs, err)
		}
		if m.fetches != 1 || m.lastFetch != "m1" {
			t.Fatalf("fetches = %d of %q; success verification must read the sent id back", m.fetches, m.lastFetch)
		}
		if m.probes != 0 {
			t.Fatalf("probes = %d; a confirmed read must not also search", m.probes)
		}
		if obs.Output["message_id"] != "m1" || obs.Output["thread_id"] != "t1" {
			t.Fatalf("Output = %+v", obs.Output)
		}
	})

	t.Run("read fails: unknown, never refuted, even past the settle window", func(t *testing.T) {
		t.Parallel()
		m := &fakeMailer{fetchErr: errors.New("vendor 503")}
		store := newMemStore()
		rec := sentRecord(testNow.Add(-settleDelay - time.Minute))
		store.records[testKey] = rec
		r := newTestReconciler(m, store, testNow)

		obs, err := r.Reconcile(context.Background(), sendExecution(), sentResult(rec), nil)
		if err != nil || obs.Status != shadway.ObservationUnknown {
			t.Fatalf("obs = %+v, %v", obs, err)
		}
		if obs.Evidence == "" {
			t.Fatal("unknown without evidence")
		}
		if m.probes != 0 {
			t.Fatalf("probes = %d; a failed read must not fall through to a refuting search", m.probes)
		}
	})

	t.Run("read back outside sent mail: unknown", func(t *testing.T) {
		t.Parallel()
		m := &fakeMailer{}
		store := newMemStore()
		rec := sentRecord(testNow.Add(-settleDelay - time.Minute))
		store.records[testKey] = rec
		r := newTestReconciler(m, store, testNow)

		obs, err := r.Reconcile(context.Background(), sendExecution(), sentResult(rec), nil)
		if err != nil || obs.Status != shadway.ObservationUnknown {
			t.Fatalf("obs = %+v, %v", obs, err)
		}
	})

	t.Run("read returns a different message: unknown", func(t *testing.T) {
		t.Parallel()
		m := &fakeMailer{fetchFound: &mail.Receipt{MessageID: "m_other", ThreadID: "t1"}}
		store := newMemStore()
		rec := sentRecord(testNow.Add(-time.Second))
		store.records[testKey] = rec
		r := newTestReconciler(m, store, testNow)

		obs, err := r.Reconcile(context.Background(), sendExecution(), sentResult(rec), nil)
		if err != nil || obs.Status != shadway.ObservationUnknown {
			t.Fatalf("obs = %+v, %v", obs, err)
		}
	})

	t.Run("toolkit cannot read sent mail by id: falls back to search", func(t *testing.T) {
		t.Parallel()
		m := &fakeMailer{fetchErr: mail.ErrUnsupported, probeFound: &mail.Receipt{MessageID: "m1", ThreadID: "t1"}}
		store := newMemStore()
		rec := sentRecord(testNow.Add(-time.Minute))
		store.records[testKey] = rec
		r := newTestReconciler(m, store, testNow)

		obs, err := r.Reconcile(context.Background(), sendExecution(), sentResult(rec), nil)
		if err != nil || obs.Status != shadway.ObservationConfirmed {
			t.Fatalf("obs = %+v, %v", obs, err)
		}
		if m.probes != 1 {
			t.Fatalf("probes = %d; an unsupported read must fall back to search", m.probes)
		}
	})
}

// TestReconcileWithoutIDSearches: a send whose response was lost has no id to
// read back, so the sent-mail search (and its settle window) is the only check.
func TestReconcileWithoutIDSearches(t *testing.T) {
	t.Parallel()
	m := &fakeMailer{probeFound: &mail.Receipt{MessageID: "m1", ThreadID: "t1"}}
	store := newMemStore()
	store.records[testKey] = attemptingRecord(testNow.Add(-time.Minute))
	r := newTestReconciler(m, store, testNow)

	obs, err := r.Reconcile(context.Background(), sendExecution(), indeterminateSend, nil)
	if err != nil || obs.Status != shadway.ObservationConfirmed {
		t.Fatalf("obs = %+v, %v", obs, err)
	}
	if m.fetches != 0 {
		t.Fatalf("fetches = %d; there is no id to read back", m.fetches)
	}
	if m.probes != 1 {
		t.Fatalf("probes = %d; a send without an id must be searched for", m.probes)
	}
}

func TestReconcileReadIsTriviallyConfirmed(t *testing.T) {
	t.Parallel()
	m := &fakeMailer{}
	r := newTestReconciler(m, newMemStore(), testNow)
	ex := shadway.Execution{
		Action:      shadway.Action{Name: ActionReadThread, Params: map[string]any{"thread_id": "t1"}},
		Credentials: shadway.Credentials{Ref: "gmail|u|c"},
	}
	obs, err := r.Reconcile(context.Background(), ex, shadway.Result{OK: true}, nil)
	if err != nil || obs.Status != shadway.ObservationConfirmed {
		t.Fatalf("obs = %+v, %v", obs, err)
	}
	if m.probes != 0 {
		t.Fatal("a read must not probe the sent folder")
	}
}

// TestReconcileGmailOverWire runs the reconciler against the fake Composio
// backend: a clean Gmail send is confirmed by one by-id read, and the
// lagging sent-mail search is never consulted.
func TestReconcileGmailOverWire(t *testing.T) {
	t.Parallel()
	srv := composiotest.NewServer()
	t.Cleanup(srv.Close)
	client, err := composio.NewClient(composio.Config{APIKey: "k", BaseURL: srv.URL()})
	if err != nil {
		t.Fatal(err)
	}
	store := newMemStore()
	rec := sentRecord(testNow.Add(-time.Second))
	store.records[testKey] = rec
	r := &reconciler{mailers: composio.Mailers(client), store: store, clock: fixedClock{now: testNow}}

	srv.Respond("GMAIL_FETCH_MESSAGE_BY_MESSAGE_ID", map[string]any{
		"messageId": "m1", "threadId": "t1", "labelIds": []any{"SENT"},
	})
	ex := sendExecution()
	obs, err := r.Reconcile(context.Background(), ex, sentResult(rec), nil)
	if err != nil || obs.Status != shadway.ObservationConfirmed {
		t.Fatalf("obs = %+v, %v", obs, err)
	}
	if n := len(srv.ExecuteCalls("GMAIL_FETCH_EMAILS")); n != 0 {
		t.Fatalf("searched sent mail %d times; the by-id read already confirmed", n)
	}

	// A response without labels is still the message under the sent id.
	srv.Respond("GMAIL_FETCH_MESSAGE_BY_MESSAGE_ID", map[string]any{"messageId": "m1", "threadId": "t1"})
	obs, err = r.Reconcile(context.Background(), ex, sentResult(rec), nil)
	if err != nil || obs.Status != shadway.ObservationConfirmed {
		t.Fatalf("no-labels read: obs = %+v, %v", obs, err)
	}

	// A vendor failure on the read is unknown, and still does not search.
	srv.FailNext("GMAIL_FETCH_MESSAGE_BY_MESSAGE_ID", 503)
	obs, err = r.Reconcile(context.Background(), ex, sentResult(rec), nil)
	if err != nil || obs.Status != shadway.ObservationUnknown {
		t.Fatalf("obs = %+v, %v", obs, err)
	}
	if n := len(srv.ExecuteCalls("GMAIL_FETCH_EMAILS")); n != 0 {
		t.Fatalf("searched sent mail %d times after a failed read", n)
	}
}
