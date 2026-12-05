package notify

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestRenderApprovalEscapesAndOmitsArguments(t *testing.T) {
	d := NewDispatcher(DispatcherConfig{AppBaseURL: "https://app.example.com"})
	delivery := storage.NotificationDelivery{
		Kind: storage.NotificationApproval, ApprovalStatus: "pending", OrgName: `Acme <b>"Ops"</b>`,
		EventData: []byte(`{"approval":{
			"id":"apr_123",
			"question":"Send <script>alert(1)</script> to the customer?",
			"expires_at":"2026-09-24T15:04:00Z",
			"action":{
				"capability":"email.send",
				"consequence":"Sends one email to the customer & copies finance.",
				"arguments":{"to":"private.person@example.com","body":"account 12345678"}
			}
		}}`),
	}
	m, skip, err := d.render(context.Background(), delivery, "")
	if err != nil || skip != "" {
		t.Fatalf("render: skip=%q err=%v", skip, err)
	}

	for _, leaked := range []string{"private.person@example.com", "12345678"} {
		if strings.Contains(m.HTML, leaked) || strings.Contains(m.Text, leaked) || strings.Contains(m.Subject, leaked) {
			t.Errorf("email includes action argument %q", leaked)
		}
	}
	for _, raw := range []string{"<script>", `<b>"Ops"</b>`} {
		if strings.Contains(m.HTML, raw) {
			t.Errorf("HTML contains unescaped %q", raw)
		}
	}
	for _, want := range []string{
		"&lt;script&gt;alert(1)&lt;/script&gt;",
		"&amp; copies finance.",
		"A task in Acme &lt;b&gt;&#34;Ops&#34;&lt;/b&gt; is waiting for you.",
		`href="https://app.example.com/needs-you"`,
		`href="https://app.example.com/settings/notifications"`,
		"Thu, 24 Sep 2026 15:04 UTC",
		"Send email",
		"Shadway, Inc.",
	} {
		if !strings.Contains(m.HTML, want) {
			t.Errorf("HTML missing %q", want)
		}
	}
	for _, want := range []string{
		"A task in Acme <b>\"Ops\"</b> is waiting for you.",
		"Review: https://app.example.com/needs-you",
		"Change this in Settings → Notifications (https://app.example.com/settings/notifications).",
	} {
		if !strings.Contains(m.Text, want) {
			t.Errorf("text missing %q", want)
		}
	}
	if want := "Approval needed: Send <script>alert(1)</script> to the customer?"; m.Subject != want {
		t.Errorf("subject = %q, want %q", m.Subject, want)
	}
}

func TestRenderSubjectIsOneTruncatedLine(t *testing.T) {
	question := "Approve\nthe " + strings.Repeat("very ", 40) + "long request?"
	m := RenderApproval("https://app.example.com", ApprovalContent{Workspace: "Acme", ApprovalID: "apr_1", Question: question})
	if strings.ContainsAny(m.Subject, "\r\n") {
		t.Fatalf("subject has a line break: %q", m.Subject)
	}
	title := strings.TrimPrefix(m.Subject, "Approval needed: ")
	if n := len([]rune(title)); n != 80 || !strings.HasSuffix(title, "…") {
		t.Fatalf("subject title = %q (%d runes), want 80 ending in an ellipsis", title, n)
	}
}

func TestRenderTask(t *testing.T) {
	cases := []struct {
		name        string
		failed      bool
		wantSubject string
		wantLead    string
		wantReason  string
	}{
		{name: "finished", wantSubject: "Task finished: Reconcile the Q3 invoices", wantLead: "A task in Acme finished.", wantReason: "finished-task emails are on for Acme"},
		{name: "failed", failed: true, wantSubject: "Task failed: Reconcile the Q3 invoices", wantLead: "A task in Acme failed.", wantReason: "failed-task emails are on for Acme"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := RenderTask("https://app.example.com", TaskContent{
				Workspace: "Acme", MandateID: "mnd_1", Objective: "Reconcile the Q3 invoices", Summary: "Matched 41 of 42 & flagged one.",
			}, tc.failed)
			if m.Subject != tc.wantSubject {
				t.Errorf("subject = %q, want %q", m.Subject, tc.wantSubject)
			}
			for _, want := range []string{tc.wantLead, tc.wantReason, `href="https://app.example.com/mandates/mnd_1"`, "Matched 41 of 42 &amp; flagged one."} {
				if !strings.Contains(m.HTML, want) {
					t.Errorf("HTML missing %q", want)
				}
			}
		})
	}
}

func TestRenderApprovalWithoutIDLinksToList(t *testing.T) {
	expires := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	m := RenderApproval("https://app.example.com", ApprovalContent{Workspace: "Acme", Question: "Test?", ExpiresAt: &expires})
	if !strings.Contains(m.Text, "Review: https://app.example.com/needs-you\n") {
		t.Fatalf("text = %q, want a link to the Needs you list", m.Text)
	}
}

// TestRenderApprovalSaysWhyInWords proves a person never reads a capability id
// or a runtime pause code in an approval email.
func TestRenderApprovalSaysWhyInWords(t *testing.T) {
	m := RenderApproval("https://app.example.com", ApprovalContent{
		Workspace: "Acme", Question: "Approval needed to phone.call for your Test call task.",
		Capability: "phone.call", Consequence: "requirements:message_judge_failed",
	})
	for _, raw := range []string{"phone.call", "requirements:"} {
		if strings.Contains(m.HTML, raw) || strings.Contains(m.Text, raw) || strings.Contains(m.Subject, raw) {
			t.Errorf("email shows %q", raw)
		}
	}
	for _, want := range []string{"Approval needed to make phone calls", "Shadway couldn&#39;t check the message.", "Make phone calls"} {
		if !strings.Contains(m.HTML, want) {
			t.Errorf("HTML missing %q", want)
		}
	}
}
