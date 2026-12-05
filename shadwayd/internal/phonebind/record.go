package phonebind

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/phone"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/operation"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// CallRecorder keeps the record people read about each call: it folds every
// verified call webhook's detail (timing, transcript, recording, analysis)
// into the call's row. It runs beside the event path, never through it, so
// none of the call's content reaches the planner.
type CallRecorder struct {
	store *storage.Store
	clock shadway.Clock
	log   *slog.Logger
}

var _ phone.CallObserver = (*CallRecorder)(nil)

// NewCallRecorder builds the recorder.
func NewCallRecorder(store *storage.Store, clock shadway.Clock, log *slog.Logger) *CallRecorder {
	return &CallRecorder{store: store, clock: clock, log: log}
}

// ObserveCall implements phone.CallObserver. A call this deployment did not
// place or answer (another deployment sharing the vendor account) is ignored.
func (r *CallRecorder) ObserveCall(ctx context.Context, d phone.CallDetail) error {
	obs := storage.CallObservation{
		ProviderCallID: d.CallID, OperationID: d.OperationID, Status: d.Status,
		StartedAt: d.StartedAt, EndedAt: d.EndedAt, DurationMs: d.DurationMs,
		EndReason: d.EndReason, Summary: d.Summary, Voicemail: d.Voicemail,
		RecordingURL: d.RecordingURL,
		Ended: d.Kind == phone.DetailEnded || d.Kind == phone.DetailAnalyzed ||
			d.Status == phone.StatusEnded || d.Status == phone.StatusNotConnected || d.Status == phone.StatusError,
	}
	if d.Transcript != nil {
		items, consent := callItems(d.Transcript)
		obs.Transcript = items
		if consent != nil {
			obs.Consent = storage.RecordConsentDeclined
			if *consent.Agreed {
				obs.Consent = storage.RecordConsentAgreed
			}
			at := int32(consent.StartMs)
			obs.ConsentAtMs = &at
		}
	}
	_, err := r.store.ObserveCall(ctx, obs, r.clock.Now().UTC())
	if errors.Is(err, storage.ErrNotFound) {
		r.log.DebugContext(ctx, "phone: webhook for a call this deployment did not place", "call_id", d.CallID)
		return nil
	}
	return err
}

// callItems turns the vendor-neutral transcript into what a person reads:
// what each side said, the moment a commitment was agreed, the answer to the
// recording question, and the actions Shadway took. Context the runtime
// injected stays out (notes have their own record), except that an approved
// commitment's verdict marks when it was agreed. It also returns the consent
// item, if the person answered.
func callItems(raw []phone.TranscriptItem) ([]storage.CallItem, *storage.CallItem) {
	items := make([]storage.CallItem, 0, len(raw))
	var consent *storage.CallItem
	// A commitment the gate held for approval is agreed when its approval is
	// injected, not when it was asked. Several can wait at once, so held keeps
	// each in order and an approval is matched by the commitment it names.
	var held []string
	for _, t := range raw {
		switch t.Kind {
		case phone.ItemSpeech:
			speaker := "shadway"
			if t.Speaker == phone.SpeakerPerson {
				speaker = "person"
			}
			items = append(items, storage.CallItem{Kind: storage.CallItemSpeech, Speaker: speaker, Text: t.Text, StartMs: t.StartMs, EndMs: t.EndMs})
		case phone.ItemTool:
			switch t.Tool {
			case phone.CommitFunctionName:
				summary := argString(t.Arguments, "summary")
				switch resultField(t.Result) {
				case operation.CommitApproved:
					items = append(items, storage.CallItem{Kind: storage.CallItemAgreed, Text: summary, StartMs: t.StartMs})
				case operation.CommitPending:
					held = append(held, summary)
				}
			case phone.RecordConsentFunctionName:
				agreed, ok := argBool(t.Arguments, "agreed")
				if !ok || consent != nil {
					continue
				}
				item := storage.CallItem{Kind: storage.CallItemConsent, Agreed: &agreed, StartMs: t.StartMs}
				items = append(items, item)
				consent = &item
			case phone.ActionFunctionName:
				items = append(items, storage.CallItem{
					Kind: storage.CallItemAction, Action: argString(t.Arguments, "action"),
					Status: resultField(t.Result), StartMs: t.StartMs,
				})
			}
		case phone.ItemInjected:
			text := strings.TrimSpace(t.Text)
			if summary, ok := approvedCommitment(held, text); ok {
				items = append(items, storage.CallItem{Kind: storage.CallItemAgreed, Text: summary, StartMs: t.StartMs})
				held = slices.DeleteFunc(held, func(h string) bool { return h == summary })
				continue
			}
			// A declined commitment stops waiting too, so it can't be matched later.
			held = slices.DeleteFunc(held, func(h string) bool { return h != "" && text == verdictContext(false, h) })
		}
	}
	return items, consent
}

// approvedCommitment finds the held commitment an injected line approves. A
// verdict names its commitment; one from before verdicts did is matched only
// when a single commitment was waiting, since with two it could mean either.
func approvedCommitment(held []string, text string) (string, bool) {
	for _, summary := range held {
		if summary != "" && text == verdictContext(true, summary) {
			return summary, true
		}
	}
	if len(held) == 1 && text == verdictApprovedContext {
		return held[0], true
	}
	return "", false
}

// argString reads one string argument from a tool call's JSON arguments.
func argString(args, key string) string {
	var m map[string]any
	if json.Unmarshal([]byte(args), &m) != nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func argBool(args, key string) (bool, bool) {
	var m map[string]any
	if json.Unmarshal([]byte(args), &m) != nil {
		return false, false
	}
	b, ok := m[key].(bool)
	return b, ok
}

// resultField reads the "result" token a Shadway tool answered with.
func resultField(result string) string {
	var m struct {
		Result string `json:"result"`
	}
	if json.Unmarshal([]byte(result), &m) != nil {
		return ""
	}
	return m.Result
}

// VerifyConsent verifies a Retell consent-report delivery's signature with the
// same key every other Retell webhook uses.
func (b *Binding) VerifyConsent(ctx context.Context, hdr http.Header, body []byte, now time.Time) error {
	return b.provider.VerifyWebhook(ctx, hdr, body, now)
}

// RecordConsent records the person's answer to the recording question on the
// call it was given in, timed from the call's start. A call this deployment
// did not place or answer is ignored.
func (b *Binding) RecordConsent(ctx context.Context, c phone.RecordConsent, now time.Time) error {
	obs := storage.CallObservation{
		ProviderCallID: c.CallID, OperationID: c.OperationID, Consent: storage.RecordConsentDeclined,
	}
	if c.Agreed {
		obs.Consent = storage.RecordConsentAgreed
	}
	if call, err := b.store.GetCallByProviderID(ctx, c.CallID); err == nil && call.StartedAt != nil {
		at := int32(max(0, min(now.Sub(*call.StartedAt).Milliseconds(), 1<<31-1)))
		obs.ConsentAtMs = &at
	}
	_, err := b.store.ObserveCall(ctx, obs, now.UTC())
	if errors.Is(err, storage.ErrNotFound) {
		return nil
	}
	return err
}
