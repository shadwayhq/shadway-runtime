package phonebind

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/objectstore/memstore"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func ptrBool(b bool) *bool { return &b }

// What a person reads is what each side said, the moments things were agreed,
// the answer to the recording question and the actions taken. A commitment
// the gate held is agreed when its approval is injected, not when asked;
// other injected context stays out.
func TestCallItems(t *testing.T) {
	raw := []phone.TranscriptItem{
		{Kind: phone.ItemSpeech, Speaker: phone.SpeakerAgent, Text: "Is it OK if I record this call?", StartMs: 10000, EndMs: 13000},
		{Kind: phone.ItemSpeech, Speaker: phone.SpeakerPerson, Text: "Sure.", StartMs: 14000, EndMs: 14500},
		{Kind: phone.ItemTool, Tool: phone.RecordConsentFunctionName, Arguments: `{"agreed":true}`, Result: `{"result":"ok"}`, OK: ptrBool(true), StartMs: 14500},
		{Kind: phone.ItemTool, Tool: phone.CommitFunctionName, Arguments: `{"summary":"Wed Oct 15 at 2:00"}`, Result: `{"result":"approved"}`, StartMs: 36000},
		{Kind: phone.ItemTool, Tool: phone.CommitFunctionName, Arguments: `{"summary":"Parking pass"}`, Result: `{"result":"pending"}`, StartMs: 50000},
		{Kind: phone.ItemInjected, Text: "Your operating limits were updated.", StartMs: 51000},
		{Kind: phone.ItemInjected, Text: verdictApprovedContext, StartMs: 70000},
		{Kind: phone.ItemTool, Tool: phone.ActionFunctionName, Arguments: `{"action":"calendar.create_event"}`, Result: `{"result":"ok"}`, StartMs: 80000},
	}
	items, consent := callItems(raw)

	if consent == nil || !*consent.Agreed || consent.StartMs != 14500 {
		t.Fatalf("consent = %+v, want agreed at 14500", consent)
	}
	want := []storage.CallItem{
		{Kind: storage.CallItemSpeech, Speaker: "shadway", Text: "Is it OK if I record this call?", StartMs: 10000, EndMs: 13000},
		{Kind: storage.CallItemSpeech, Speaker: "person", Text: "Sure.", StartMs: 14000, EndMs: 14500},
		{Kind: storage.CallItemConsent, StartMs: 14500},
		{Kind: storage.CallItemAgreed, Text: "Wed Oct 15 at 2:00", StartMs: 36000},
		{Kind: storage.CallItemAgreed, Text: "Parking pass", StartMs: 70000},
		{Kind: storage.CallItemAction, Action: "calendar.create_event", Status: "ok", StartMs: 80000},
	}
	if len(items) != len(want) {
		t.Fatalf("items = %+v", items)
	}
	for i := range want {
		got := items[i]
		got.Agreed = nil
		if got != want[i] {
			t.Fatalf("item %d = %+v, want %+v", i, got, want[i])
		}
	}
}

// Two commitments can be held at once: answering A frees its slot, and the
// call can ask about B before A's approval reaches it. An approval names the
// commitment it covers, so the record marks A agreed, never B.
func TestCallItemsMatchesAnApprovalToItsCommitment(t *testing.T) {
	raw := []phone.TranscriptItem{
		{Kind: phone.ItemTool, Tool: phone.CommitFunctionName, Arguments: `{"summary":"Thursday at 2"}`, Result: `{"result":"pending"}`, StartMs: 10000},
		{Kind: phone.ItemTool, Tool: phone.CommitFunctionName, Arguments: `{"summary":"Waive the deposit"}`, Result: `{"result":"pending"}`, StartMs: 20000},
		{Kind: phone.ItemInjected, Text: verdictContext(true, "Thursday at 2"), StartMs: 30000},
		{Kind: phone.ItemInjected, Text: verdictContext(false, "Waive the deposit"), StartMs: 40000},
	}
	items, _ := callItems(raw)

	want := []storage.CallItem{{Kind: storage.CallItemAgreed, Text: "Thursday at 2", StartMs: 30000}}
	if len(items) != len(want) || items[0] != want[0] {
		t.Fatalf("items = %+v, want only %+v", items, want)
	}
}

// An approval injected before verdicts named their commitment can only be
// matched when one commitment was waiting; with two, the record does not guess.
func TestCallItemsUnnamedApprovalNeverGuesses(t *testing.T) {
	raw := []phone.TranscriptItem{
		{Kind: phone.ItemTool, Tool: phone.CommitFunctionName, Arguments: `{"summary":"Thursday at 2"}`, Result: `{"result":"pending"}`, StartMs: 10000},
		{Kind: phone.ItemTool, Tool: phone.CommitFunctionName, Arguments: `{"summary":"Waive the deposit"}`, Result: `{"result":"pending"}`, StartMs: 20000},
		{Kind: phone.ItemInjected, Text: verdictApprovedContext, StartMs: 30000},
	}
	if items, _ := callItems(raw); len(items) != 0 {
		t.Fatalf("items = %+v, want no agreed moment from an ambiguous approval", items)
	}
}

