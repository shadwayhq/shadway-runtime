package storage

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
)

// canaryGuard refuses any durable payload holding "SECRET", the way the real
// guard refuses a value it has seen disclosed.
type canaryGuard struct {
	protecteddata.Guard
}

func (canaryGuard) CheckDurable(_ context.Context, _ string, payload []byte) error {
	if strings.Contains(string(payload), "SECRET") {
		return errors.New("protected value")
	}
	return nil
}

// seedCall places an outbound call the way the phone channel does: the call
// row and its operation in one claim, linked to the mandate.
func seedCall(t *testing.T, s *Store, sensitive bool) (orgID, mandateID string, call PhoneCall) {
	t.Helper()
	ctx := context.Background()
	orgID, mandateID = seedMandate(t, s)
	seedTask(t, s, orgID, mandateID, mandateID, 1)
	call, _, _, err := s.ClaimPhoneCallWithOperation(ctx, NewPhoneCall{
		OperationID: "exec:" + mandateID + ":0:0", OrgID: orgID, Mode: "test", TaskID: mandateID,
		Action: "phone.call", FromNumber: "+14155550142", ToNumber: "+15105550172",
		Objective: "Book Omar's interview.", Sensitive: sensitive,
	}, mandateID, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	return orgID, mandateID, call
}

func ms(n int64) *int64 { return &n }

// A call's webhooks fold into one record whatever order they arrive in. The
// first webhook can beat the create response, so it finds the call by the
// execution key; the record then links the job and the person, keeps the
// transcript, queues the recording, and starts retention at the end.
func TestObserveCallBuildsTheRecord(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, mandateID, placed := seedCall(t, s, false)
	now := time.Date(2026, 10, 13, 21, 6, 0, 0, time.UTC)
	started, ended := now.Add(4*time.Second), now.Add(138*time.Second)
	providerID := "call_" + ids.New("x")

	agreed := true
	if _, err := s.ObserveCall(ctx, CallObservation{
		ProviderCallID: providerID, OperationID: placed.OperationID, Status: CallOngoing, StartedAt: &started,
		Transcript: []CallItem{{Kind: CallItemSpeech, Speaker: "shadway", Text: "Hi Omar.", StartMs: 100, EndMs: 900}},
		Consent:    RecordConsentAgreed, ConsentAtMs: int32Ptr(14000),
	}, now); err != nil {
		t.Fatal(err)
	}
	final := []CallItem{
		{Kind: CallItemSpeech, Speaker: "shadway", Text: "Hi Omar.", StartMs: 100, EndMs: 900},
		{Kind: CallItemConsent, Agreed: &agreed, StartMs: 14000},
		{Kind: CallItemAgreed, Text: "Wed Oct 15 at 2:00", StartMs: 36000},
	}
	got, err := s.ObserveCall(ctx, CallObservation{
		ProviderCallID: providerID, Status: CallEnded, EndedAt: &ended, DurationMs: ms(134000),
		EndReason: "user_hangup", Ended: true, RecordingURL: "https://rec.example/1.wav", Transcript: final,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	// A late, duplicate call_started must not move the start or regress status.
	late := started.Add(time.Minute)
	if got, err = s.ObserveCall(ctx, CallObservation{ProviderCallID: providerID, Status: CallOngoing, StartedAt: &late}, now); err != nil {
		t.Fatal(err)
	}

	if got.MandateID != mandateID || got.ContactID == "" || got.ProviderCallID != providerID {
		t.Fatalf("links: mandate=%s contact=%s provider=%s", got.MandateID, got.ContactID, got.ProviderCallID)
	}
	if got.Status != CallEnded || !got.StartedAt.Equal(started) || *got.DurationMs != 134000 {
		t.Fatalf("outcome: status=%s started=%v duration=%v", got.Status, got.StartedAt, got.DurationMs)
	}
	if got.Consent != RecordConsentAgreed || got.RecordingStatus != RecordingPending {
		t.Fatalf("recording: consent=%s status=%s", got.Consent, got.RecordingStatus)
	}
	if want := ended.AddDate(0, 0, 90); got.RetainUntil == nil || !got.RetainUntil.Equal(want) {
		t.Fatalf("retain until = %v, want %v", got.RetainUntil, want)
	}
	transcript, err := s.GetCallTranscript(ctx, got.OperationID)
	if err != nil || len(transcript.Items) != 3 || transcript.Version != 2 {
		t.Fatalf("transcript = %+v err=%v", transcript, err)
	}

	for name, f := range map[string]CallFilter{
		"mandate": {MandateID: mandateID}, "contact": {ContactID: got.ContactID}, "all": {},
	} {
		calls, err := s.ListCalls(ctx, orgID, "test", f, 10)
		if err != nil || len(calls) != 1 || calls[0].ID != got.ID {
			t.Fatalf("list by %s = %+v err=%v", name, calls, err)
		}
	}
}

// A person who declines recording keeps their words too: the transcript is
// dropped at the end and no recording is fetched.
func TestObserveCallDeclinedKeepsNothing(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, _, placed := seedCall(t, s, false)
	now := time.Now().UTC()
	providerID := "call_" + ids.New("x")
	items := []CallItem{{Kind: CallItemSpeech, Speaker: "person", Text: "No, please don't.", StartMs: 9000}}

	if _, err := s.ObserveCall(ctx, CallObservation{
		ProviderCallID: providerID, OperationID: placed.OperationID, Status: CallOngoing, StartedAt: &now,
		Transcript: items, Consent: RecordConsentDeclined, ConsentAtMs: int32Ptr(9000),
	}, now); err != nil {
		t.Fatal(err)
	}
	got, err := s.ObserveCall(ctx, CallObservation{
		ProviderCallID: providerID, Status: CallEnded, EndedAt: &now, Ended: true,
		RecordingURL: "https://rec.example/2.wav", Transcript: items,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.RecordingStatus != RecordingDeclined || got.RecordingSource != "" {
		t.Fatalf("recording = %s source=%q, want declined and nothing to fetch", got.RecordingStatus, got.RecordingSource)
	}
	if transcript, _ := s.GetCallTranscript(ctx, got.OperationID); len(transcript.Items) != 0 {
		t.Fatalf("a declined call kept its transcript: %+v", transcript.Items)
	}
}

// A call that ends before the person answered the recording question (a
// voicemail, a hangup, a consent report that never landed) keeps neither the
// recording nor the transcript: silence is not agreement.
func TestObserveCallUnknownConsentKeepsNothing(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, _, placed := seedCall(t, s, false)
	now := time.Now().UTC()
	providerID := "call_" + ids.New("x")
	items := []CallItem{{Kind: CallItemSpeech, Speaker: "shadway", Text: "Hi, this is Shadway.", StartMs: 1000}}

	if _, err := s.ObserveCall(ctx, CallObservation{
		ProviderCallID: providerID, OperationID: placed.OperationID, Status: CallOngoing, StartedAt: &now, Transcript: items,
	}, now); err != nil {
		t.Fatal(err)
	}
	got, err := s.ObserveCall(ctx, CallObservation{
		ProviderCallID: providerID, Status: CallEnded, EndedAt: &now, Ended: true,
		RecordingURL: "https://rec.example/5.wav", Transcript: items,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.Consent != RecordConsentUnknown || got.RecordingStatus == RecordingPending {
		t.Fatalf("consent=%s recording=%s, want unknown and nothing queued", got.Consent, got.RecordingStatus)
	}
	claimed, err := s.ClaimDueRecordings(ctx, now.Add(time.Second), now.Add(5*time.Minute), 100)
	if err != nil || containsCall(claimed, got.ID) {
		t.Fatalf("a recording with no consent was claimed for copying (err=%v)", err)
	}
	if transcript, _ := s.GetCallTranscript(ctx, got.OperationID); len(transcript.Items) != 0 {
		t.Fatalf("a call with no consent kept its transcript: %+v", transcript.Items)
	}
}

// Agreement that lands after the call ended (the analysis webhook carries the
// consent tool call the ended webhook missed) still keeps the recording and
// the transcript.
func TestObserveCallLateConsentKeepsTheRecording(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, _, placed := seedCall(t, s, false)
	now := time.Now().UTC()
	providerID := "call_" + ids.New("x")
	agreed := true
	items := []CallItem{
		{Kind: CallItemSpeech, Speaker: "person", Text: "Sure, record it.", StartMs: 9000},
		{Kind: CallItemConsent, Agreed: &agreed, StartMs: 9000},
	}

	if _, err := s.ObserveCall(ctx, CallObservation{
		ProviderCallID: providerID, OperationID: placed.OperationID, Status: CallEnded, StartedAt: &now, EndedAt: &now,
		Ended: true, RecordingURL: "https://rec.example/6.wav", Transcript: items[:1],
	}, now); err != nil {
		t.Fatal(err)
	}
	got, err := s.ObserveCall(ctx, CallObservation{
		ProviderCallID: providerID, Status: CallEnded, Ended: true, Transcript: items,
		Consent: RecordConsentAgreed, ConsentAtMs: int32Ptr(9000),
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.Consent != RecordConsentAgreed || got.RecordingStatus != RecordingPending || got.RecordingSource != "https://rec.example/6.wav" {
		t.Fatalf("consent=%s recording=%s source=%q, want the recording queued", got.Consent, got.RecordingStatus, got.RecordingSource)
	}
	if transcript, _ := s.GetCallTranscript(ctx, got.OperationID); len(transcript.Items) != 2 {
		t.Fatalf("transcript = %+v, want it kept once consent arrived", transcript.Items)
	}
}

// Retell delivers webhooks without blocking and retries failures, so a live
// transcript update can arrive after a newer one, or after the call ended. A
// stale update never replaces words the record already holds.
func TestObserveCallLateTranscriptKeepsNewerWords(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, _, placed := seedCall(t, s, false)
	now := time.Now().UTC()
	providerID := "call_" + ids.New("x")
	agreed := true
	turns := []CallItem{
		{Kind: CallItemSpeech, Speaker: "shadway", Text: "Can you do Thursday at 2?", StartMs: 1000},
		{Kind: CallItemConsent, Agreed: &agreed, StartMs: 2000},
		{Kind: CallItemSpeech, Speaker: "person", Text: "Thursday at 2 works.", StartMs: 4000},
	}
	observe := func(obs CallObservation) {
		t.Helper()
		obs.ProviderCallID = providerID
		if _, err := s.ObserveCall(ctx, obs, now); err != nil {
			t.Fatal(err)
		}
	}
	words := func() int {
		t.Helper()
		transcript, err := s.GetCallTranscript(ctx, placed.OperationID)
		if err != nil {
			t.Fatal(err)
		}
		return len(transcript.Items)
	}

	observe(CallObservation{OperationID: placed.OperationID, Status: CallOngoing, StartedAt: &now, Transcript: turns, Consent: RecordConsentAgreed})
	observe(CallObservation{Status: CallOngoing, Transcript: turns[:1]})
	if n := words(); n != 3 {
		t.Fatalf("an older live update replaced a newer one: %d items, want 3", n)
	}

	observe(CallObservation{Status: CallEnded, EndedAt: &now, Ended: true, Transcript: turns})
	observe(CallObservation{Status: CallOngoing, Transcript: turns[:2]})
	if n := words(); n != 3 {
		t.Fatalf("a live update after the call ended replaced the final transcript: %d items, want 3", n)
	}

	// The final transcript is the vendor's settled account: it replaces a
	// live one even when it merged turns and so holds fewer items.
	merged := []CallItem{{Kind: CallItemSpeech, Speaker: "shadway", Text: "Can you do Thursday at 2? Great.", StartMs: 1000}}
	observe(CallObservation{Status: CallEnded, Ended: true, Transcript: merged})
	if n := words(); n != 1 {
		t.Fatalf("the final transcript did not replace the record: %d items, want 1", n)
	}
}

// A call carrying a protected value keeps neither words nor audio, and a turn
// whose words trip the guard on an ordinary call is kept as withheld.
func TestObserveCallProtectedValues(t *testing.T) {
	s := testStore(t)
	s.UseGuard(canaryGuard{Guard: protecteddata.NopGuard()})
	ctx := context.Background()
	now := time.Now().UTC()

	t.Run("sensitive call", func(t *testing.T) {
		_, _, placed := seedCall(t, s, true)
		providerID := "call_" + ids.New("x")
		got, err := s.ObserveCall(ctx, CallObservation{
			ProviderCallID: providerID, OperationID: placed.OperationID, Status: CallEnded, EndedAt: &now, Ended: true,
			RecordingURL: "https://rec.example/3.wav",
			Transcript:   []CallItem{{Kind: CallItemSpeech, Speaker: "shadway", Text: "Your member id is 12345."}},
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		if got.RecordingStatus != RecordingWithheld {
			t.Fatalf("recording = %s, want withheld", got.RecordingStatus)
		}
		if transcript, _ := s.GetCallTranscript(ctx, got.OperationID); len(transcript.Items) != 0 {
			t.Fatal("a sensitive call kept its transcript")
		}
	})

	t.Run("guarded turn", func(t *testing.T) {
		_, _, placed := seedCall(t, s, false)
		got, err := s.ObserveCall(ctx, CallObservation{
			ProviderCallID: "call_" + ids.New("x"), OperationID: placed.OperationID, Status: CallOngoing, StartedAt: &now,
			Transcript: []CallItem{
				{Kind: CallItemSpeech, Speaker: "person", Text: "My card is SECRET."},
				{Kind: CallItemSpeech, Speaker: "shadway", Text: "Thanks."},
			},
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		transcript, err := s.GetCallTranscript(ctx, got.OperationID)
		if err != nil || len(transcript.Items) != 2 {
			t.Fatalf("transcript = %+v err=%v", transcript, err)
		}
		if first := transcript.Items[0]; !first.Withheld || first.Text != "" || transcript.Items[1].Text != "Thanks." {
			t.Fatalf("items = %+v, want the first withheld and the second kept", transcript.Items)
		}
	})

	t.Run("marked mid-call", func(t *testing.T) {
		_, _, placed := seedCall(t, s, false)
		providerID := "call_" + ids.New("x")
		items := []CallItem{{Kind: CallItemSpeech, Speaker: "shadway", Text: "One moment."}}
		got, err := s.ObserveCall(ctx, CallObservation{
			ProviderCallID: providerID, OperationID: placed.OperationID, Status: CallOngoing, StartedAt: &now, Transcript: items,
		}, now)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.MarkCallSensitive(ctx, got.OperationID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.ObserveCall(ctx, CallObservation{ProviderCallID: providerID, Transcript: items}, now); err != nil {
			t.Fatal(err)
		}
		if transcript, _ := s.GetCallTranscript(ctx, got.OperationID); len(transcript.Items) != 0 {
			t.Fatal("a call marked sensitive kept its transcript")
		}
	})
}

// A recording is leased to one copier at a time, and once stored and past
// retention, the call's content is forgotten while its record stays.
func TestRecordingLeaseAndRetention(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	_, _, placed := seedCall(t, s, false)
	now := time.Now().UTC()
	providerID := "call_" + ids.New("x")
	call, err := s.ObserveCall(ctx, CallObservation{
		ProviderCallID: providerID, OperationID: placed.OperationID, Status: CallEnded, StartedAt: &now, EndedAt: &now,
		Ended: true, RecordingURL: "https://rec.example/4.wav", Consent: RecordConsentAgreed,
		Transcript: []CallItem{{Kind: CallItemSpeech, Speaker: "person", Text: "Hello."}},
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	claimed, err := s.ClaimDueRecordings(ctx, now.Add(time.Second), now.Add(5*time.Minute), 100)
	if err != nil || !containsCall(claimed, call.ID) {
		t.Fatalf("first claim = %d calls err=%v, want this call", len(claimed), err)
	}
	again, err := s.ClaimDueRecordings(ctx, now.Add(2*time.Second), now.Add(5*time.Minute), 100)
	if err != nil || containsCall(again, call.ID) {
		t.Fatalf("a leased recording was claimed twice")
	}
	if err := s.SetRecordingStored(ctx, call, "calls/x.wav", 1024); err != nil {
		t.Fatal(err)
	}

	expired, err := s.ListExpiredCallContent(ctx, now.AddDate(0, 0, 91), 100)
	if err != nil || !containsCall(expired, call.ID) {
		t.Fatalf("expired = %d err=%v, want this call", len(expired), err)
	}
	if err := s.ForgetCallContent(ctx, call); err != nil {
		t.Fatal(err)
	}
	after, err := s.GetCall(ctx, call.OrgID, call.Mode, call.ID)
	if err != nil || after.RecordingStatus != RecordingDeleted || after.RecordingKey != "" || after.EndedAt == nil {
		t.Fatalf("after retention = %+v err=%v", after, err)
	}
	if transcript, _ := s.GetCallTranscript(ctx, call.OperationID); len(transcript.Items) != 0 {
		t.Fatal("retention kept the transcript")
	}
}

// A workspace that never changed its call settings reads the defaults; a
// change replaces them.
func TestPhoneSettings(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	orgID, _ := seedMandate(t, s)
	got, err := s.GetPhoneSettings(ctx, orgID, "test")
	if err != nil || got.RecordCalls != true || got.RetentionDays != 90 || got.Weekdays != 62 {
		t.Fatalf("defaults = %+v err=%v", got, err)
	}
	put, err := s.PutPhoneSettings(ctx, orgID, "test", "", PhoneSettings{
		RecordCalls: false, HoursStart: 9 * 60, HoursEnd: 17 * 60, Weekdays: 62, RetentionDays: 30,
	})
	if err != nil || put.RecordCalls || put.RetentionDays != 30 || put.HoursStart != 540 {
		t.Fatalf("put = %+v err=%v", put, err)
	}
}

func containsCall(calls []Call, id string) bool {
	for _, c := range calls {
		if c.ID == id {
			return true
		}
	}
	return false
}

// settleCallOp moves a call's operation to completed, as its driver does when
// the call is over.
func settleCallOp(t *testing.T, s *Store, executionKey string) {
	t.Helper()
	ctx := context.Background()
	op, err := s.GetOperationByExecutionKey(ctx, executionKey)
	if err != nil {
		t.Fatal(err)
	}
	opID, v := op.ID, op.StateVersion
	running, err := s.AdvanceOperation(ctx, opID, OpFence{Version: &v}, OpAdvance{Status: OpRunning})
	if err != nil {
		t.Fatal(err)
	}
	v = running.StateVersion
	now := time.Now().UTC()
	if _, err := s.AdvanceOperation(ctx, opID, OpFence{Version: &v}, OpAdvance{Status: OpCompleted, FinishedAt: &now, ReleaseLease: true}); err != nil {
		t.Fatal(err)
	}
}

// The vendor's copy of a settled call is deleted once it ended without the
// person's agreement to record, or carried a protected value. A call the person
// agreed to, one still settling, and one that only just ended are left alone.
func TestClaimDueVendorDeletes(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	ended := now.Add(-time.Hour)
	place := func(consent string, sensitive, settle bool, endedAt time.Time) Call {
		t.Helper()
		_, _, placed := seedCall(t, s, sensitive)
		call, err := s.ObserveCall(ctx, CallObservation{
			ProviderCallID: "call_" + ids.New("x"), OperationID: placed.OperationID, Status: CallEnded,
			StartedAt: &endedAt, EndedAt: &endedAt, Ended: true, Consent: consent,
		}, endedAt)
		if err != nil {
			t.Fatal(err)
		}
		if settle {
			settleCallOp(t, s, call.OperationID)
		}
		return call
	}
	declined := place(RecordConsentDeclined, false, true, ended)
	unknown := place("", false, true, ended)
	sensitive := place(RecordConsentAgreed, true, true, ended)
	agreed := place(RecordConsentAgreed, false, true, ended)
	open := place(RecordConsentDeclined, false, false, ended)
	recent := place(RecordConsentDeclined, false, true, now)
	// An inbound call has no operation of its own; once it ended it is settled.
	inboundID := "call_in_" + ids.New("x")
	orgID, _, _ := seedCall(t, s, false)
	if _, err := s.RecordInboundCall(ctx, InboundCall{
		ProviderCallID: inboundID, OrgID: orgID, Mode: "test", From: "+15105550172", To: "+14155550142", At: ended,
	}); err != nil {
		t.Fatal(err)
	}
	inbound, err := s.ObserveCall(ctx, CallObservation{
		ProviderCallID: inboundID, Status: CallEnded, StartedAt: &ended, EndedAt: &ended, Ended: true,
	}, ended)
	if err != nil {
		t.Fatal(err)
	}

	claimed, err := s.ClaimDueVendorDeletes(ctx, now, now.Add(-30*time.Minute), now.Add(15*time.Minute), 100)
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]Call{"declined": declined, "unknown": unknown, "sensitive": sensitive, "inbound": inbound} {
		if !containsCall(claimed, c.ID) {
			t.Fatalf("%s call was not claimed for deletion", name)
		}
	}
	for name, c := range map[string]Call{"agreed": agreed, "still settling": open, "just ended": recent} {
		if containsCall(claimed, c.ID) {
			t.Fatalf("%s call was claimed for deletion", name)
		}
	}

	// A leased delete isn't claimed again until its lease runs out; one marked
	// done never is.
	if again, _ := s.ClaimDueVendorDeletes(ctx, now, now.Add(-30*time.Minute), now.Add(15*time.Minute), 100); containsCall(again, declined.ID) {
		t.Fatal("a leased delete was claimed twice")
	}
	if err := s.SetVendorDeleted(ctx, declined, now); err != nil {
		t.Fatal(err)
	}
	later := now.Add(time.Hour)
	retry, err := s.ClaimDueVendorDeletes(ctx, later, later.Add(-30*time.Minute), later.Add(15*time.Minute), 100)
	if err != nil {
		t.Fatal(err)
	}
	if containsCall(retry, declined.ID) || !containsCall(retry, unknown.ID) {
		t.Fatal("after the lease: want the failed delete retried and the done one left alone")
	}
}
