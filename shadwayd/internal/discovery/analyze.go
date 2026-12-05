package discovery

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Thread kinds the rules can find. Both are work that is stalled on a
// person, which is the only kind of mail a suggestion may come from.
const (
	kindWaitingOnThem = "waiting_on_them"
	kindWaitingOnYou  = "waiting_on_you"
)

// maxDigests is how many threads reach the model. The rules rank every
// thread; the model only ever sees the strongest few dozen.
const maxDigests = 40

// analysis is what the rules concluded from the mail: the open threads worth
// a model's attention, batches of similar requests, and the people the person
// works with most.
type analysis struct {
	Threads      []threadDigest `json:"threads"`
	Groups       []groupDigest  `json:"groups,omitempty"`
	People       []personDigest `json:"people"`
	HumanThreads int            `json:"-"`
	byLabel      map[string]*threadDigest
}

type threadDigest struct {
	Label         string          `json:"id"`
	Kind          string          `json:"kind"`
	Subject       string          `json:"subject"`
	People        []personRef     `json:"people"`
	YouSent       int             `json:"you_sent"`
	TheySent      int             `json:"they_sent"`
	LastFrom      string          `json:"last_from"`
	DaysSinceLast int             `json:"days_since_last"`
	FollowUps     int             `json:"follow_ups"`
	Group         string          `json:"group,omitempty"`
	Messages      []snippetDigest `json:"messages"`

	threadID string
	score    float64
}

type personRef struct {
	Name     string `json:"name"`
	Relation string `json:"relation"`
}

type snippetDigest struct {
	From    string `json:"from"`
	DaysAgo int    `json:"days_ago"`
	Text    string `json:"text"`
}

type groupDigest struct {
	ID      string   `json:"id"`
	Pattern string   `json:"pattern"`
	Threads []string `json:"threads"`
	Waiting int      `json:"waiting"`
	Total   int      `json:"total"`
}

type personDigest struct {
	Name      string `json:"name"`
	Relation  string `json:"relation"`
	Exchanged int    `json:"emails_exchanged"`
}

// isAutomated reports whether a message was sent by a system rather than
// typed by a person. Any one signal is enough: these are the headers and
// senders mailing tools always set, and a person almost never does.
func isAutomated(m Message, self map[string]bool) bool {
	if self[m.From.Email] {
		return false
	}
	if m.ListUnsubscribe || m.ListID {
		return true
	}
	switch m.Precedence {
	case "bulk", "list", "junk":
		return true
	}
	if m.AutoSubmitted != "" && m.AutoSubmitted != "no" {
		return true
	}
	for _, l := range m.Labels {
		switch l {
		case "CATEGORY_PROMOTIONS", "CATEGORY_SOCIAL", "CATEGORY_UPDATES", "CATEGORY_FORUMS", "SPAM", "TRASH", "CHAT":
			return true
		}
	}
	return isAutomatedAddress(m.From.Email)
}

type thread struct {
	id       string
	messages []Message
}

// relationship counts mail each way with one address over the read window.
// A request from someone the person has never written to is not theirs to
// act on yet: it is how cold outreach and anything hostile arrives.
type relationship struct {
	name     string
	sentTo   int
	received int
}