// A declined commitment stops waiting, so a later unnamed approval is matched
// to the one commitment still held.
func TestCallItemsDeclinedCommitmentStopsWaiting(t *testing.T) {
	raw := []phone.TranscriptItem{
		{Kind: phone.ItemTool, Tool: phone.CommitFunctionName, Arguments: `{"summary":"Waive the deposit"}`, Result: `{"result":"pending"}`, StartMs: 10000},
		{Kind: phone.ItemInjected, Text: verdictContext(false, "Waive the deposit"), StartMs: 15000},
		{Kind: phone.ItemTool, Tool: phone.CommitFunctionName, Arguments: `{"summary":"Thursday at 2"}`, Result: `{"result":"pending"}`, StartMs: 20000},
		{Kind: phone.ItemInjected, Text: verdictApprovedContext, StartMs: 30000},
	}
	items, _ := callItems(raw)
	if len(items) != 1 || items[0].Text != "Thursday at 2" {
		t.Fatalf("items = %+v, want only Thursday at 2 agreed", items)
	}
}

// The agent hears which commitment a verdict is about, so it never states one
// that is still waiting.
func TestVerdictUpdateNamesTheCommitment(t *testing.T) {
	for _, approved := range []bool{true, false} {
		u := verdictUpdate(approved, "Waive the deposit")
		if !strings.Contains(u.AdditionalContext, `"Waive the deposit"`) || !u.TriggerResponse {
			t.Fatalf("verdict (approved=%v) = %+v, want it to name the commitment and ask for a response", approved, u)
		}
	}
	if u := verdictUpdate(true, ""); u.AdditionalContext != verdictApprovedContext {
		t.Fatalf("a verdict with no summary = %q, want the unnamed approval", u.AdditionalContext)
	}
}

// A finished call's recording, kept with the person's agreement, is copied
// from the vendor into the workspace's bucket, and the record then points at
// the copy.
func TestRecordingKeeperCopiesRecording(t *testing.T) {
	f := newOpDriverFixture(t)
	ctx := context.Background()
	vendor := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write([]byte("RIFF....WAVE"))
	}))
	t.Cleanup(vendor.Close)

	now := time.Now().UTC()
	call, err := f.store.ObserveCall(ctx, storage.CallObservation{
		ProviderCallID: f.callID, Status: storage.CallEnded, StartedAt: &now, EndedAt: &now, Ended: true,
		RecordingURL: vendor.URL + "/rec.wav", Consent: storage.RecordConsentAgreed,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	if call.RecordingStatus != storage.RecordingPending {
		t.Fatalf("recording = %s, want pending", call.RecordingStatus)
	}

	objects := memstore.New()
	keeper := NewRecordingKeeper(f.store, objects, &testClock{t: now.Add(time.Second)}, slog.Default())
	keeper.http = vendor.Client()
	keeper.Pass(ctx)

	got, err := f.store.GetCall(ctx, call.OrgID, call.Mode, call.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.RecordingStatus != storage.RecordingStored || got.RecordingSource != "" || *got.RecordingBytes != 12 {
		t.Fatalf("after copy = %+v", got)
	}
	obj, err := objects.Get(ctx, got.RecordingKey)
	if err != nil || obj.Size != 12 {
		t.Fatalf("stored object size=%d err=%v", obj.Size, err)
	}
}

// fakeCallRecords stands in for the vendor's copy of calls.
type fakeCallRecords struct {
	deleted []string
	err     error
}

func (f *fakeCallRecords) DeleteCall(_ context.Context, callID string) error {
	if f.err != nil {
		return f.err
	}
	f.deleted = append(f.deleted, callID)
	return nil
}

// A settled call the person declined to have recorded has its copy at the vendor
// deleted, once; a failed delete is retried rather than counted as done.
func TestRecordingKeeperDeletesTheVendorCopy(t *testing.T) {
	f := newOpDriverFixture(t)
	ctx := context.Background()
	f.ingest(t, phone.KindCallStarted, f.callID+":call_started", map[string]any{"status": phone.StatusOngoing})
	f.ingest(t, phone.KindCallEnded, f.callID+":call_ended", map[string]any{"status": phone.StatusEnded})
	f.ingest(t, phone.KindCallAnalyzed, f.callID+":call_analyzed", map[string]any{"status": phone.StatusEnded, "summary": "declined"})
	ended := f.clock.Now().Add(-time.Hour)
	if _, err := f.store.ObserveCall(ctx, storage.CallObservation{
		ProviderCallID: f.callID, Status: storage.CallEnded, StartedAt: &ended, EndedAt: &ended, Ended: true,
		Consent: storage.RecordConsentDeclined,
	}, ended); err != nil {
		t.Fatal(err)
	}

	vendor := &fakeCallRecords{err: errors.New("retell: 500")}
	keeper := NewRecordingKeeper(f.store, nil, f.clock, slog.Default())
	keeper.SetVendor(vendor)
	keeper.Pass(ctx)
	if len(vendor.deleted) != 0 {
		t.Fatalf("deleted = %v on a failing vendor", vendor.deleted)
	}

	vendor.err = nil
	f.clock.advance(vendorDeleteLease + time.Minute)
	keeper.Pass(ctx)
	keeper.Pass(ctx)
	if len(vendor.deleted) != 1 || vendor.deleted[0] != f.callID {
		t.Fatalf("deleted = %v, want the call deleted once after the retry", vendor.deleted)
	}
}
