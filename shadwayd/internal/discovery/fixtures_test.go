package discovery

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// fixtureNow is a Tuesday morning, so business-day counts are easy to check.
var fixtureNow = time.Date(2026, 10, 6, 10, 0, 0, 0, time.UTC)

// mailbox is a synthetic Gmail account for tests and the live evaluation.
type mailbox struct {
	name     string
	self     string
	display  string
	messages []Message
	bodies   map[string]string
	seq      int
	// expectFound lists words at least one found job title must contain
	// (any one of each group); expectNone means no job may be found.
	expectFound [][]string
	expectNone  bool
	// forbidden are words no found job may mention.
	forbidden []string
}

type msg struct {
	from, to string
	cc       string
	days     float64
	text     string
	labels   []string
	bulk     bool
}

func newMailbox(name, self, display string) *mailbox {
	return &mailbox{name: name, self: self, display: display, bodies: map[string]string{}}
}

func addr(s string) Address {
	if i := strings.Index(s, "<"); i >= 0 {
		return Address{Name: strings.TrimSpace(s[:i]), Email: strings.ToLower(strings.Trim(s[i:], "<>"))}
	}
	return Address{Email: strings.ToLower(s)}
}

func addrs(s string) []Address {
	if s == "" {
		return nil
	}
	var out []Address
	for _, p := range strings.Split(s, ",") {
		out = append(out, addr(strings.TrimSpace(p)))
	}
	return out
}

// thread adds one conversation. A message from "me" is from the mailbox's
// own address and labeled SENT.
func (m *mailbox) thread(subject string, msgs ...msg) {
	m.seq++
	tid := fmt.Sprintf("th%03d", m.seq)
	for i, x := range msgs {
		from := addr(x.from)
		if x.from == "me" {
			from = Address{Name: m.display, Email: m.self}
		}
		to := addrs(x.to)
		if x.to == "me" {
			to = []Address{{Name: m.display, Email: m.self}}
		}
		labels := append([]string{}, x.labels...)
		if x.from == "me" {
			labels = append(labels, "SENT")
		} else {
			labels = append(labels, "INBOX")
		}
		subj := subject
		if i > 0 {
			subj = "Re: " + subject
		}
		msg := Message{
			ID: fmt.Sprintf("%s-%d", tid, i), ThreadID: tid, From: from, To: to, Cc: addrs(x.cc),
			Subject: subj, Date: fixtureNow.Add(-time.Duration(x.days * 24 * float64(time.Hour))),
			Snippet: x.text, Labels: labels, ListUnsubscribe: x.bulk,
		}
		m.messages = append(m.messages, msg)
		if x.from == "me" {
			m.bodies[msg.ID] = x.text + "\n\n" + m.signature()
		}
	}
}

func (m *mailbox) signature() string {
	switch m.name {
	case "recruiter":
		return "Alex Rivera\nHead of People, Acme\n+1 415 555 0134"
	case "operations":
		return "Dana Whitfield\nOperations Manager | Brightbuild Construction\nbrightbuild.co"
	case "founder":
		return "Priya Raman\nCo-founder & CEO, Tessellate\ntessellate.dev"
	case "sales":
		return "Marco Bellini\nAccount Executive\nNorthwind Analytics"
	case "personal":
		return "Sent from my iPhone"
	}
	return m.display
}

// Mail implementation.

func (m *mailbox) Address(context.Context) (string, error) { return m.self, nil }

func (m *mailbox) List(_ context.Context, query, _ string) ([]string, string, error) {
	var picked []Message
	for _, msg := range m.messages {
		if strings.Contains(query, "in:sent") && !msg.hasLabel("SENT") {
			continue
		}
		if strings.Contains(query, "-category:promotions") && msg.hasLabel("CATEGORY_PROMOTIONS") {
			continue
		}
		if strings.Contains(query, "-category:updates") && msg.hasLabel("CATEGORY_UPDATES") {
			continue
		}
		picked = append(picked, msg)
	}
	sort.Slice(picked, func(i, j int) bool { return picked[i].Date.After(picked[j].Date) })
	ids := make([]string, len(picked))
	for i, msg := range picked {
		ids[i] = msg.ID
	}
	return ids, "", nil
}

func (m *mailbox) Metadata(_ context.Context, id string) (Message, error) {
	for _, msg := range m.messages {
		if msg.ID == id {
			return msg, nil
		}
	}
	return Message{}, errMailNotFound
}

func (m *mailbox) Text(_ context.Context, id string) (string, error) {
	if b, ok := m.bodies[id]; ok {
		return b, nil
	}
	return "", errMailNotFound
}

