package notify

import (
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func TestGroupApprovalsBySameActionAndCounterparty(t *testing.T) {
	t0 := time.Date(2026, 9, 1, 9, 0, 0, 0, time.UTC)
	approvals := []storage.DigestApproval{
		{ID: "apr_1", Capability: "email.send", Audience: []string{"ap@Acme.com"}, RequestedAt: t0.Add(time.Hour)},
		{ID: "apr_2", Capability: "sms.send", Audience: []string{"+15550100"}, RequestedAt: t0},
		{ID: "apr_3", Capability: "email.send", Audience: []string{"billing@acme.com", "x@y.com"}, RequestedAt: t0},
		{ID: "apr_4", Capability: "email.send", Audience: []string{"sales@globex.com"}, RequestedAt: t0},
	}
	groups := GroupApprovals(approvals)
	if len(groups) != 3 {
		t.Fatalf("groups = %+v", groups)
	}
	first := groups[0]
	if first.Capability != "email.send" || first.Counterparty != "acme.com" ||
		strings.Join(first.ApprovalIDs, ",") != "apr_1,apr_3" || !first.Oldest.Equal(t0) {
		t.Fatalf("largest group = %+v", first)
	}
	if groups[1].Counterparty != "+15550100" && groups[2].Counterparty != "+15550100" {
		t.Fatalf("a phone number did not group by itself: %+v", groups)
	}
}

func TestRenderApprovalDigestLinksEachGroup(t *testing.T) {
	msg := RenderApprovalDigest("https://app.example.com", DigestContent{
		Workspace: "Acme", Total: 3,
		Groups: []DigestGroup{
			{Capability: "email.send", Counterparty: "acme.com", ApprovalIDs: []string{"apr_1", "apr_3"}},
			{Capability: "sms.send", ApprovalIDs: []string{"apr_2"}},
		},
	})
	if !strings.Contains(msg.Subject, "3 approvals") {
		t.Fatalf("subject = %q", msg.Subject)
	}
	for _, want := range []string{
		"2 × email.send for acme.com: https://app.example.com/needs-you?approvals=apr_1%2Capr_3",
		"1 × sms.send: https://app.example.com/needs-you?approvals=apr_2",
	} {
		if !strings.Contains(msg.Text, want) {
			t.Errorf("text lacks %q:\n%s", want, msg.Text)
		}
	}
	if !strings.Contains(msg.HTML, `href="https://app.example.com/needs-you?approvals=apr_1%2cApr_3"`) &&
		!strings.Contains(msg.HTML, `href="https://app.example.com/needs-you?approvals=apr_1%2Capr_3"`) {
		t.Errorf("html lacks the group link:\n%s", msg.HTML)
	}
}

// The digest's extra links must not change the emails that have none.
func TestEmailsWithoutLinksRenderAsBefore(t *testing.T) {
	msg := RenderTask("https://app.example.com", TaskContent{Workspace: "Acme", MandateID: "mnd_1", Objective: "Renew", Summary: "Done"}, false)
	if strings.Contains(msg.Text, "Outcome: Done\n\n\n") || !strings.Contains(msg.Text, "Outcome: Done\n\nView task: ") {
		t.Fatalf("text layout changed:\n%q", msg.Text)
	}
}
