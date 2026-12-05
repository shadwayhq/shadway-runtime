package threads

import (
	"encoding/json"
	"fmt"
	"slices"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Stream payloads. The contract shapes every event as {type, data}; these are
// the data halves the generated models do not cover, because the streaming
// operations are excluded from generation.
type (
	textDelta struct {
		ReplyID string `json:"reply_id"`
		Delta   string `json:"delta"`
	}
	replyStatus struct {
		ReplyID string `json:"reply_id"`
		Status  string `json:"status"`
	}
	replyRef struct {
		ReplyID string `json:"reply_id"`
	}
	messageAdded struct {
		Message  gen.ThreadMessage `json:"message"`
		Revision int               `json:"revision"`
	}
	replyDone struct {
		ReplyID string     `json:"reply_id"`
		Thread  gen.Thread `json:"thread"`
	}
	replyError struct {
		ReplyID string      `json:"reply_id"`
		Code    string      `json:"code"`
		Message string      `json:"message"`
		Thread  *gen.Thread `json:"thread"`
	}
)

// Why a reply did not finish. Each code has a sentence a person can act on;
// every one is fixed by sending the message again.
const (
	codeGenerationFailed   = "generation_failed"
	codeContextUnavailable = "context_unavailable"
	codeInterrupted        = "interrupted"
	codeProtectedContent   = "protected_content"
	codeReplyReplaced      = "reply_replaced"
	codeReplyNotSaved      = "reply_not_saved"
)

func replyErrorMessage(code string) string {
	switch code {
	case codeInterrupted:
		return "The reply was interrupted. Send the message again to retry."
	case codeProtectedContent:
		return "The reply held what looks like protected data, so it was not saved. Send the message again to retry."
	case codeReplyReplaced:
		return "This reply was restarted. Follow the thread for the new one."
	default:
		return "Shadway could not finish this reply. Send the message again to retry."
	}
}

// threadView renders a thread for the wire.
func threadView(t storage.Thread, messages []storage.ThreadMessage) (gen.Thread, error) {
	view := gen.Thread{
		Id: t.ID, Object: gen.ThreadObjectThread, Title: t.Title, Mode: gen.ThreadModeJob, State: gen.ThreadState(t.State),
		Revision: t.Revision, Messages: make([]gen.ThreadMessage, len(messages)),
		Mandate: t.MandateID, Mandates: slices.Clone(t.MandateIDs),
		CreatedAt: t.CreatedAt.UTC(), UpdatedAt: t.UpdatedAt.UTC(),
	}
	if view.Mandates == nil {
		view.Mandates = []string{}
	}
	for i, m := range messages {
		view.Messages[i] = messageView(m)
	}
	if t.TurnID != nil && t.TurnClientID != nil {
		reply := &gen.ThreadReply{Id: *t.TurnID, ReplyTo: *t.TurnClientID, State: gen.ThreadReplyStateRunning}
		if t.TurnError != nil {
			reply.State = gen.ThreadReplyStateFailed
			message := replyErrorMessage(*t.TurnError)
			reply.Error = &message
		}
		view.Reply = reply
	}
	return view, nil
}

func messageView(m storage.ThreadMessage) gen.ThreadMessage {
	return gen.ThreadMessage{
		Id: m.ID, Role: gen.ThreadMessageRole(m.Role), Kind: gen.ThreadMessageKind(m.Kind),
		Text: m.Body, ReplyTo: m.ReplyTo, CreatedAt: m.CreatedAt.UTC(),
	}
}

func summaryView(t storage.ThreadListItem) gen.ThreadSummary {
	return gen.ThreadSummary{
		Id: t.ID, Object: gen.ThreadSummaryObjectThread, Title: t.Title, Mode: gen.ThreadModeJob, State: gen.ThreadState(t.State),
		Mandate: t.MandateID, CreatedAt: t.CreatedAt.UTC(), UpdatedAt: t.UpdatedAt.UTC(),
	}
}

// decodeSummary reads the stored card. The capability ids are the source of
// truth, so the wording is derived again on every read: a phrase change
// reaches old cards without a migration.
func decodeSummary(raw []byte) (*Summary, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var summary Summary
	if err := json.Unmarshal(raw, &summary); err != nil {
		return nil, fmt.Errorf("threads: decode summary: %w", err)
	}
	describeAuthority(&summary)
	if summary.Mailbox != nil {
		summary.CanDo = append(summary.CanDo, mailboxCanDo(*summary.Mailbox))
	}
	return &summary, nil
}

func decodeDraft(raw []byte) (Draft, error) {
	var draft Draft
	if len(raw) == 0 {
		return draft, nil
	}
	if err := json.Unmarshal(raw, &draft); err != nil {
		return Draft{}, fmt.Errorf("threads: decode draft: %w", err)
	}
	return draft, nil
}

func decodeLaunch(raw []byte) (*launch, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var l launch
	if err := json.Unmarshal(raw, &l); err != nil {
		return nil, fmt.Errorf("threads: decode launch: %w", err)
	}
	return &l, nil
}

func nilEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
