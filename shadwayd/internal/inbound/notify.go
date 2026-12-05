package inbound

import (
	"context"
	"log/slog"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// DispositionNotified records that a text went to a person because no job or
// agent took it.
const DispositionNotified = "notified"

// AttentionChannel delivers a new attention item somewhere people already
// look, such as a Slack or Teams channel. Email needs no channel: the item's
// own transaction queues it through the notification outbox. A channel
// failure is logged, never retried by routing: the item stays open in Needs
// you either way.
type AttentionChannel interface {
	Notify(ctx context.Context, item storage.AttentionItem) error
}

// Acknowledger sends the one neutral acknowledgment a contact may get when no
// agent answers. *smsbind.Binding satisfies it.
type Acknowledger interface {
	Acknowledge(ctx context.Context, conv storage.Conversation, text string) error
}

// NotifyStep is the last routing step: the text is logged to its
// conversation (it already is) and raised to a person. It always handles the
// message. At most one neutral acknowledgment goes back, and only when
// Acknowledger is set and the item is new, so a burst of texts gets one.
type NotifyStep struct {
	Store    IntakeStore
	Channels []AttentionChannel
	// Ack is nil to send no acknowledgment, the default.
	Ack    Acknowledger
	Logger *slog.Logger
}

var _ Step = (*NotifyStep)(nil)

// Handle implements Step.
func (s *NotifyStep) Handle(ctx context.Context, m Message) (Outcome, bool, error) {
	item, created, err := s.Store.RaiseAttention(ctx, storage.AttentionRaise{
		Conversation: m.Conversation, MessageID: m.Message.ID, Summary: attentionSummary(m.Message),
	})
	if err != nil {
		return Outcome{}, false, err
	}
	if created {
		for _, ch := range s.Channels {
			if err := ch.Notify(ctx, item); err != nil {
				s.Logger.Warn("inbound: notify channel", "item", item.ID, "err", err)
			}
		}
		if err := s.acknowledge(ctx, m); err != nil {
			s.Logger.Warn("inbound: acknowledge", "conversation", m.Conversation.ID, "err", err)
		}
	}
	return Outcome{Disposition: DispositionNotified}, true, nil
}

// acknowledge sends the neutral acknowledgment when it is safe to: never to
// a group thread, an opted-out contact, a non-US sender, or another
// workspace number (two numbers acknowledging each other would loop).
func (s *NotifyStep) acknowledge(ctx context.Context, m Message) error {
	conv := m.Conversation
	if s.Ack == nil || m.Message.GroupThread || conv.Consent == storage.ConsentOptedOut ||
		!strings.HasPrefix(conv.ContactAddress, "+1") || len(conv.ContactAddress) != 12 {
		return nil
	}
	own, err := s.Store.IsWorkspaceNumber(ctx, conv.ContactAddress)
	if err != nil || own {
		return err
	}
	org, err := s.Store.GetOrganization(ctx, conv.OrgID)
	if err != nil {
		return err
	}
	return s.Ack.Acknowledge(ctx, conv, acknowledgment(org.Name))
}

// acknowledgment is the whole of what a contact hears when no agent
// answers: who received the text, and that a person has it. The attention
// item exists before this is sent, so the second half is true.
func acknowledgment(orgName string) string {
	return "Thanks for texting " + orgName + ". We received your message and passed it to the team."
}

// attentionSummary is the line Needs you shows for an unhandled text.
func attentionSummary(msg storage.ConversationMessage) string {
	switch {
	case msg.BodyWithheld:
		return "Unanswered text (withheld: it contained a protected value)"
	case msg.GroupThread:
		return "Unanswered group text: " + oneLine(msg.Body, 160)
	case strings.TrimSpace(msg.Body) == "":
		return "Unanswered text with no words (media only)"
	}
	return "Unanswered text: " + oneLine(msg.Body, 160)
}
