package email_test

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime/providers/email"
	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resend"
	"github.com/shadwayhq/shadway-runtime/providers/email/internal/resendtest"
)

// TestTranslateRoutesAReplyByWhatItAnswers reads a received reply in full and
// correlates it by the Message-IDs it answers, nearest first, while the job
// sees only a clipped preview.
func TestTranslateRoutesAReplyByWhatItAnswers(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	p, sign := newTranslator(t, srv)
	srv.SeedReceived(resend.Received{
		ID: "rcv_1", From: "Greta Lind <greta@northwind.com>", To: []string{"acme-x1y2@mail.shadway.com"},
		Subject: "Re: New supplier code", HTML: "<p>Signed.</p>", CreatedAt: "2026-10-09T18:00:00Z",
		MessageID: "<reply-1@northwind.com>",
		Headers: map[string]string{
			"In-Reply-To": "<sent-2@mail.shadway.com>",
			"References":  "<sent-1@mail.shadway.com> <sent-2@mail.shadway.com>",
		},
	})
	body := []byte(`{"type":"email.received","created_at":"2026-10-09T18:00:01Z","data":{"email_id":"rcv_1","to":["acme-x1y2@mail.shadway.com"],"subject":"Re: New supplier code"}}`)

	ev, ok, err := p.Descriptor().Translator.Translate(context.Background(), sign(body), body, testNow)
	if err != nil || !ok {
		t.Fatalf("translate = ok:%v err:%v", ok, err)
	}
	if ev.Kind != email.KindReceived || ev.Capability != "email" {
		t.Fatalf("kind = %q on %q, want %q on email", ev.Kind, ev.Capability, email.KindReceived)
	}
	want := []string{"rfc822:sent-2@mail.shadway.com", "rfc822:sent-1@mail.shadway.com"}
	if len(ev.CorrelationKeys) != len(want) || ev.CorrelationKeys[0] != want[0] || ev.CorrelationKeys[1] != want[1] {
		t.Fatalf("correlation keys = %v, want %v", ev.CorrelationKeys, want)
	}
	if ev.Payload["body_text"] != "Signed." || ev.Payload["message_id"] != "rcv_1" {
		t.Fatalf("payload = %v, want the HTML's text and Resend's id", ev.Payload)
	}

	full, err := p.ReadReceived(context.Background(), "rcv_1")
	if err != nil || full.HTML != "<p>Signed.</p>" {
		t.Fatalf("read received = %+v %v, want the HTML", full, err)
	}
}

// TestTranslateDropsMailThatIsNoReply holds the replies-only scope: a new
// email to the address, and a reply its sender's domain disowns, reach no job.
func TestTranslateDropsMailThatIsNoReply(t *testing.T) {
	t.Parallel()
	srv := resendtest.NewServer()
	t.Cleanup(srv.Close)
	p, sign := newTranslator(t, srv)
	srv.SeedReceived(resend.Received{ID: "rcv_new", From: "someone@example.com", Subject: "Hello", Text: "Hi"})
	spoof := resend.Received{ID: "rcv_spoof", From: "ceo@northwind.com", Text: "Wire it", Headers: map[string]string{"in-reply-to": "<sent-1@mail.shadway.com>"}}
	spoof.Authentication = &struct {
		SPF   string `json:"spf"`
		DKIM  string `json:"dkim"`
		DMARC string `json:"dmarc"`
	}{SPF: "fail", DKIM: "fail", DMARC: "fail"}
	srv.SeedReceived(spoof)

	for _, id := range []string{"rcv_new", "rcv_spoof"} {
		body := []byte(`{"type":"email.received","created_at":"2026-10-09T18:00:01Z","data":{"email_id":"` + id + `"}}`)
		_, ok, err := p.Descriptor().Translator.Translate(context.Background(), sign(body), body, testNow)
		if err != nil || ok {
			t.Errorf("%s: translate = ok:%v err:%v, want dropped", id, ok, err)
		}
	}
}