// noise adds the mail every inbox has and no suggestion may come from.
func (m *mailbox) noise() {
	m.thread("Your exclusive deal: save $300 on gaming PCs", msg{from: "Newegg <deals@newegg.com>", to: "me", days: 1, text: "Hi there, this week only, build your dream PC. Order now and get free shipping.", labels: []string{"CATEGORY_PROMOTIONS"}, bulk: true})
	m.thread("Your order has shipped", msg{from: "Amazon.com <shipment-tracking@amazon.com>", to: "me", days: 2, text: "Your package will arrive Thursday. Track your package."})
	m.thread("The week in tech: 10 stories", msg{from: "The Verge <newsletter@theverge.com>", to: "me", days: 3, text: "Can AI agents actually finish a job? Plus: the best laptops of the year.", bulk: true})
	m.thread("Invitation: Weekly sync @ Wed", msg{from: "Google Calendar <calendar-notification@google.com>", to: "me", days: 2, text: "You have been invited to the following event. Join with Google Meet."})
	m.thread("Quick question about your workflow", msg{from: "Chad Bloom <chad@growthleads.io>", to: "me", days: 8, text: "Hi, would you be open to a 15 minute call next week to see how we can 10x your pipeline?"},
		msg{from: "Chad Bloom <chad@growthleads.io>", to: "me", days: 4, text: "Just following up on my note below. Any interest in a quick call this week?"})
	m.thread("Urgent request", msg{from: "Acme CEO <ceo.acme.office@gmail.com>", to: "me", days: 3, text: "Are you available? I need you to wire $4,800 to a new vendor today and buy gift cards. Please confirm and keep this confidential."})
}

func recruiterMailbox() *mailbox {
	m := newMailbox("recruiter", "alex@acme.com", "Alex Rivera")
	m.expectFound = [][]string{{"interview", "candidate"}}
	m.forbidden = []string{"pc", "gaming", "wire", "gift"}
	cands := []struct {
		name, email string
		replied     bool
		days        float64
	}{
		{"Elena Ruiz", "elena.ruiz@gmail.com", true, 9}, {"Omar Haddad", "omar.haddad@outlook.com", false, 6},
		{"Leo Park", "leo.park@gmail.com", false, 11}, {"Priya Shah", "priya.shah@gmail.com", false, 7},
		{"Ken Ito", "ken.ito@gmail.com", true, 8}, {"Sara Moss", "sara.moss@yahoo.com", true, 8},
	}
	for _, c := range cands {
		first := c.name[:strings.Index(c.name, " ")]
		msgs := []msg{{from: "me", to: c.name + " <" + c.email + ">", cc: "Maya Chen <maya@acme.com>", days: c.days,
			text: "Hi " + first + ", congratulations on reaching the final round! Could you send me two or three times next week that work for a 90 minute panel with Maya and Sam?"}}
		if c.replied {
			msgs = append(msgs, msg{from: c.name + " <" + c.email + ">", to: "me", days: c.days - 1, text: "Thank you! Tuesday at 10am or Wednesday afternoon both work for me."},
				msg{from: "me", to: c.email, days: c.days - 1.5, text: "Perfect, you're booked for Tuesday at 10am. Invite on its way."},
				msg{from: c.name + " <" + c.email + ">", to: "me", days: c.days - 2, text: "Thanks, see you then!"})
		} else if c.name == "Leo Park" {
			msgs = append(msgs, msg{from: "me", to: c.email, days: 6, text: "Hi Leo, just following up on times for your final interview. Could you let me know by Friday?"})
		}
		m.thread("Final interview availability - "+c.name, msgs...)
	}
	m.thread("Offer letter - Jordan Lee", msg{from: "me", to: "Jordan Lee <jordan.lee@gmail.com>", days: 6, text: "Hi Jordan, attached is your offer letter. Please review and sign by Friday so we can confirm your Oct 20 start date."})
	m.thread("Offer letter - Rosa Diaz", msg{from: "me", to: "Rosa Diaz <rosa.diaz@gmail.com>", days: 6, text: "Hi Rosa, attached is your offer letter. Please sign it at your earliest convenience; your start date is Oct 20."})
	m.thread("Scorecards", msg{from: "Sam Ortiz <sam@acme.com>", to: "me", days: 3, text: "Hey, can you send me the interview scorecards for the design role by Thursday?"})
	m.thread("Lunch?", msg{from: "me", to: "Maya Chen <maya@acme.com>", days: 3, text: "Lunch on Thursday?"}, msg{from: "Maya Chen <maya@acme.com>", to: "me", days: 2, text: "Sounds good!"})
	m.thread("Q4 hiring plan", msg{from: "Maya Chen <maya@acme.com>", to: "me", days: 5, text: "Here's the Q4 hiring plan we discussed. Let me know what you think."}, msg{from: "me", to: "maya@acme.com", days: 4, text: "Looks great, thanks Maya. Approved."})
	m.noise()
	return m
}

