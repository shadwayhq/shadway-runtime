package discovery

import (
	"fmt"
	"strings"
)

// template is one ready-made job. Every one is long-running work that waits
// on other people, which is what Shadway is for, and none moves money or asks
// anyone for credentials. The model only picks templates and supplies the
// few slot values below; the text people read is rendered here, so a
// ready-made job can never say something the run did not establish.
type template struct {
	id     string
	title  string
	why    string
	length string
	icon   Icon
	prompt string
	// fits says which people this job suits, for the model choosing four.
	fits string
	// personal renders the why line from the profile when it has the facts
	// to make it specific; it returns "" to keep the generic line.
	personal func(p Profile) string
}

var library = []template{
	{
		id: "chase_replies", title: "Chase replies you’re waiting on",
		why: "Follows up by email and phone until each person answers", length: "Ongoing", icon: IconGmail,
		prompt: "Find the emails I sent in the last two weeks that are still waiting on a reply, and follow up with each person by email, then by phone if they still don't answer, until they reply. Tell me what each person said.",
		fits:   "anyone who sends requests to many people",
	},
	{
		id: "book_group_meeting", title: "Book a meeting with a group of people",
		why: "Finds a time that works for everyone and sends the invite", length: "A few days", icon: IconCalendar,
		prompt: "Book a meeting with a group of people I'll name. Ask each person for times that work, find one that suits everyone, and send the calendar invite.",
		fits:   "anyone who coordinates people across teams or companies",
	},
	{
		id: "collect_documents", title: "Collect documents from a list of people",
		why: "Asks each person, checks what comes back, and chases the rest", length: "About 1 week", icon: IconDocs,
		prompt: "Collect a document from each person on a list I'll give you. Ask each one, check that what they send is complete, and follow up with anyone who hasn't sent it.",
		fits:   "operations, finance, HR, legal, compliance",
	},
	{
		id: "collect_signatures", title: "Get a form signed by everyone on a list",
		why: "Sends it, answers questions, and follows up until all have signed", length: "About 2 weeks", icon: IconDocs,
		prompt: "Send a form to everyone on a list I'll give you, answer their questions about it, and follow up until everyone has signed.",
		fits:   "HR, legal, operations, founders",
	},
	{
		id: "book_interviews", title: "Book interviews for your open roles",
		why: "Finds times with candidates and your team, and keeps everyone updated", length: "About 2 weeks", icon: IconCalendar,
		prompt: "Book interviews for our open roles. For each candidate I share, find a time that works for them and the interviewers, send the invites, and keep candidates updated until every interview is booked.",
		fits:   "recruiting, HR, hiring managers, founders of companies that are hiring",
		personal: func(p Profile) string {
			if p.OpenRoles > 0 && p.Website != "" {
				return fmt.Sprintf("%s lists %d open %s. Finds times with candidates and your team", p.Website, p.OpenRoles, plural(p.OpenRoles, "role", "roles"))
			}
			return ""
		},
	},
	{
		id: "check_references", title: "Check references for your finalists",
		why: "Calls and emails each reference, then sends you a summary", length: "About 1 week", icon: IconPhone,
		prompt: "Check references for the finalists I share. Call and email each reference, ask our questions, and send me a summary for each candidate.",
		fits:   "recruiting, HR, hiring managers",
	},
	{
		id: "new_hire_ready", title: "Get every new hire ready before day one",
		why: "Collects their forms and books their first-week meetings", length: "About 2 weeks", icon: IconDocs,
		prompt: "Get every new hire I list ready before their start date: collect their signed forms, chase anything missing, and book their first-week meetings.",
		fits:   "HR, people operations, office managers",
	},
	{
		id: "handbook_signoffs", title: "Collect this year’s handbook sign-offs",
		why: "Emails everyone and follows up until all have signed", length: "About 3 weeks", icon: IconDocs,
		prompt: "Send this year's employee handbook to everyone at the company and follow up until each person has signed that they've read it. Tell me who is left each week.",
		fits:   "HR, people operations, compliance",
		personal: func(p Profile) string {
			if p.Company != "" {
				return "Emails everyone at " + p.Company + " and follows up until all have signed"
			}
			return ""
		},
	},
	{
		id: "supplier_paperwork", title: "Collect insurance and tax forms from suppliers",
		why: "Asks each supplier, checks dates and coverage, and chases the rest", length: "About 2 weeks", icon: IconDocs,
		prompt: "Collect current insurance certificates and tax forms from each of our suppliers. Check the dates and coverage on what comes back, send back anything expired, and follow up until every supplier is on file.",
		fits:   "operations, procurement, finance, construction, facilities",
	},
	{
		id: "customer_feedback", title: "Call customers for feedback",
		why: "Calls each customer, asks your questions, and sends you what they said", length: "About 1 week", icon: IconPhone,
		prompt: "Call the customers I list and ask them our feedback questions. Send me what each one said and the patterns across them.",
		fits:   "founders, product, customer success, small business owners",
	},
	{
		id: "renewal_check_ins", title: "Check in with customers before renewal",
		why: "Emails and calls each account ahead of its renewal date", length: "Ongoing", icon: IconPhone,
		prompt: "Before each customer's renewal date, email and then call them to check in, answer their questions, and tell me which ones need my attention.",
		fits:   "customer success, account management, founders of B2B companies",
	},
	{
		id: "event_rsvps", title: "Get RSVPs for your event",
		why: "Invites everyone, answers questions, and follows up until each person replies", length: "About 2 weeks", icon: IconGmail,
		prompt: "Invite the people I list to our event, answer their questions, and follow up until every person has said yes or no. Keep me updated on the count.",
		fits:   "marketing, events, community, founders",
	},
	{
		id: "contractor_setup", title: "Get contractors set up to start",
		why: "Collects signed contracts and tax forms from each contractor", length: "About 1 week", icon: IconDocs,
		prompt: "Get each contractor I list ready to start: send them their contract, collect it signed with their tax form, and follow up until everyone is done.",
		fits:   "operations, founders, agencies, project managers",
	},
	{
		id: "revive_leads", title: "Follow up with leads who went quiet",
		why: "Emails and calls each lead until they book a call or say no", length: "About 2 weeks", icon: IconPhone,
		prompt: "Follow up with the leads who stopped replying. Email and then call each one until they book a call with me or tell us no, and keep me updated.",
		fits:   "sales, business development, founders, agencies",
	},
	{
		id: "supplier_quotes", title: "Get quotes from suppliers",
		why: "Asks several suppliers for quotes and lays them side by side for you", length: "About 1 week", icon: IconGmail,
		prompt: "Get quotes for what I describe from at least three suppliers. Ask each one, follow up until they reply, and send me the quotes side by side.",
		fits:   "procurement, operations, office managers, small business owners",
	},
	{
		id: "timesheets", title: "Get everyone’s timesheets in",
		why: "Reminds each person until every timesheet is in", length: "A few days", icon: IconGmail,
		prompt: "Get timesheets in from everyone on my team for this period. Remind each person who hasn't submitted until everyone has, and tell me when it's done.",
		fits:   "operations, project managers, agencies, finance",
	},
	{
		id: "team_survey", title: "Get your team to answer a survey",
		why: "Sends it, reminds people, and tells you when everyone has answered", length: "About 1 week", icon: IconGmail,
		prompt: "Send a survey to the people I list, remind anyone who hasn't answered, and tell me when everyone has.",
		fits:   "HR, managers, founders, operations",
	},
	{
		id: "partner_outreach", title: "Reach out to partners about a launch",
		why: "Contacts each partner, answers questions, and tracks who is in", length: "About 2 weeks", icon: IconGmail,
		prompt: "Contact each partner I list about our upcoming launch, answer their questions, follow up until each one replies, and tell me who is taking part.",
		fits:   "partnerships, marketing, founders",
	},
}

