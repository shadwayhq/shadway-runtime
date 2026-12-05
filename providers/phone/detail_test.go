package phone_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/phone"
	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retelltest"
)

type recordingObserver struct {
	got []phone.CallDetail
	err error
}

func (o *recordingObserver) ObserveCall(_ context.Context, d phone.CallDetail) error {
	o.got = append(o.got, d)
	return o.err
}

func observedTranslator(t *testing.T, srv *retelltest.Server, o phone.CallObserver) provider.Translator {
	t.Helper()
	p, err := phone.New(phone.Config{
		APIKey: retelltest.APIKey, BaseURL: srv.URL(),
		Store: newMemStore(), Clock: memClock{now: time.Now()},
	})
	if err != nil {
		t.Fatal(err)
	}
	p.SetCallObserver(o)
	return p.Descriptor().Translator
}

// A transcript carries turns with word timings, a tool call split across an
// invocation and its result, and context the runtime injected. The observer
// gets them flattened, timed, and joined, while the routed event payload stays
// free of any transcript content.
func TestTranslatorHandsCallDetailToObserver(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	obs := &recordingObserver{}
	tr := observedTranslator(t, srv, obs)
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"event":"call_ended","call":{
		"call_id":"call_1","call_status":"ended","direction":"outbound",
		"from_number":"+14155550142","to_number":"+15105550172",
		"start_timestamp":1791374400000,"end_timestamp":1791374534000,"duration_ms":134000,
		"disconnection_reason":"user_hangup","recording_url":"https://rec.example/1.wav",
		"metadata":{"shadway_operation_id":"exec:t1:w1:0"},
		"transcript_with_tool_calls":[
			{"role":"agent","content":"Hi Omar.","words":[{"word":"Hi","start":0.1,"end":0.3},{"word":"Omar.","start":0.3,"end":0.9}]},
			{"role":"user","content":"Wednesday at 2 is best.","words":[{"word":"Wednesday","start":31.0,"end":31.5},{"word":"best.","start":32.2,"end":32.6}]},
			{"role":"tool_call_invocation","tool_call_id":"tc1","name":"shadway_commit","arguments":"{\"summary\":\"Wed Oct 15 at 2:00\"}"},
			{"role":"tool_call_result","tool_call_id":"tc1","content":"{\"result\":\"approved\"}","successful":true},
			{"role":"injected","content":"Also ask about parking.","time_sec":33.5},
			{"role":"dtmf","digit":"1"}
		]}}`)

	ev, ok, err := tr.Translate(context.Background(), srv.SignDelivery(body, now), body, now)
	if err != nil || !ok {
		t.Fatalf("translate: ok=%v err=%v", ok, err)
	}
	if _, has := ev.Payload["transcript"]; has {
		t.Fatal("the routed event must not carry the transcript")
	}
	if len(obs.got) != 1 {
		t.Fatalf("observer calls = %d, want 1", len(obs.got))
	}
	d := obs.got[0]
	if d.Kind != phone.DetailEnded || d.CallID != "call_1" || d.OperationID != "exec:t1:w1:0" {
		t.Fatalf("detail identity = %+v", d)
	}
	if d.RecordingURL != "https://rec.example/1.wav" || d.EndReason != "user_hangup" || *d.DurationMs != 134000 {
		t.Fatalf("detail outcome = %+v", d)
	}
	if d.StartedAt == nil || !d.StartedAt.Equal(time.UnixMilli(1791374400000)) {
		t.Fatalf("started at = %v", d.StartedAt)
	}
	want := []phone.TranscriptItem{
		{Kind: phone.ItemSpeech, Speaker: phone.SpeakerAgent, Text: "Hi Omar.", StartMs: 100, EndMs: 900},
		{Kind: phone.ItemSpeech, Speaker: phone.SpeakerPerson, Text: "Wednesday at 2 is best.", StartMs: 31000, EndMs: 32600},
		{Kind: phone.ItemTool, Tool: "shadway_commit", Arguments: `{"summary":"Wed Oct 15 at 2:00"}`, Result: `{"result":"approved"}`, StartMs: 32600, EndMs: 32600},
		{Kind: phone.ItemInjected, Text: "Also ask about parking.", StartMs: 33500, EndMs: 33500},
	}
	if len(d.Transcript) != len(want) {
		t.Fatalf("transcript = %+v", d.Transcript)
	}
	for i, w := range want {
		got := d.Transcript[i]
		if got.OK != nil {
			if !*got.OK {
				t.Fatalf("item %d: tool should have succeeded", i)
			}
			got.OK = nil
		}
		if got != w {
			t.Fatalf("item %d = %+v, want %+v", i, got, w)
		}
	}
}

// A failed record write fails the delivery as retryable, so the vendor
// redelivers rather than the call losing its record.
func TestTranslatorObserverFailureIsRetryable(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	tr := observedTranslator(t, srv, &recordingObserver{err: errors.New("db down")})
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"event":"call_started","call":{"call_id":"call_1","call_status":"ongoing"}}`)

	_, ok, err := tr.Translate(context.Background(), srv.SignDelivery(body, now), body, now)
	if ok || !errors.Is(err, provider.ErrIngressNotReady) {
		t.Fatalf("ok=%v err=%v, want a retryable error", ok, err)
	}
}

// A live transcript_updated carries the transcript beside the call object,
// not inside it. The observer still gets the words, so the live transcript
// shows during the call instead of only once it ends.
func TestTranslatorReadsTheLiveTranscriptBesideTheCall(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	obs := &recordingObserver{}
	tr := observedTranslator(t, srv, obs)
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"event":"transcript_updated",
		"call":{"call_id":"call_1","call_status":"ongoing","metadata":{"shadway_operation_id":"exec:t1:w1:0"}},
		"transcript_with_tool_calls":[
			{"role":"agent","content":"Can you hear me clearly?"},
			{"role":"user","content":"Yes."}
		]}`)
	if _, _, err := tr.Translate(context.Background(), srv.SignDelivery(body, now), body, now); err != nil {
		t.Fatalf("translate: %v", err)
	}
	if len(obs.got) != 1 || len(obs.got[0].Transcript) != 2 || obs.got[0].Transcript[1].Text != "Yes." {
		t.Fatalf("detail = %+v, want the live transcript's two turns", obs.got)
	}
}