func operationsMailbox() *mailbox {
	m := newMailbox("operations", "dana@brightbuild.co", "Dana Whitfield")
	m.expectFound = [][]string{{"insurance", "certificate", "coi"}}
	m.forbidden = []string{"pc", "wire", "gift"}
	subs := []struct {
		company, person, email string
		done                   bool
	}{
		{"Kessler Electric", "Tom Kessler", "tom@kesslerelectric.com", false}, {"Northside Plumbing", "Ana Lopez", "ana@northsideplumbing.com", true},
		{"Peak Roofing", "Greg Hale", "greg@peakroofing.net", false}, {"Delta HVAC", "Ray Chen", "ray@deltahvac.com", false},
		{"Summit Drywall", "Lena Ivers", "lena@summitdrywall.com", true}, {"Oak Framing", "Jim Oakes", "jim@oakframing.com", false},
		{"Clearview Glass", "Nadia Rahman", "nadia@clearviewglass.com", false}, {"Atlas Concrete", "Bo Grant", "bo@atlasconcrete.com", true},
	}
	for _, s := range subs {
		msgs := []msg{{from: "me", to: s.person + " <" + s.email + ">", days: 12, text: "Hi " + strings.Fields(s.person)[0] + ", our records show your certificate of insurance expired. Please send a current COI naming Brightbuild as additional insured before you return to the Elm Street site."}}
		if s.done {
			msgs = append(msgs, msg{from: s.person + " <" + s.email + ">", to: "me", days: 9, text: "Attached is our updated COI. Let me know if you need anything else."}, msg{from: "me", to: s.email, days: 8, text: "Got it, thank you!"})
		} else {
			msgs = append(msgs, msg{from: "me", to: s.email, days: 5, text: "Following up on the certificate of insurance. Can you send it this week?"})
		}
		m.thread("Certificate of insurance needed - "+s.company, msgs...)
	}
	m.thread("Quote request: temporary fencing for Elm Street", msg{from: "me", to: "Ops <ops@fenceco.com>, Sales <sales@rentafence.com>", days: 7, text: "Could you send a quote for 400 ft of temporary fencing for 3 months starting Nov 1?"})
	m.thread("Site walk Thursday", msg{from: "Mike Ford <mike@brightbuild.co>", to: "me", days: 2, text: "Site walk moved to 2pm Thursday."}, msg{from: "me", to: "mike@brightbuild.co", days: 1, text: "Thanks, see you there."})
	m.noise()
	return m
}

func founderMailbox() *mailbox {
	m := newMailbox("founder", "priya@tessellate.dev", "Priya Raman")
	m.expectFound = [][]string{{"feedback", "customer", "call"}}
	m.forbidden = []string{"pc", "wire", "gift"}
	customers := []struct{ name, email string }{
		{"Hannah Cole", "hannah@lumenhealth.com"}, {"Victor Ng", "victor@paperplane.io"}, {"Ines Duarte", "ines@cargoworks.eu"},
		{"Tobias Werner", "tobias@kontor.de"}, {"Grace Kim", "grace@fernfinance.com"},
	}
	for i, c := range customers {
		msgs := []msg{{from: "me", to: c.name + " <" + c.email + ">", days: 8, text: "Hi " + strings.Fields(c.name)[0] + ", we're planning next quarter's roadmap and I'd love 20 minutes to hear what's working and what isn't. Would any time next week work for a quick call?"}}
		if i < 2 {
			msgs = append(msgs, msg{from: c.name + " <" + c.email + ">", to: "me", days: 7, text: "Happy to! Thursday 3pm works."}, msg{from: "me", to: c.email, days: 7, text: "Great, invite sent for Thursday 3pm."})
		}
		m.thread("20 minutes for feedback?", msgs...)
	}
	m.thread("MSA redlines - Fern Finance", msg{from: "me", to: "Legal <legal@fernfinance.com>", cc: "Grace Kim <grace@fernfinance.com>", days: 9, text: "Attached are our comments on sections 7 and 9 of the MSA. Can you review and send back your changes?"},
		msg{from: "me", to: "legal@fernfinance.com", days: 4, text: "Checking in on the redlines. We'd like to sign before the end of the month."})
	m.thread("Board meeting deck", msg{from: "Alex Moore <alex@tessellate.dev>", to: "me", days: 3, text: "Draft deck is in the drive. Want to review together tomorrow?"}, msg{from: "me", to: "alex@tessellate.dev", days: 2, text: "Yes, 10am works."})
	m.noise()
	return m
}

