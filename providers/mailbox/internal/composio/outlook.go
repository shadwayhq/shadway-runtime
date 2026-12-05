package composio

// outlookMailer maps the mail.Mailer seam onto the Outlook toolkit's tool
// slugs. Toolkit quirks absorbed here, invisible above the seam:
//   - recipients are arrays, not scalar-plus-extras;
//   - replies are MESSAGE-addressed (Graph), so ThreadRef.LastMessageID is
//     the reply anchor — the ingress translator populates it on every
//     received event, and a task replies to what it received;
//   - conversation reads filter on the Graph conversation id;
//   - inbound notifications carry only a message id (push), so FetchMessage
//     is load-bearing for this toolkit's ingress path.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"

	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/mail"
)

// Outlook tool slugs (pinned schema revision: see versions.go).
const (
	outlookSendSlug       = "OUTLOOK_SEND_EMAIL"
	outlookReplySlug      = "OUTLOOK_REPLY_EMAIL"
	outlookListSlug       = "OUTLOOK_LIST_MESSAGES"
	outlookSearchSlug     = "OUTLOOK_SEARCH_MESSAGES"
	outlookFetchMsgSlug   = "OUTLOOK_GET_MESSAGE"
	outlookAttachmentSlug = "OUTLOOK_GET_ATTACHMENT"
)

type outlookMailer struct {
	client *Client
}

func (o *outlookMailer) execute(ctx context.Context, acct mail.Account, slug string, args map[string]any) (map[string]any, error) {
	resp, err := o.client.ExecuteTool(ctx, slug, ExecuteRequest{
		UserID:             acct.UserID,
		ConnectedAccountID: acct.ConnectionID,
		Version:            o.client.Version(ToolkitOutlook),
		Arguments:          args,
	})
	if err != nil {
		return nil, err
	}
	if !resp.Successful {
		return nil, &ToolError{Slug: slug, Detail: resp.ErrorText()}
	}
	return resp.Data, nil
}

func (o *outlookMailer) Send(ctx context.Context, acct mail.Account, m mail.Outgoing) (mail.Receipt, error) {
	if len(m.To) == 0 {
		return mail.Receipt{}, fmt.Errorf("mailbox: send requires a recipient")
	}
	args := map[string]any{
		"to_recipients": m.To,
		"subject":       m.Subject,
		"body":          m.BodyText,
		"is_html":       m.HTML,
	}
	if len(m.CC) > 0 {
		args["cc_recipients"] = m.CC
	}
	if len(m.BCC) > 0 {
		args["bcc_recipients"] = m.BCC
	}
	if err := o.client.attach(ctx, ToolkitOutlook, outlookSendSlug, m.Files, args); err != nil {
		return mail.Receipt{}, err
	}
	data, err := o.execute(ctx, acct, outlookSendSlug, args)
	if err != nil {
		return mail.Receipt{}, err
	}
	return outlookReceipt(data), nil
}

func (o *outlookMailer) Reply(ctx context.Context, acct mail.Account, t mail.ThreadRef, m mail.Outgoing) (mail.Receipt, error) {
	if t.LastMessageID == "" {
		// Message-addressed replies are this toolkit's only reply primitive.
		return mail.Receipt{}, fmt.Errorf("mailbox: reply on this account requires the thread's last message id")
	}
	args := map[string]any{
		"message_id": t.LastMessageID,
		"comment":    m.BodyText,
		"is_html":    m.HTML,
	}
	if len(m.CC) > 0 {
		args["cc_emails"] = m.CC
	}
	if len(m.BCC) > 0 {
		args["bcc_emails"] = m.BCC
	}
	if err := o.client.attach(ctx, ToolkitOutlook, outlookReplySlug, m.Files, args); err != nil {
		return mail.Receipt{}, err
	}
	data, err := o.execute(ctx, acct, outlookReplySlug, args)
	if err != nil {
		return mail.Receipt{}, err
	}
	receipt := outlookReceipt(data)
	if receipt.ThreadID == "" {
		receipt.ThreadID = t.ThreadID
	}
	return receipt, nil
}

func (o *outlookMailer) ReadThread(ctx context.Context, acct mail.Account, t mail.ThreadRef) (mail.Thread, error) {
	if t.ThreadID == "" {
		return mail.Thread{}, fmt.Errorf("mailbox: read_thread requires a thread id")
	}
	data, err := o.execute(ctx, acct, outlookListSlug, map[string]any{
		"filter": fmt.Sprintf("conversationId eq '%s'", t.ThreadID),
	})
	if err != nil {
		return mail.Thread{}, err
	}
	thread := mail.Thread{ThreadID: t.ThreadID}
	for _, obj := range objList(data, "messages", "value") {
		thread.Messages = append(thread.Messages, outlookMessage(obj))
	}
	sort.SliceStable(thread.Messages, func(i, j int) bool {
		return thread.Messages[i].SentAt.Before(thread.Messages[j].SentAt)
	})
	return thread, nil
}

