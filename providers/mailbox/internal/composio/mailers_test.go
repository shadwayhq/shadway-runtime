package composio_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/composio"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/composiotest"
	"github.com/shadwayhq/shadway-runtime/providers/mailbox/internal/mail"
)

func mailerFixture(t *testing.T) (*composiotest.Server, map[string]mail.Mailer) {
	t.Helper()
	srv := composiotest.NewServer()
	t.Cleanup(srv.Close)
	c, err := composio.NewClient(composio.Config{APIKey: "k", BaseURL: srv.URL()})
	if err != nil {
		t.Fatal(err)
	}
	return srv, composio.Mailers(c)
}

var (
	gmailAcct   = mail.Account{Toolkit: composio.ToolkitGmail, UserID: "u1", ConnectionID: "ca_g"}
	outlookAcct = mail.Account{Toolkit: composio.ToolkitOutlook, UserID: "u1", ConnectionID: "ca_o"}
)

// TestSendArgumentMapping pins each toolkit's wire divergence: Gmail takes a
// scalar primary recipient plus extras, Outlook takes arrays.
func TestSendArgumentMapping(t *testing.T) {
	t.Parallel()
	srv, mailers := mailerFixture(t)
	out := mail.Outgoing{
		To:       []string{"a@x.com", "b@x.com"},
		CC:       []string{"c@x.com"},
		Subject:  "quote",
		BodyText: "hello",
		HTML:     true,
	}

	srv.Respond("GMAIL_SEND_EMAIL", map[string]any{"id": "m1", "threadId": "t1"})
	if _, err := mailers[composio.ToolkitGmail].Send(context.Background(), gmailAcct, out); err != nil {
		t.Fatal(err)
	}
	gmailArgs := srv.ExecuteCalls("GMAIL_SEND_EMAIL")[0].Request.Arguments
	if gmailArgs["recipient_email"] != "a@x.com" {
		t.Errorf("gmail recipient_email = %v", gmailArgs["recipient_email"])
	}
	if !reflect.DeepEqual(gmailArgs["extra_recipients"], []any{"b@x.com"}) {
		t.Errorf("gmail extra_recipients = %v", gmailArgs["extra_recipients"])
	}
	if gmailArgs["is_html"] != true || gmailArgs["subject"] != "quote" || gmailArgs["body"] != "hello" {
		t.Errorf("gmail args = %v", gmailArgs)
	}

	srv.Respond("OUTLOOK_SEND_EMAIL", map[string]any{"id": "m2", "conversationId": "t2"})
	if _, err := mailers[composio.ToolkitOutlook].Send(context.Background(), outlookAcct, out); err != nil {
		t.Fatal(err)
	}
	outlookArgs := srv.ExecuteCalls("OUTLOOK_SEND_EMAIL")[0].Request.Arguments
	if !reflect.DeepEqual(outlookArgs["to_recipients"], []any{"a@x.com", "b@x.com"}) {
		t.Errorf("outlook to_recipients = %v", outlookArgs["to_recipients"])
	}
	if !reflect.DeepEqual(outlookArgs["cc_recipients"], []any{"c@x.com"}) {
		t.Errorf("outlook cc_recipients = %v", outlookArgs["cc_recipients"])
	}
	if _, hasScalar := outlookArgs["recipient_email"]; hasScalar {
		t.Error("outlook must not receive gmail's scalar recipient key")
	}
}

// TestSendReceiptNormalization: equivalent toolkit responses normalize to the
// SAME Receipt — the seam's whole point.
func TestSendReceiptNormalization(t *testing.T) {
	t.Parallel()
	srv, mailers := mailerFixture(t)
	out := mail.Outgoing{To: []string{"a@x.com"}, Subject: "s", BodyText: "b"}

	srv.Respond("GMAIL_SEND_EMAIL", map[string]any{"id": "m9", "threadId": "t9"})
	gmailReceipt, err := mailers[composio.ToolkitGmail].Send(context.Background(), gmailAcct, out)
	if err != nil {
		t.Fatal(err)
	}
	srv.Respond("OUTLOOK_SEND_EMAIL", map[string]any{"id": "m9", "conversationId": "t9"})
	outlookReceipt, err := mailers[composio.ToolkitOutlook].Send(context.Background(), outlookAcct, out)
	if err != nil {
		t.Fatal(err)
	}
	want := mail.Receipt{MessageID: "m9", ThreadID: "t9"}
	if gmailReceipt != want || outlookReceipt != want {
		t.Fatalf("receipts diverge: gmail %+v, outlook %+v, want %+v", gmailReceipt, outlookReceipt, want)
	}
}