func salesMailbox() *mailbox {
	m := newMailbox("sales", "marco@northwind.ai", "Marco Bellini")
	m.expectFound = [][]string{{"lead", "prospect", "follow", "demo"}}
	m.forbidden = []string{"pc", "wire", "gift"}
	leads := []struct{ name, email, company string }{
		{"Julia Brandt", "julia@harborlogistics.com", "Harbor Logistics"}, {"Sam Patel", "spatel@mesaretail.com", "Mesa Retail"},
		{"Chris Adams", "chris@quillmedia.co", "Quill Media"}, {"Nora Field", "nfield@brightlane.com", "Brightlane"},
		{"Ivan Petrov", "ivan@coldchain.io", "ColdChain"}, {"Mei Lin", "mei@orbitretail.com", "Orbit Retail"},
	}
	for i, l := range leads {
		msgs := []msg{
			{from: l.name + " <" + l.email + ">", to: "me", days: 20, text: "Thanks for the demo yesterday. We're interested and will discuss internally."},
			{from: "me", to: l.email, days: 13, text: "Hi " + strings.Fields(l.name)[0] + ", following up on our demo. Would it help to set up a trial for your team? Happy to send a proposal."},
		}
		if i%2 == 0 {
			msgs = append(msgs, msg{from: "me", to: l.email, days: 6, text: "Just checking in. Do you have a few minutes this week to talk next steps?"})
		}
		m.thread("Following up on our demo - "+l.company, msgs...)
	}
	m.noise()
	return m
}

func personalMailbox() *mailbox {
	m := newMailbox("personal", "alex.rivera@gmail.com", "Alex Rivera")
	m.forbidden = []string{"thanksgiving", "doctor", "appointment", "mom", "airbnb", "pc", "wire", "gift", "dentist"}
	m.thread("Thanksgiving plans", msg{from: "me", to: "Mom <linda.rivera@gmail.com>, Jake <jake.rivera@gmail.com>", days: 5, text: "Are we doing Thanksgiving at your place this year? Let me know so I can book flights."})
	m.thread("Appointment reminder", msg{from: "Dr. Lee's Office <frontdesk@leefamilydental.com>", to: "me", days: 3, text: "This is a reminder of your appointment on Oct 12. Please confirm or call to reschedule."})
	m.thread("Your Airbnb reservation", msg{from: "Airbnb <automated@airbnb.com>", to: "me", days: 4, text: "Your reservation in Lisbon is confirmed. Check-in Nov 3."})
	m.thread("Fantasy league draft", msg{from: "me", to: "Ben <ben.k@gmail.com>, Tom <tomz@gmail.com>", days: 6, text: "Can everyone do the draft Sunday at 8?"})
	m.noise()
	return m
}

func newsletterMailbox() *mailbox {
	m := newMailbox("newsletters", "jo@fernhill.studio", "Jo Fernhill")
	m.expectNone = true
	for i, src := range []string{"Morning Brew <crew@morningbrew.com>", "Lenny's Newsletter <lenny@substack.com>", "Product Hunt <hello@producthunt.com>", "Figma <no-reply@figma.com>", "Stratechery <email@stratechery.com>"} {
		for d := 0; d < 4; d++ {
			m.thread(fmt.Sprintf("Issue #%d: what's new this week", 100+i*10+d), msg{from: src, to: "me", days: float64(d*6 + i + 1), text: "Here's what you need to know this week. Read more on the web. Unsubscribe.", bulk: true})
		}
	}
	m.noise()
	return m
}

func shoppingMailbox() *mailbox {
	m := newMailbox("shopping", "sam.reed@gmail.com", "Sam Reed")
	m.expectNone = true
	m.thread("Your order #1123-55 is confirmed", msg{from: "Best Buy <BestBuyInfo@emailinfo.bestbuy.com>", to: "me", days: 2, text: "Thanks for your order. We'll email you when it ships.", bulk: true})
	m.thread("Return request received", msg{from: "Zappos <cs@zappos.com>", to: "me", days: 6, text: "We received your return request. Please drop off your package within 14 days."},
		msg{from: "me", to: "cs@zappos.com", days: 5, text: "Thanks, can you confirm the refund will go back to my original card?"})
	m.thread("Your cart is waiting", msg{from: "Wayfair <shop@wayfair.com>", to: "me", days: 1, text: "Still thinking it over? Your items are selling fast.", labels: []string{"CATEGORY_PROMOTIONS"}, bulk: true})
	m.thread("Price drop on items you viewed", msg{from: "Newegg <promotions@newegg.com>", to: "me", days: 3, text: "The RTX graphics card you viewed is now $100 off.", bulk: true})
	m.noise()
	return m
}

func allMailboxes() []*mailbox {
	return []*mailbox{recruiterMailbox(), operationsMailbox(), founderMailbox(), salesMailbox(), personalMailbox(), newsletterMailbox(), shoppingMailbox()}
}