func (o *outlookMailer) FindSent(ctx context.Context, acct mail.Account, p mail.Probe) (*mail.Receipt, error) {
	args := map[string]any{"folder": "sentitems"}
	// Subject is conditional: replies carry none (they inherit the thread's),
	// so their probe is recipient + window only, filtered below.
	if p.Subject != "" {
		args["search"] = p.Subject
	}
	data, err := o.execute(ctx, acct, outlookSearchSlug, args)
	if err != nil {
		return nil, err
	}
	// The search is folder+subject; recipient and window are filtered here,
	// because the toolkit's search primitive cannot express them precisely.
	for _, obj := range objList(data, "messages", "value") {
		msg := outlookMessage(obj)
		if !slices.Contains(msg.To, p.To) {
			continue
		}
		if !msg.SentAt.IsZero() && (msg.SentAt.Before(p.After) || msg.SentAt.After(p.Before)) {
			continue
		}
		r := outlookReceipt(obj)
		if r.MessageID != "" {
			return &r, nil
		}
	}
	return nil, nil
}

// FetchSent is unsupported: a Graph message names its folder only by an
// opaque parentFolderId, so proving it sits in Sent Items takes a second
// lookup. Reconciliation falls back to the sent-folder search.
func (o *outlookMailer) FetchSent(context.Context, mail.Account, string) (*mail.Receipt, error) {
	return nil, mail.ErrUnsupported
}

func (o *outlookMailer) FetchMessage(ctx context.Context, acct mail.Account, messageID string) (mail.Message, error) {
	data, err := o.execute(ctx, acct, outlookFetchMsgSlug, map[string]any{
		"message_id": messageID,
	})
	if err != nil {
		return mail.Message{}, err
	}
	return outlookMessage(data), nil
}

// SearchMessages runs an Outlook search over free text. Outlook's search
// primitive takes a text term; the time window and result cap are applied
// here, because the toolkit's search cannot express them precisely.
func (o *outlookMailer) SearchMessages(ctx context.Context, acct mail.Account, s mail.Search) ([]mail.Message, error) {
	args := map[string]any{}
	if q := strings.TrimSpace(s.Query); q != "" {
		args["search"] = q
	}
	data, err := o.execute(ctx, acct, outlookSearchSlug, args)
	if err != nil {
		return nil, err
	}
	max := s.MaxResults
	if max <= 0 {
		max = 10
	}
	var out []mail.Message
	for _, obj := range objList(data, "messages", "value") {
		msg := outlookMessage(obj)
		if !s.After.IsZero() && !msg.SentAt.IsZero() && msg.SentAt.Before(s.After) {
			continue
		}
		if !s.Before.IsZero() && !msg.SentAt.IsZero() && msg.SentAt.After(s.Before) {
			continue
		}
		out = append(out, msg)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].SentAt.After(out[j].SentAt) })
	if len(out) > max {
		out = out[:max]
	}
	return out, nil
}

// FetchAttachment returns one attachment's bytes. Graph returns fileAttachment
// content as base64 in contentBytes; a reference attachment (a link, no bytes)
// is reported as unsupported rather than followed.
func (o *outlookMailer) FetchAttachment(ctx context.Context, acct mail.Account, messageID, attachmentID string) (mail.AttachmentContent, error) {
	if messageID == "" || attachmentID == "" {
		return mail.AttachmentContent{}, fmt.Errorf("mailbox: fetch_attachment requires message and attachment ids")
	}
	data, err := o.execute(ctx, acct, outlookAttachmentSlug, map[string]any{
		"message_id":    messageID,
		"attachment_id": attachmentID,
	})
	if err != nil {
		return mail.AttachmentContent{}, err
	}
	raw := str(data, "content_bytes", "contentBytes", "data")
	if raw == "" {
		return mail.AttachmentContent{}, mail.ErrUnsupported
	}
	decoded, err := decodeBase64(raw)
	if err != nil {
		return mail.AttachmentContent{}, fmt.Errorf("mailbox: decode attachment: %w", err)
	}
	return mail.AttachmentContent{
		Filename:  str(data, "name", "filename", "file_name"),
		MediaType: str(data, "content_type", "contentType", "mime_type"),
		SizeBytes: int64(len(decoded)),
		Body:      io.NopCloser(bytes.NewReader(decoded)),
	}, nil
}

// outlookReceipt reads a message's identity: Graph message id plus the
// conversation id that is this capability's thread identity.
func outlookReceipt(data map[string]any) mail.Receipt {
	return mail.Receipt{
		MessageID: str(data, "id", "message_id", "messageId"),
		ThreadID:  str(data, "conversationId", "conversation_id", "thread_id"),
	}
}

// outlookMessage normalizes one message object.
func outlookMessage(obj map[string]any) mail.Message {
	return mail.Message{
		MessageID: str(obj, "id", "message_id", "messageId"),
		ThreadID:  str(obj, "conversationId", "conversation_id", "thread_id"),
		From:      str(obj, "sender", "from"),
		To:        strList(obj, "to_recipients", "toRecipients", "to"),
		Subject:   str(obj, "subject"),
		BodyText:  str(obj, "body_preview", "bodyPreview", "body", "message_text"),
		SentAt:    timestamp(obj, "sent_date_time", "sentDateTime", "receivedDateTime", "message_timestamp"),
		// Graph exposes the RFC Message-ID as internetMessageId; In-Reply-To and
		// References ride in the message headers when the response includes them.
		RFCMessageID: messageID(obj, "internet_message_id", "internetMessageId", "rfc822_message_id"),
		InReplyTo:    messageID(obj, "in_reply_to", "inReplyTo"),
		References:   messageIDList(obj, "references"),
		Attachments:  attachments(obj, "attachments", "attachment_list", "attachmentList"),
	}
}