// defaultReady is the fallback when the model is unavailable or chooses
// badly: general jobs that suit almost anyone.
var defaultReady = []string{"chase_replies", "book_group_meeting", "collect_documents", "collect_signatures"}

func templateByID(id string) (template, bool) {
	for _, t := range library {
		if t.id == id {
			return t, true
		}
	}
	return template{}, false
}

// renderReady turns chosen template ids into Home rows, dropping unknown ids
// and duplicates and topping up from defaultReady so Home always has four.
func renderReady(ids []string, p Profile) []Job {
	seen := map[string]bool{}
	var jobs []Job
	add := func(id string) {
		t, ok := templateByID(id)
		if !ok || seen[id] || len(jobs) >= 4 {
			return
		}
		seen[id] = true
		why := t.why
		if t.personal != nil {
			if w := t.personal(p); w != "" {
				why = w
			}
		}
		jobs = append(jobs, Job{ID: "ready_" + t.id, Kind: KindReady, Title: t.title, Why: why, Length: t.length, Icon: t.icon, Prompt: t.prompt})
	}
	for _, id := range ids {
		add(id)
	}
	for _, id := range defaultReady {
		add(id)
	}
	return jobs
}

// libraryForModel describes the templates for the choosing prompt.
func libraryForModel() string {
	var b strings.Builder
	for _, t := range library {
		fmt.Fprintf(&b, "- %s: %s (suits %s)\n", t.id, t.title, t.fits)
	}
	return b.String()
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
