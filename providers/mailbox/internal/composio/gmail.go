package composio

// gmailMailer maps the mail.Mailer seam onto the Gmail toolkit's tool slugs.
// Toolkit quirks absorbed here, invisible above the seam:
//   - the send tool takes ONE primary recipient plus extra_recipients;
//   - replies are thread-addressed and MUST NOT carry a subject (a subject
//     would fork a new conversation);
//   - sent-mail search is a Gmail query-syntax string with epoch-second
//     after:/before: bounds.

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/mail"
)

// Gmail tool slugs (pinned schema revision: see versions.go).
const (
	gmailSendSlug          = "GMAIL_SEND_EMAIL"
	gmailReplySlug         = "GMAIL_REPLY_TO_THREAD"
	gmailFetchThreadSlug   = "GMAIL_FETCH_MESSAGE_BY_THREAD_ID"
	gmailSearchSlug        = "GMAIL_FETCH_EMAILS"
	gmailFetchMsgSlug      = "GMAIL_FETCH_MESSAGE_BY_MESSAGE_ID"
	gmailGetAttachmentSlug = "GMAIL_GET_ATTACHMENT"
)

type gmailMailer struct {
	client *Client
}

func (g *gmailMailer) execute(ctx context.Context, acct mail.Account, slug string, args map[string]any) (map[string]any, error) {
	resp, err := g.client.ExecuteTool(ctx, slug, ExecuteRequest{
		UserID:             acct.UserID,
		ConnectedAccountID: acct.ConnectionID,
		Version:            g.client.Version(ToolkitGmail),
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

func (g *gmailMailer) Send(ctx context.Context, acct mail.Account, m mail.Outgoing) (mail.Receipt, error) {
	if len(m.To) == 0 {
		return mail.Receipt{}, fmt.Errorf("mailbox: send requires a recipient")
	}
	args := map[string]any{
		"recipient_email": m.To[0],
		"subject":         m.Subject,
		"body":            m.BodyText,
		"is_html":         m.HTML,
	}
	if len(m.To) > 1 {
		args["extra_recipients"] = m.To[1:]
	}
	if len(m.CC) > 0 {
		args["cc"] = m.CC
	}
	if len(m.BCC) > 0 {
		args["bcc"] = m.BCC
	}
	if err := g.client.attach(ctx, ToolkitGmail, gmailSendSlug, m.Files, args); err != nil {
		return mail.Receipt{}, err
	}
	data, err := g.execute(ctx, acct, gmailSendSlug, args)
	if err != nil {
		return mail.Receipt{}, err
	}
	return gmailReceipt(data), nil
}

func (g *gmailMailer) Reply(ctx context.Context, acct mail.Account, t mail.ThreadRef, m mail.Outgoing) (mail.Receipt, error) {
	if t.ThreadID == "" {
		return mail.Receipt{}, fmt.Errorf("mailbox: reply requires a thread id")
	}
	// No subject on purpose: the toolkit reuses the thread's subject, and
	// passing one would fork a new conversation.
	args := map[string]any{
		"thread_id":    t.ThreadID,
		"message_body": m.BodyText,
		"is_html":      m.HTML,
	}
	if len(m.To) > 0 {
		args["recipient_email"] = m.To[0]
		if len(m.To) > 1 {
			args["extra_recipients"] = m.To[1:]
		}
	}
	if len(m.CC) > 0 {
		args["cc"] = m.CC
	}
	if len(m.BCC) > 0 {
		args["bcc"] = m.BCC
	}
	if err := g.client.attach(ctx, ToolkitGmail, gmailReplySlug, m.Files, args); err != nil {
		return mail.Receipt{}, err
	}
	data, err := g.execute(ctx, acct, gmailReplySlug, args)
	if err != nil {
		return mail.Receipt{}, err
	}
	receipt := gmailReceipt(data)
	if receipt.ThreadID == "" {
		receipt.ThreadID = t.ThreadID
	}
	return receipt, nil
}

func (g *gmailMailer) ReadThread(ctx context.Context, acct mail.Account, t mail.ThreadRef) (mail.Thread, error) {
	if t.ThreadID == "" {
		return mail.Thread{}, fmt.Errorf("mailbox: read_thread requires a thread id")
	}
	data, err := g.execute(ctx, acct, gmailFetchThreadSlug, map[string]any{
		"thread_id": t.ThreadID,
		"format":    "full",
	})
	if err != nil {
		return mail.Thread{}, err
	}
	thread := mail.Thread{ThreadID: t.ThreadID}
	for _, obj := range objList(data, "messages") {
		thread.Messages = append(thread.Messages, gmailMessage(obj))
	}
	// Toolkit order is not guaranteed; the capability contract is oldest first.
	sort.SliceStable(thread.Messages, func(i, j int) bool {
		return thread.Messages[i].SentAt.Before(thread.Messages[j].SentAt)
	})
	return thread, nil
}

func (g *gmailMailer) FindSent(ctx context.Context, acct mail.Account, p mail.Probe) (*mail.Receipt, error) {
	// Subject is conditional: replies carry none (they inherit the thread's),
	// so their probe is recipient + window only.
	query := fmt.Sprintf("in:sent to:%s", p.To)
	if p.Subject != "" {
		query += fmt.Sprintf(" subject:%q", p.Subject)
	}
	query += fmt.Sprintf(" after:%s before:%s",
		strconv.FormatInt(p.After.Unix(), 10),
		strconv.FormatInt(p.Before.Unix(), 10))
	data, err := g.execute(ctx, acct, gmailSearchSlug, map[string]any{
		"query":       query,
		"max_results": float64(5),
	})
	if err != nil {
		return nil, err
	}
	for _, obj := range objList(data, "messages") {
		r := gmailReceipt(obj)
		if r.MessageID != "" {
			return &r, nil
		}
	}
	return nil, nil
}

// FetchSent reads the message by id. When the response carries labels, the
// message must have Gmail's SENT system label, which every message this
// account sends carries (replies included). The metadata format skips the
// body: only identity and labels are needed.
func (g *gmailMailer) FetchSent(ctx context.Context, acct mail.Account, messageID string) (*mail.Receipt, error) {
	if messageID == "" {
		return nil, fmt.Errorf("mailbox: fetch sent requires a message id")
	}
	data, err := g.execute(ctx, acct, gmailFetchMsgSlug, map[string]any{
		"message_id": messageID,
		"format":     "metadata",
	})
	if err != nil {
		return nil, err
	}
	// A response without labels still proves the message exists in this
	// account under the id the send returned, which is the read-back. Only
	// labels that are present and lack SENT disprove it as sent mail.
	labelKeys := []string{"labelIds", "label_ids", "labels"}
	if hasAnyKey(data, labelKeys...) && !slices.Contains(strList(data, labelKeys...), "SENT") {
		return nil, nil
	}
	r := gmailReceipt(data)
	return &r, nil
}

func (g *gmailMailer) FetchMessage(ctx context.Context, acct mail.Account, messageID string) (mail.Message, error) {
	data, err := g.execute(ctx, acct, gmailFetchMsgSlug, map[string]any{
		"message_id": messageID,
		"format":     "full",
	})
	if err != nil {
		return mail.Message{}, err
	}
	return gmailMessage(data), nil
}

// SearchMessages runs a Gmail query. The capability's structured search
// (free text, window, labels) is compiled to Gmail's query syntax here, so
// the query grammar never leaks above the seam.
func (g *gmailMailer) SearchMessages(ctx context.Context, acct mail.Account, s mail.Search) ([]mail.Message, error) {
	query := strings.TrimSpace(s.Query)
	for _, label := range s.Labels {
		if label != "" {
			query += " label:" + label
		}
	}
	if !s.After.IsZero() {
		query += " after:" + strconv.FormatInt(s.After.Unix(), 10)
	}
	if !s.Before.IsZero() {
		query += " before:" + strconv.FormatInt(s.Before.Unix(), 10)
	}
	max := s.MaxResults
	if max <= 0 {
		max = 10
	}
	data, err := g.execute(ctx, acct, gmailSearchSlug, map[string]any{
		"query":       strings.TrimSpace(query),
		"max_results": float64(max),
	})
	if err != nil {
		return nil, err
	}
	var out []mail.Message
	for _, obj := range objList(data, "messages") {
		out = append(out, gmailMessage(obj))
	}
	// Newest first: the capability contract, independent of toolkit order.
	sort.SliceStable(out, func(i, j int) bool { return out[i].SentAt.After(out[j].SentAt) })
	if len(out) > max {
		out = out[:max]
	}
	return out, nil
}

// FetchAttachment returns one attachment's bytes. The Gmail tool returns the
// content base64-encoded inline; a response that carries only a download URL
// (no inline bytes) is treated as unsupported rather than followed, so this
// package never makes an unbounded second fetch.
func (g *gmailMailer) FetchAttachment(ctx context.Context, acct mail.Account, messageID, attachmentID string) (mail.AttachmentContent, error) {
	if messageID == "" || attachmentID == "" {
		return mail.AttachmentContent{}, fmt.Errorf("mailbox: fetch_attachment requires message and attachment ids")
	}
	data, err := g.execute(ctx, acct, gmailGetAttachmentSlug, map[string]any{
		"message_id":    messageID,
		"attachment_id": attachmentID,
	})
	if err != nil {
		return mail.AttachmentContent{}, err
	}
	raw := str(data, "data", "attachment_data", "attachmentData")
	if raw == "" {
		return mail.AttachmentContent{}, mail.ErrUnsupported
	}
	// Gmail encodes attachment bodies base64url; accept standard padding too.
	decoded, err := decodeBase64(raw)
	if err != nil {
		return mail.AttachmentContent{}, fmt.Errorf("mailbox: decode attachment: %w", err)
	}
	return mail.AttachmentContent{
		Filename:  str(data, "filename", "file_name", "fileName"),
		MediaType: str(data, "mime_type", "mimeType", "content_type"),
		SizeBytes: int64(len(decoded)),
		Body:      io.NopCloser(bytes.NewReader(decoded)),
	}, nil
}

// decodeBase64 accepts base64url and standard encodings, padded or not.
func decodeBase64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	encodings := []*base64.Encoding{
		base64.URLEncoding, base64.RawURLEncoding, base64.StdEncoding, base64.RawStdEncoding,
	}
	var lastErr error
	for _, enc := range encodings {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		} else {
			lastErr = err
		}
	}
	return nil, lastErr
}

// gmailReceipt reads a sent/listed message's identity.
func gmailReceipt(data map[string]any) mail.Receipt {
	return mail.Receipt{
		MessageID: str(data, "id", "message_id", "messageId"),
		ThreadID:  str(data, "threadId", "thread_id"),
	}
}

// gmailMessage normalizes one message object.
func gmailMessage(obj map[string]any) mail.Message {
	return mail.Message{
		MessageID: str(obj, "id", "message_id", "messageId"),
		ThreadID:  str(obj, "threadId", "thread_id"),
		From:      str(obj, "sender", "from"),
		To:        strList(obj, "to"),
		Subject:   str(obj, "subject"),
		BodyText:  str(obj, "message_text", "messageText", "body", "snippet"),
		SentAt:    timestamp(obj, "message_timestamp", "messageTimestamp", "internalDate"),
		// RFC 5322 headers — the vendor surfaces them under drifting spellings;
		// absent leaves the bridge to fall back on ThreadID.
		RFCMessageID: messageID(obj, "rfc822_message_id", "message_id_header", "messageIdHeader", "internetMessageId"),
		InReplyTo:    messageID(obj, "in_reply_to", "inReplyTo"),
		References:   messageIDList(obj, "references"),
		Attachments:  attachments(obj, "attachments", "attachment_list", "attachmentList"),
	}
}

// attachments reads the attachment list under any of keys. Gmail spells the
// per-item id and size under drifting keys; a missing size stays zero.
func attachments(obj map[string]any, keys ...string) []mail.Attachment {
	var out []mail.Attachment
	for _, item := range objList(obj, keys...) {
		id := str(item, "attachment_id", "attachmentId", "id")
		if id == "" {
			continue
		}
		out = append(out, mail.Attachment{
			AttachmentID: id,
			Filename:     str(item, "filename", "file_name", "fileName"),
			MediaType:    str(item, "mime_type", "mimeType", "content_type"),
			SizeBytes:    intValue(item, "size", "size_bytes", "sizeBytes"),
		})
	}
	return out
}
