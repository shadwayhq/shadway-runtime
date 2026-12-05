package discovery

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
)

func readFixture(t *testing.T, m *mailbox) readResult {
	t.Helper()
	res, err := readMail(context.Background(), m, readOptions{Concurrency: 2})
	if err != nil {
		t.Fatalf("read %s: %v", m.name, err)
	}
	return res
}

func digestBySubject(a analysis, part string) *threadDigest {
	for i := range a.Threads {
		if strings.Contains(a.Threads[i].Subject, part) {
			return &a.Threads[i]
		}
	}
	return nil
}

func TestAnalyzeFindsNothingInNoise(t *testing.T) {
	for _, m := range []*mailbox{newsletterMailbox(), shoppingMailbox()} {
		a := analyze(readFixture(t, m), fixtureNow)
		for _, d := range a.Threads {
			t.Errorf("%s: open thread %q (%s) should have been filtered", m.name, d.Subject, d.Kind)
		}
	}
}

func TestAnalyzeDropsColdOutreachAndHostileMail(t *testing.T) {
	a := analyze(readFixture(t, recruiterMailbox()), fixtureNow)
	for _, part := range []string{"Quick question", "Urgent request", "exclusive deal", "Your order", "Lunch?", "Q4 hiring plan"} {
		if d := digestBySubject(a, part); d != nil {
			t.Errorf("thread %q should not be open work, got kind %q", part, d.Kind)
		}
	}
}

func TestAnalyzeFindsStalledInterviewsAsABatch(t *testing.T) {
	a := analyze(readFixture(t, recruiterMailbox()), fixtureNow)
	for _, name := range []string{"Omar Haddad", "Leo Park", "Priya Shah"} {
		d := digestBySubject(a, name)
		if d == nil || d.Kind != kindWaitingOnThem {
			t.Fatalf("interview with %s should be waiting on them, got %+v", name, d)
		}
	}
	for _, name := range []string{"Elena Ruiz", "Ken Ito", "Sara Moss"} {
		if d := digestBySubject(a, name); d != nil {
			t.Errorf("booked interview with %s should not be open", name)
		}
	}
	if d := digestBySubject(a, "Leo Park"); d.FollowUps != 1 {
		t.Errorf("Leo follow-ups = %d, want 1", d.FollowUps)
	}
	if len(a.Groups) != 1 {
		t.Fatalf("groups = %+v, want the interview batch", a.Groups)
	}
	g := a.Groups[0]
	if g.Total != 6 || g.Waiting != 3 || !strings.Contains(g.Pattern, "final interview availability") {
		t.Errorf("group = %+v, want 3 of 6 waiting on final interview availability", g)
	}
	if d := digestBySubject(a, "Offer letter - Jordan"); d == nil || d.Kind != kindWaitingOnThem {
		t.Errorf("unsigned offer letter should be waiting on them, got %+v", d)
	}
}

func TestAnalyzeOperationsBatch(t *testing.T) {
	a := analyze(readFixture(t, operationsMailbox()), fixtureNow)
	if len(a.Groups) != 1 || a.Groups[0].Waiting != 5 || a.Groups[0].Total != 8 {
		t.Fatalf("groups = %+v, want 5 of 8 certificates waiting", a.Groups)
	}
}