// TestReplyAddressing pins the reply divergence: Gmail is thread-addressed
// (and must NOT carry a subject — it would fork the conversation), Outlook is
// message-addressed via ThreadRef.LastMessageID.
func TestReplyAddressing(t *testing.T) {
	t.Parallel()
	srv, mailers := mailerFixture(t)
	ref := mail.ThreadRef{ThreadID: "t1", LastMessageID: "m_last"}
	out := mail.Outgoing{To: []string{"a@x.com"}, Subject: "IGNORED", BodyText: "re: hello"}

	srv.Respond("GMAIL_REPLY_TO_THREAD", map[string]any{"id": "m2"})
	gmailReceipt, err := mailers[composio.ToolkitGmail].Reply(context.Background(), gmailAcct, ref, out)
	if err != nil {
		t.Fatal(err)
	}
	gmailArgs := srv.ExecuteCalls("GMAIL_REPLY_TO_THREAD")[0].Request.Arguments
	if gmailArgs["thread_id"] != "t1" || gmailArgs["message_body"] != "re: hello" {
		t.Errorf("gmail reply args = %v", gmailArgs)
	}
	if _, hasSubject := gmailArgs["subject"]; hasSubject {
		t.Error("gmail reply must not carry a subject — it would fork the conversation")
	}
	if gmailReceipt.ThreadID != "t1" {
		t.Errorf("gmail reply receipt thread = %q, want backfilled t1", gmailReceipt.ThreadID)
	}

	srv.Respond("OUTLOOK_REPLY_EMAIL", map[string]any{"id": "m3"})
	outlookReceipt, err := mailers[composio.ToolkitOutlook].Reply(context.Background(), outlookAcct, ref, out)
	if err != nil {
		t.Fatal(err)
	}
	outlookArgs := srv.ExecuteCalls("OUTLOOK_REPLY_EMAIL")[0].Request.Arguments
	if outlookArgs["message_id"] != "m_last" || outlookArgs["comment"] != "re: hello" {
		t.Errorf("outlook reply args = %v", outlookArgs)
	}
	if outlookReceipt.ThreadID != "t1" {
		t.Errorf("outlook reply receipt thread = %q, want backfilled t1", outlookReceipt.ThreadID)
	}

	// Outlook without the message anchor cannot reply; definitive error.
	if _, err := mailers[composio.ToolkitOutlook].Reply(context.Background(), outlookAcct,
		mail.ThreadRef{ThreadID: "t1"}, out); err == nil {
		t.Fatal("outlook reply without LastMessageID must fail")
	}
}

// TestReadThreadNormalization: both toolkits produce the same Thread shape,
// oldest first regardless of the toolkit's response order.
func TestReadThreadNormalization(t *testing.T) {
	t.Parallel()
	srv, mailers := mailerFixture(t)

	srv.Respond("GMAIL_FETCH_MESSAGE_BY_THREAD_ID", map[string]any{
		"messages": []any{
			map[string]any{"id": "m2", "sender": "b@x.com", "to": "me@x.com", "subject": "s",
				"message_text": "newer", "message_timestamp": "2026-08-12T10:00:00Z"},
			map[string]any{"id": "m1", "sender": "a@x.com", "to": "me@x.com", "subject": "s",
				"message_text": "older", "message_timestamp": "2026-08-12T09:00:00Z"},
		},
	})
	gmailThread, err := mailers[composio.ToolkitGmail].ReadThread(context.Background(), gmailAcct, mail.ThreadRef{ThreadID: "t1"})
	if err != nil {
		t.Fatal(err)
	}

	srv.Respond("OUTLOOK_LIST_MESSAGES", map[string]any{
		"value": []any{
			map[string]any{"id": "m2", "sender": "b@x.com", "to_recipients": []any{"me@x.com"}, "subject": "s",
				"body_preview": "newer", "sent_date_time": "2026-08-12T10:00:00Z"},
			map[string]any{"id": "m1", "sender": "a@x.com", "to_recipients": []any{"me@x.com"}, "subject": "s",
				"body_preview": "older", "sent_date_time": "2026-08-12T09:00:00Z"},
		},
	})
	outlookThread, err := mailers[composio.ToolkitOutlook].ReadThread(context.Background(), outlookAcct, mail.ThreadRef{ThreadID: "t1"})
	if err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(gmailThread, outlookThread) {
		t.Fatalf("threads diverge across toolkits:\ngmail   %+v\noutlook %+v", gmailThread, outlookThread)
	}
	if len(gmailThread.Messages) != 2 || gmailThread.Messages[0].MessageID != "m1" {
		t.Fatalf("messages not normalized oldest-first: %+v", gmailThread.Messages)
	}
}