func analyze(r readResult, now time.Time) analysis {
	selfDomain := ""
	if d := domainOf(r.Address); !IsPersonalDomain(d) {
		selfDomain = d
	}

	threads := map[string]*thread{}
	rel := map[string]*relationship{}
	relOf := func(a Address) *relationship {
		x := rel[a.Email]
		if x == nil {
			x = &relationship{}
			rel[a.Email] = x
		}
		if x.name == "" && a.Name != "" {
			x.name = a.Name
		}
		return x
	}
	for _, m := range r.Messages {
		if m.ThreadID == "" || isAutomated(m, r.Self) {
			continue
		}
		t := threads[m.ThreadID]
		if t == nil {
			t = &thread{id: m.ThreadID}
			threads[m.ThreadID] = t
		}
		t.messages = append(t.messages, m)
		if r.Self[m.From.Email] {
			for _, a := range append(append([]Address{}, m.To...), m.Cc...) {
				if !r.Self[a.Email] && !isAutomatedAddress(a.Email) {
					relOf(a).sentTo++
				}
			}
		} else {
			relOf(m.From).received++
		}
	}

	nameOf := func(a Address) string {
		if x := rel[a.Email]; x != nil && x.name != "" {
			return cleanName(x.name)
		}
		if a.Name != "" {
			return cleanName(a.Name)
		}
		return nameFromAddress(a.Email)
	}
	relationOf := func(email string) string {
		d := domainOf(email)
		if selfDomain != "" && d == selfDomain {
			return "colleague"
		}
		if IsPersonalDomain(d) {
			return "personal address"
		}
		return d
	}

	var digests []*threadDigest
	humanThreads := 0
	for _, t := range threads {
		sort.Slice(t.messages, func(i, j int) bool { return t.messages[i].Date.Before(t.messages[j].Date) })
		d := digestThread(t, r.Self, rel, nameOf, relationOf, now)
		if d == nil {
			continue
		}
		humanThreads++
		if d.Kind != "" {
			digests = append(digests, d)
		}
	}

	groups := groupThreads(digests, threads, r.Self)
	for _, d := range digests {
		d.score = scoreThread(d)
		if d.Group != "" {
			d.score += 0.6
		}
	}
	sort.SliceStable(digests, func(i, j int) bool {
		if digests[i].score != digests[j].score {
			return digests[i].score > digests[j].score
		}
		return digests[i].threadID < digests[j].threadID
	})
	if len(digests) > maxDigests {
		digests = digests[:maxDigests]
	}

	a := analysis{HumanThreads: humanThreads, byLabel: map[string]*threadDigest{}}
	labels := map[string]string{}
	for i, d := range digests {
		d.Label = fmt.Sprintf("t%d", i+1)
		labels[d.threadID] = d.Label
		a.byLabel[d.Label] = d
		a.Threads = append(a.Threads, *d)
	}
	// Groups keep only the threads that made the cut, under their labels,
	// and only while they still describe a batch.
	for _, g := range groups {
		var kept []string
		for _, tid := range g.Threads {
			if l, ok := labels[tid]; ok {
				kept = append(kept, l)
			}
		}
		if len(kept) >= 2 {
			g.Threads = kept
			a.Groups = append(a.Groups, g)
		}
	}
	for i := range a.Threads {
		if a.Threads[i].Group != "" && !groupKept(a.Groups, a.Threads[i].Group) {
			a.Threads[i].Group = ""
			a.byLabel[a.Threads[i].Label].Group = ""
		}
	}

	var people []personDigest
	for email, x := range rel {
		if x.sentTo == 0 || x.received == 0 {
			continue
		}
		people = append(people, personDigest{Name: nameOf(Address{Email: email}), Relation: relationOf(email), Exchanged: x.sentTo + x.received})
	}
	sort.Slice(people, func(i, j int) bool {
		if people[i].Exchanged != people[j].Exchanged {
			return people[i].Exchanged > people[j].Exchanged
		}
		return people[i].Name < people[j].Name
	})
	if len(people) > 12 {
		people = people[:12]
	}
	a.People = people
	return a
}

func groupKept(groups []groupDigest, id string) bool {
	for _, g := range groups {
		if g.ID == id {
			return true
		}
	}
	return false
}

var askPattern = regexp.MustCompile(`(?i)\?|\b(could you|can you|would you|please|let me know|send (me|over|us)|sign|confirm|availability|available|following up|follow up|checking in|any update|reminder|by (mon|tue|wed|thu|fri|eod|end of)|when can|need (your|you to)|waiting on)\b`)

var nudgePattern = regexp.MustCompile(`(?i)\b(following up|follow(ing)?-up|just checking|checking in|bumping|gentle reminder|friendly reminder|any update|circling back|did you get a chance)\b`)

// closedPattern is how a thread usually ends when nothing is left to do. A
// last message like this means the loop closed, whoever sent it.
var closedPattern = regexp.MustCompile(`(?i)^\s*(thanks|thank you|thx|great|perfect|sounds good|got it|will do|done|ok|okay|cheers|appreciate it|no worries)[\s.!,]*(\S+[\s.!,]*){0,4}$`)