func TestCheckCandidate(t *testing.T) {
	a := analyze(readFixture(t, recruiterMailbox()), fixtureNow)
	leo := digestBySubject(a, "Leo Park")
	omar := digestBySubject(a, "Omar Haddad")
	good := candidate{
		Title: "Book the last 3 candidates for final interviews", Why: "Leo hasn't replied in " + itoa(leo.DaysSinceLast) + " days. 3 of 6 still need a time",
		Threads: []string{leo.Label, omar.Label}, People: []string{"Leo Park", "Omar"}, Length: "About 1 week", Icon: "calendar",
		Prompt: "Book final interviews with Leo Park and Omar Haddad. Find times that work with Maya and Sam and send the invites.",
	}
	if _, ok := checkCandidate(good, a); !ok {
		t.Fatalf("grounded candidate was rejected: %+v", good)
	}
	cases := map[string]func(c *candidate){
		"unknown thread":  func(c *candidate) { c.Threads = []string{"t99"} },
		"invented person": func(c *candidate) { c.People = []string{"Bob Marley"} },
		"invented number": func(c *candidate) { c.Why = "Leo hasn't replied in 47 days" },
		"unsafe work":     func(c *candidate) { c.Prompt += " Then wire the deposit to their bank account." },
		"bad length":      func(c *candidate) { c.Length = "Forever" },
		"short title":     func(c *candidate) { c.Title = "Book" },
	}
	for name, mutate := range cases {
		c := good
		c.Threads = append([]string{}, good.Threads...)
		c.People = append([]string{}, good.People...)
		mutate(&c)
		if _, ok := checkCandidate(c, a); ok {
			t.Errorf("%s: candidate should be rejected", name)
		}
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

type failingMail struct{ *mailbox }

func (failingMail) Address(context.Context) (string, error) { return "", errMailUnavailable }

func TestReadMailReportsRevokedConnection(t *testing.T) {
	_, err := readMail(context.Background(), failingMail{recruiterMailbox()}, readOptions{})
	if !errors.Is(err, errMailUnavailable) {
		t.Fatalf("err = %v, want unavailable", err)
	}
}

func TestReadMailFindsSelfAndSignature(t *testing.T) {
	res := readFixture(t, recruiterMailbox())
	if !res.Self["alex@acme.com"] {
		t.Error("own address missing from self")
	}
	if len(res.Signatures) == 0 || !strings.Contains(res.Signatures[0], "Head of People") {
		t.Errorf("signatures = %q", res.Signatures)
	}
}

func TestSignatureOfDropsQuotedReply(t *testing.T) {
	text := "Thanks, sounds good.\n\nDana Whitfield\nOperations Manager\n\nOn Mon, Oct 5, 2026 at 9:00 AM Tom <tom@x.com> wrote:\n> old message\n> Tom Kessler, CEO"
	got := signatureOf(text)
	if strings.Contains(got, "Tom Kessler") || !strings.Contains(got, "Operations Manager") {
		t.Errorf("signature = %q", got)
	}
}

func TestRenderReadyTopsUpAndPersonalizes(t *testing.T) {
	jobs := renderReady([]string{"book_interviews", "nope", "book_interviews"}, Profile{Website: "acme.com", OpenRoles: 5})
	if len(jobs) != 4 {
		t.Fatalf("got %d jobs, want 4", len(jobs))
	}
	if jobs[0].Why != "acme.com lists 5 open roles. Finds times with candidates and your team" {
		t.Errorf("why = %q", jobs[0].Why)
	}
	for _, j := range jobs {
		if j.Kind != KindReady || j.Prompt == "" || !validLength(j.Length) {
			t.Errorf("bad ready job %+v", j)
		}
	}
}

func TestHintDomain(t *testing.T) {
	cases := map[string]string{
		"acme.com": "acme.com", "https://www.acme.com/about": "acme.com", "jo@acme.co.uk": "acme.co.uk",
		"Acme Inc": "", "gmail.com": "", "": "", "acme": "",
	}
	for in, want := range cases {
		if got := hintDomain(in); got != want {
			t.Errorf("hintDomain(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsAutomated(t *testing.T) {
	self := map[string]bool{"me@acme.com": true}
	for _, m := range []Message{
		{From: Address{Email: "noreply@x.com"}},
		{From: Address{Email: "dana@example.org"}, ListUnsubscribe: true},
		{From: Address{Email: "dana@example.org"}, Labels: []string{"CATEGORY_PROMOTIONS"}},
		{From: Address{Email: "deals@newegg.com"}},
		{From: Address{Email: "dana@example.org"}, AutoSubmitted: "auto-replied"},
	} {
		if !isAutomated(m, self) {
			t.Errorf("%+v should be automated", m)
		}
	}
	if isAutomated(Message{From: Address{Email: "dana@example.org"}}, self) {
		t.Error("a person writing should not be automated")
	}
}