// TestFindSent pins the reconciliation probes: Gmail expresses the whole
// probe in query syntax; Outlook searches the sent folder and filters
// recipient + window client-side.
func TestFindSent(t *testing.T) {
	t.Parallel()
	srv, mailers := mailerFixture(t)
	after := time.Date(2026, 8, 12, 9, 55, 0, 0, time.UTC)
	probe := mail.Probe{To: "a@x.com", Subject: "quote", After: after, Before: after.Add(10 * time.Minute)}

	srv.Respond("GMAIL_FETCH_EMAILS", map[string]any{
		"messages": []any{map[string]any{"id": "m1", "threadId": "t1"}},
	})
	found, err := mailers[composio.ToolkitGmail].FindSent(context.Background(), gmailAcct, probe)
	if err != nil {
		t.Fatal(err)
	}
	if found == nil || *found != (mail.Receipt{MessageID: "m1", ThreadID: "t1"}) {
		t.Fatalf("gmail probe = %+v", found)
	}
	query, _ := srv.ExecuteCalls("GMAIL_FETCH_EMAILS")[0].Request.Arguments["query"].(string)
	for _, fragment := range []string{"in:sent", "to:a@x.com", `subject:"quote"`} {
		if !strings.Contains(query, fragment) {
			t.Errorf("gmail probe query %q missing %q", query, fragment)
		}
	}

	// Outlook: a hit on subject that fails the recipient filter is not a find.
	srv.Respond("OUTLOOK_SEARCH_MESSAGES", map[string]any{
		"value": []any{map[string]any{
			"id": "mX", "conversationId": "tX", "subject": "quote",
			"to_recipients": []any{"other@x.com"}, "sent_date_time": "2026-08-12T10:00:00Z",
		}},
	})
	found, err = mailers[composio.ToolkitOutlook].FindSent(context.Background(), outlookAcct, probe)
	if err != nil {
		t.Fatal(err)
	}
	if found != nil {
		t.Fatalf("outlook probe matched the wrong recipient: %+v", found)
	}

	srv.Respond("OUTLOOK_SEARCH_MESSAGES", map[string]any{
		"value": []any{map[string]any{
			"id": "m2", "conversationId": "t2", "subject": "quote",
			"to_recipients": []any{"a@x.com"}, "sent_date_time": "2026-08-12T10:00:00Z",
		}},
	})
	found, err = mailers[composio.ToolkitOutlook].FindSent(context.Background(), outlookAcct, probe)
	if err != nil {
		t.Fatal(err)
	}
	if found == nil || found.MessageID != "m2" {
		t.Fatalf("outlook probe = %+v", found)
	}
}