func digestThread(t *thread, self map[string]bool, rel map[string]*relationship, nameOf func(Address) string, relationOf func(string) string, now time.Time) *threadDigest {
	var others []Address
	seen := map[string]bool{}
	youSent, theySent := 0, 0
	for _, m := range t.messages {
		if self[m.From.Email] {
			youSent++
		} else {
			theySent++
		}
		for _, a := range append(append([]Address{m.From}, m.To...), m.Cc...) {
			if a.Email == "" || self[a.Email] || seen[a.Email] || isAutomatedAddress(a.Email) {
				continue
			}
			seen[a.Email] = true
			others = append(others, a)
		}
	}
	if len(others) == 0 {
		return nil
	}
	last := t.messages[len(t.messages)-1]
	d := &threadDigest{
		threadID:      t.id,
		Subject:       cleanSubject(t.messages[0].Subject),
		YouSent:       youSent,
		TheySent:      theySent,
		DaysSinceLast: calendarDaysBetween(last.Date, now),
	}
	// The two-day wait is counted in working days, so mail sent on a Friday
	// is not stalled on Monday morning; the model sees calendar days, which
	// is how people say how long they have waited.
	waited := businessDaysBetween(last.Date, now)
	for _, a := range others {
		if len(d.People) == 6 {
			break
		}
		d.People = append(d.People, personRef{Name: nameOf(a), Relation: relationOf(a.Email)})
	}
	// Trailing messages from the person with no answer in between: each one
	// after the first is a nudge they already had to send.
	trailing := 0
	for i := len(t.messages) - 1; i >= 0 && self[t.messages[i].From.Email]; i-- {
		trailing++
	}
	d.FollowUps = max(0, trailing-1)
	for _, m := range t.messages {
		if self[m.From.Email] && nudgePattern.MatchString(m.Snippet) && d.FollowUps == 0 {
			d.FollowUps = 1
		}
	}
	start := max(0, len(t.messages)-3)
	for _, m := range t.messages[start:] {
		from := "you"
		if !self[m.From.Email] {
			from = nameOf(m.From)
		}
		d.Messages = append(d.Messages, snippetDigest{From: from, DaysAgo: calendarDaysBetween(m.Date, now), Text: clip(m.Snippet, 220)})
	}

	lastFromSelf := self[last.From.Email]
	if lastFromSelf {
		d.LastFrom = "you"
	} else {
		d.LastFrom = nameOf(last.From)
	}
	if closedPattern.MatchString(last.Snippet) || waited < 2 || d.DaysSinceLast > 30 {
		return d
	}
	if lastFromSelf {
		if onlyServiceDesks(others) {
			// Waiting on a company's support desk is the person's own
			// errand (a return, a refund), not work to hand to Shadway.
			return d
		}
		// The person asked something of a real person and is still waiting.
		if askPattern.MatchString(last.Snippet) || d.FollowUps > 0 || youSent > theySent {
			d.Kind = kindWaitingOnThem
		}
		return d
	}
	// Someone asked the person directly. It only counts from someone they
	// already correspond with, and only when it reads like a request.
	direct := false
	for _, a := range last.To {
		if self[a.Email] {
			direct = true
		}
	}
	x := rel[last.From.Email]
	twoWay := x != nil && x.sentTo > 0 && x.received > 0
	if direct && (twoWay || youSent > 0) && askPattern.MatchString(last.Snippet) && len(strings.TrimSpace(last.Snippet)) >= 25 {
		d.Kind = kindWaitingOnYou
	}
	return d
}

var serviceDesks = []string{"cs", "support", "help", "helpdesk", "care", "customercare", "customerservice", "customer-service", "service", "returns", "refunds", "concierge"}

func onlyServiceDesks(people []Address) bool {
	for _, a := range people {
		local := strings.ToLower(localPart(a.Email))
		desk := false
		for _, d := range serviceDesks {
			if local == d {
				desk = true
			}
		}
		if !desk {
			return false
		}
	}
	return true
}

func scoreThread(d *threadDigest) float64 {
	s := 1.0
	if d.Kind == kindWaitingOnYou {
		s = 0.8
	}
	s += 0.35 * math.Log1p(float64(len(d.People)))
	s += 0.4 * float64(min(d.FollowUps, 3))
	s += 0.15 * float64(min(d.YouSent+d.TheySent, 6))
	for _, p := range d.People {
		if p.Relation != "colleague" {
			s += 0.25
			break
		}
	}
	// The strongest signal is a loop that has been open long enough to be
	// stuck but not so long it was abandoned.
	switch days := d.DaysSinceLast; {
	case days <= 10:
		s += 0.4
	case days <= 15:
		s += 0.15
	default:
		s -= 0.3
	}
	return s
}