// TestFetchSent pins the by-id sent-mail read: Gmail counts the message as
// sent unless labels come back without SENT; Outlook cannot tell from one
// read and says so.
func TestFetchSent(t *testing.T) {
	t.Parallel()
	srv, mailers := mailerFixture(t)
	gmail := mailers[composio.ToolkitGmail]

	srv.Respond("GMAIL_FETCH_MESSAGE_BY_MESSAGE_ID", map[string]any{
		"messageId": "m1", "threadId": "t1", "labelIds": []any{"SENT", "IMPORTANT"},
	})
	found, err := gmail.FetchSent(context.Background(), gmailAcct, "m1")
	if err != nil {
		t.Fatal(err)
	}
	if found == nil || *found != (mail.Receipt{MessageID: "m1", ThreadID: "t1"}) {
		t.Fatalf("gmail sent read = %+v", found)
	}
	args := srv.ExecuteCalls("GMAIL_FETCH_MESSAGE_BY_MESSAGE_ID")[0].Request.Arguments
	if args["message_id"] != "m1" {
		t.Errorf("gmail sent read args = %v", args)
	}

	srv.Respond("GMAIL_FETCH_MESSAGE_BY_MESSAGE_ID", map[string]any{
		"messageId": "m1", "threadId": "t1", "labelIds": []any{"INBOX", "UNREAD"},
	})
	found, err = gmail.FetchSent(context.Background(), gmailAcct, "m1")
	if err != nil || found != nil {
		t.Fatalf("gmail read of a non-sent message = %+v, %v; want nil, nil", found, err)
	}

	// No label field at all: the message existing under the sent id is the
	// read-back, so it still counts.
	srv.Respond("GMAIL_FETCH_MESSAGE_BY_MESSAGE_ID", map[string]any{
		"messageId": "m1", "threadId": "t1",
	})
	found, err = gmail.FetchSent(context.Background(), gmailAcct, "m1")
	if err != nil {
		t.Fatal(err)
	}
	if found == nil || *found != (mail.Receipt{MessageID: "m1", ThreadID: "t1"}) {
		t.Fatalf("gmail sent read without labels = %+v", found)
	}

	// Labels present but empty are still labels: no SENT, not sent mail.
	srv.Respond("GMAIL_FETCH_MESSAGE_BY_MESSAGE_ID", map[string]any{
		"messageId": "m1", "threadId": "t1", "labelIds": []any{},
	})
	found, err = gmail.FetchSent(context.Background(), gmailAcct, "m1")
	if err != nil || found != nil {
		t.Fatalf("gmail read with empty labels = %+v, %v; want nil, nil", found, err)
	}

	srv.FailNext("GMAIL_FETCH_MESSAGE_BY_MESSAGE_ID", 503)
	if _, err := gmail.FetchSent(context.Background(), gmailAcct, "m1"); err == nil {
		t.Fatal("gmail sent read swallowed a vendor failure")
	}

	if _, err := mailers[composio.ToolkitOutlook].FetchSent(context.Background(), outlookAcct, "m1"); !errors.Is(err, mail.ErrUnsupported) {
		t.Fatalf("outlook sent read err = %v, want ErrUnsupported", err)
	}
}

// TestFetchMessageNormalization: the id-only follow-up read (Outlook's
// ingress path) normalizes identically to Gmail's.
func TestFetchMessageNormalization(t *testing.T) {
	t.Parallel()
	srv, mailers := mailerFixture(t)

	srv.Respond("GMAIL_FETCH_MESSAGE_BY_MESSAGE_ID", map[string]any{
		"id": "m1", "sender": "a@x.com", "to": "me@x.com", "subject": "s",
		"message_text": "hello", "message_timestamp": "2026-08-12T10:00:00Z",
	})
	gmailMsg, err := mailers[composio.ToolkitGmail].FetchMessage(context.Background(), gmailAcct, "m1")
	if err != nil {
		t.Fatal(err)
	}

	srv.Respond("OUTLOOK_GET_MESSAGE", map[string]any{
		"id": "m1", "sender": "a@x.com", "to_recipients": []any{"me@x.com"}, "subject": "s",
		"body_preview": "hello", "sent_date_time": "2026-08-12T10:00:00Z",
	})
	outlookMsg, err := mailers[composio.ToolkitOutlook].FetchMessage(context.Background(), outlookAcct, "m1")
	if err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(gmailMsg, outlookMsg) {
		t.Fatalf("messages diverge across toolkits:\ngmail   %+v\noutlook %+v", gmailMsg, outlookMsg)
	}
}