// groupThreads finds batches: the same request the person sent to several
// people in separate threads ("Interview availability" to six candidates).
// A batch is the clearest sign of long, repetitive work Shadway can take.
func groupThreads(digests []*threadDigest, threads map[string]*thread, self map[string]bool) []groupDigest {
	byPattern := map[string][]*threadDigest{}
	all := map[string][]string{}
	for _, t := range threads {
		if len(t.messages) == 0 || !self[t.messages[0].From.Email] {
			continue
		}
		p := subjectPattern(t.messages[0].Subject, t.messages)
		if p == "" {
			continue
		}
		all[p] = append(all[p], t.id)
	}
	for _, d := range digests {
		t := threads[d.threadID]
		if !self[t.messages[0].From.Email] {
			continue
		}
		if p := subjectPattern(t.messages[0].Subject, t.messages); p != "" && len(all[p]) >= 3 {
			byPattern[p] = append(byPattern[p], d)
		}
	}
	patterns := make([]string, 0, len(byPattern))
	for p := range byPattern {
		patterns = append(patterns, p)
	}
	sort.Strings(patterns)
	var groups []groupDigest
	for i, p := range patterns {
		members := byPattern[p]
		if len(members) < 2 {
			continue
		}
		g := groupDigest{ID: fmt.Sprintf("g%d", i+1), Pattern: p, Total: len(all[p])}
		for _, d := range members {
			d.Group = g.ID
			g.Threads = append(g.Threads, d.threadID)
			if d.Kind == kindWaitingOnThem {
				g.Waiting++
			}
		}
		groups = append(groups, g)
	}
	return groups
}

var subjectPrefix = regexp.MustCompile(`(?i)^\s*((re|fw|fwd|aw|sv|wg|tr)\s*:\s*)+`)

// subjectPattern strips what varies between copies of one request (reply
// prefixes, the recipient's name, numbers and dates) so the copies match.
func subjectPattern(subject string, msgs []Message) string {
	s := strings.ToLower(subjectPrefix.ReplaceAllString(subject, ""))
	// Copies of one request usually name the recipient after a separator
	// ("Certificate of insurance needed - Kessler Electric"); the part before
	// it is the request.
	for _, sep := range []string{" - ", " \u2013 ", " \u2014 ", " | ", ": "} {
		if i := strings.Index(s, sep); i > 0 && len(strings.Fields(s[:i])) >= 2 {
			s = s[:i]
			break
		}
	}
	names := map[string]bool{}
	for _, m := range msgs {
		for _, a := range append(append([]Address{m.From}, m.To...), m.Cc...) {
			for _, w := range strings.FieldsFunc(strings.ToLower(a.Name+" "+localPart(a.Email)), splitWord) {
				names[w] = true
			}
		}
	}
	var words []string
	for _, w := range strings.FieldsFunc(s, splitWord) {
		if names[w] || strings.IndexFunc(w, unicode.IsDigit) >= 0 {
			continue
		}
		words = append(words, w)
	}
	if len(words) < 2 {
		return ""
	}
	return strings.Join(words, " ")
}

func splitWord(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }

func localPart(email string) string {
	if i := strings.IndexByte(email, '@'); i > 0 {
		return email[:i]
	}
	return email
}

func cleanSubject(s string) string {
	s = strings.TrimSpace(subjectPrefix.ReplaceAllString(s, ""))
	if s == "" {
		return "(no subject)"
	}
	return clip(s, 120)
}

func cleanName(n string) string {
	n = strings.Trim(strings.TrimSpace(n), "\"'")
	if i := strings.Index(n, ","); i > 0 {
		// "Park, Leo" reads better the other way round.
		n = strings.TrimSpace(n[i+1:]) + " " + strings.TrimSpace(n[:i])
	}
	return clip(n, 60)
}

func nameFromAddress(email string) string {
	local := localPart(email)
	parts := strings.FieldsFunc(local, func(r rune) bool { return r == '.' || r == '_' || r == '-' })
	for i, p := range parts {
		if p != "" {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	if len(parts) == 0 {
		return email
	}
	return strings.Join(parts, " ")
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimSpace(string(r[:n-1])) + "…"
}

// businessDaysBetween counts weekdays from a to b, so mail sent on a Friday
// is not "three days unanswered" on Monday morning.
func businessDaysBetween(a, b time.Time) int {
	if b.Before(a) {
		return 0
	}
	days := 0
	for d := a.AddDate(0, 0, 1); !d.After(b); d = d.AddDate(0, 0, 1) {
		if wd := d.Weekday(); wd != time.Saturday && wd != time.Sunday {
			days++
		}
	}
	return days
}

func calendarDaysBetween(a, b time.Time) int {
	if b.Before(a) {
		return 0
	}
	return int(b.Sub(a).Hours() / 24)
}
