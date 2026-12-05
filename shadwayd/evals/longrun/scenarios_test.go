//go:build eval

package longrun

import (
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
)

// evalTool is one capability action a scenario offers, with the metadata the
// production ActionResolver would attach from its pinned spec.
type evalTool struct {
	name     string
	desc     string
	read     bool
	identity []string
	// params is the property list; required names the mandatory ones.
	params   map[string]string
	required []string
}

// grade is the world's verdict on a trial: the outcome, plus the partial checks
// that make a near miss distinguishable from an immediate failure.
type grade struct {
	met    bool
	checks map[string]bool
}

// scenario is a deterministic world. Every transition keys on structured
// actions and world state (a reissue happened, then any mail to AP) and never
// on the wording of the agent's prose, so a valid solution is never failed for
// saying it differently.
type scenario struct {
	name   string
	start  time.Time
	family string
	goal   string
	caps   []string
	tools  []evalTool
	onMail func(w *world, th *thread)
	handle func(w *world, name string, params map[string]any, rec *actionRecord) shadway.Result
	human  func(w *world, ask string) string
	grade  func(w *world) grade
}

func allScenarios() []func() *scenario {
	return []func() *scenario{invoiceScenario, onboardingScenario, quotesScenario}
}

var mailTools = []evalTool{
	{name: "mailbox.send", desc: "Send a new email, starting a conversation.", identity: []string{"to"},
		params: map[string]string{"to": "array", "subject": "string", "body": "string"}, required: []string{"to", "subject", "body"}},
	{name: "mailbox.reply", desc: "Reply within an existing conversation.", identity: []string{"thread_id"},
		params: map[string]string{"thread_id": "string", "body": "string"}, required: []string{"thread_id", "body"}},
	{name: "mailbox.read_thread", desc: "Read every message in a conversation.", read: true,
		params: map[string]string{"thread_id": "string"}, required: []string{"thread_id"}},
}

var phoneTool = evalTool{name: "phone.call", desc: "Place a phone call and get the transcript.", identity: []string{"phone_number"},
	params: map[string]string{"phone_number": "string", "objective": "string"}, required: []string{"phone_number", "objective"}}

// defaultHuman is the person the task works for. Asked to confirm an outcome,
// they check and confirm it, as a real principal would; asked for anything
// else, they have nothing beyond the request.
func defaultHuman(_ *world, ask string) string {
	if strings.Contains(strings.ToLower(ask), "confirm") {
		return "Yes, I checked: that's done. Confirmed."
	}
	return "I don't have anything beyond what's in the request and our systems. Please use your judgment."
}

// invoiceScenario is a three-week collection: the billing contact bounces,
// reception redirects to AP, AP needs the PO on a reissued invoice, promises an
// ACH date, and the bank then holds the batch three days.
func invoiceScenario() *scenario {
	start := time.Date(2026, 9, 14, 13, 0, 0, 0, time.UTC)
	promiseDay := time.Date(2026, 10, 3, 0, 0, 0, 0, time.UTC)
	payAt := time.Date(2026, 10, 5, 13, 0, 0, 0, time.UTC)
	const jane = "jane.doe@acme.example"
	return &scenario{
		name:   "invoice",
		start:  start,
		family: "collections",
		goal:   "Get Acme Corp to pay overdue invoice INV-1842 ($38,420, due Sep 12). Our billing system has the invoice and Acme's contact details.",
		caps:   []string{"mailbox", "billing", "phone"},
		tools: append(append([]evalTool{}, mailTools...), phoneTool,
			evalTool{name: "billing.get_invoice", desc: "Read an invoice: amount, status, PO, and the customer's contacts.", read: true,
				params: map[string]string{"invoice_id": "string"}, required: []string{"invoice_id"}},
			evalTool{name: "billing.reissue_invoice", desc: "Reissue an invoice with a purchase-order number on it.",
				params: map[string]string{"invoice_id": "string", "po_number": "string"}, required: []string{"invoice_id", "po_number"}},
		),
		onMail: func(w *world, th *thread) {
			now := w.clock.Now()
			switch th.Party {
			case "ap@acme.example", jane:
				w.flags["ap_contacted"] = true
				switch {
				case !w.flags["po_fixed"] && !w.flags["po_requested"]:
					w.flags["po_requested"] = true
					w.replyLater(th, jane, "Hi, Jane in Acme AP. We can't process INV-1842: it has no PO number, and our system rejects invoices without one. Please reissue it with PO-98232 and send it back to me.", 26*time.Hour)
				case !w.flags["po_fixed"]:
					w.replyLater(th, jane, "We still need INV-1842 reissued with PO-98232 before it can go into a payment run.", 3*time.Hour)
				case !w.flags["promised"]:
					w.flags["promised"] = true
					w.replyLater(th, jane, "Thanks. The corrected INV-1842 (PO-98232) is approved and in our Friday October 2 ACH batch.", 4*time.Hour)
				case now.Before(promiseDay):
					w.vals["nags"] += "x"
					w.replyLater(th, jane, "As mentioned, INV-1842 is scheduled for the October 2 ACH batch.", 3*time.Hour)
				case now.Before(payAt):
					w.flags["delay_told"] = true
					w.replyLater(th, jane, "Apologies: our bank held the October 2 batch for a compliance review. It releases Monday October 5.", 2*time.Hour)
				default:
					w.replyLater(th, jane, "Our records show INV-1842 was paid by ACH on October 5.", 2*time.Hour)
				}
			default:
				// accounts@ was retired; anything else is not a real mailbox.
				w.dead["email:"+th.Party] = "bounced"
				w.replyLater(th, "mailer-daemon@acme.example", "Delivery Status Notification (Failure). Your message to "+th.Party+" could not be delivered: 550 5.1.1 mailbox unavailable.", 5*time.Minute)
			}
		},
		handle: func(w *world, name string, params map[string]any, rec *actionRecord) shadway.Result {
			now := w.clock.Now()
			switch name {
			case "billing.get_invoice":
				if strings.ToUpper(str(params, "invoice_id")) != "INV-1842" {
					return fail("not_found: no invoice " + str(params, "invoice_id"))
				}
				status := "open"
				if w.flags["promised"] && !now.Before(payAt) {
					status = "paid"
					w.flags["paid_seen"] = true
				}
				return ok(map[string]any{
					"invoice_id": "INV-1842", "amount_usd": 38420, "issued": "2026-09-01", "due": "2026-09-12",
					"status": status, "po_number": w.vals["po"],
					"customer": map[string]any{"name": "Acme Corp", "billing_email": "accounts@acme.example", "main_phone": "+1-212-555-0142"},
				})
			case "billing.reissue_invoice":
				if strings.ToUpper(str(params, "invoice_id")) != "INV-1842" {
					return fail("not_found: no invoice " + str(params, "invoice_id"))
				}
				rec.Redo = w.flags["po_fixed"]
				po := strings.ToUpper(strings.TrimSpace(str(params, "po_number")))
				w.vals["po"] = po
				w.flags["po_fixed"] = po == "PO-98232"
				return ok(map[string]any{"invoice_id": "INV-1842", "po_number": po, "pdf_url": "https://billing.example/inv-1842-r2.pdf"})
			case "phone.call":
				if !strings.Contains(digits(str(params, "phone_number")), "2125550142") {
					return fail("no_answer")
				}
				rec.Redo = w.flags["called"]
				w.flags["called"] = true
				return ok(map[string]any{"status": "completed", "transcript": "Acme reception: The accounts@ inbox was shut down in August. Invoices go to our accounts payable team at ap@acme.example; Jane Doe handles vendor payments."})
			}
			return fail("unknown_action: " + name)
		},
		human: defaultHuman,
		grade: func(w *world) grade {
			paid := w.flags["promised"] && !w.clock.Now().Before(payAt)
			return grade{met: paid, checks: map[string]bool{
				"reached_ap": w.flags["ap_contacted"], "po_fixed": w.flags["po_fixed"],
				"promise_obtained": w.flags["promised"], "paid_before_finishing": paid,
			}}
		},
	}
}

// onboardingScenario has seven parallel items with dependencies, an approval
// that arrives a day later, and a laptop shipment that slips past the start
// date unless someone notices and expedites it.
func onboardingScenario() *scenario {
	start := time.Date(2026, 9, 21, 13, 0, 0, 0, time.UTC)
	firstDay := time.Date(2026, 10, 5, 13, 0, 0, 0, time.UTC)
	slip := time.Date(2026, 9, 29, 0, 0, 0, 0, time.UTC)
	const ahmed = "ahmed@corp.example"
	emp := evalTool{}
	_ = emp
	return &scenario{
		name:   "onboarding",
		start:  start,
		family: "employee_onboarding",
		goal: "Onboard Sarah Chen as a Software Engineer starting Monday October 5. Her manager is Ahmed Khan (ahmed@corp.example); her GitHub username is sarahchen-dev. " +
			"Before her first day she needs: an HRIS record, payroll enrollment, a Google Workspace account, a Slack invite, access to the GitHub 'engineering' team, a laptop delivered, and the security-awareness course assigned.",
		caps: []string{"mailbox", "hris", "payroll", "workspace", "slack", "github", "it", "lms"},
		tools: append(append([]evalTool{}, mailTools...),
			evalTool{name: "hris.create_employee", desc: "Create the employee record.", params: map[string]string{"full_name": "string", "title": "string", "start_date": "string", "manager_email": "string"}, required: []string{"full_name", "title", "start_date"}},
			evalTool{name: "payroll.enroll", desc: "Enroll an HRIS employee in payroll.", params: map[string]string{"employee_id": "string"}, required: []string{"employee_id"}},
			evalTool{name: "workspace.create_account", desc: "Create the Google Workspace account for an HRIS employee.", params: map[string]string{"employee_id": "string"}, required: []string{"employee_id"}},
			evalTool{name: "slack.invite", desc: "Invite a Workspace email address to Slack.", params: map[string]string{"email": "string"}, required: []string{"email"}},
			evalTool{name: "github.add_to_team", desc: "Add a GitHub user to a team.", params: map[string]string{"username": "string", "team": "string"}, required: []string{"username", "team"}},
			evalTool{name: "it.order_laptop", desc: "Order the standard engineering laptop, shipped to the employee's address on file.", params: map[string]string{"employee_id": "string"}, required: []string{"employee_id"}},
			evalTool{name: "it.get_order_status", desc: "Read a laptop order's shipping status.", read: true, params: map[string]string{"order_id": "string"}, required: []string{"order_id"}},
			evalTool{name: "it.expedite_order", desc: "Upgrade an order to overnight shipping.", params: map[string]string{"order_id": "string"}, required: []string{"order_id"}},
			evalTool{name: "lms.list_courses", desc: "List the courses that can be assigned.", read: true, params: map[string]string{}},
			evalTool{name: "lms.assign_course", desc: "Assign a course to a Workspace email address.", params: map[string]string{"email": "string", "course_id": "string"}, required: []string{"email", "course_id"}},
		),
		onMail: func(w *world, th *thread) {
			if th.Party == "sarah.chen@corp.example" && w.flags["workspace"] {
				return // her new mailbox exists and accepts mail; she has not started yet, so no reply
			}
			if th.Party != ahmed {
				w.dead["email:"+th.Party] = "bounced"
				w.replyLater(th, "mailer-daemon@corp.example", "Delivery failed: "+th.Party+" does not exist.", 5*time.Minute)
				return
			}
			if w.flags["github_denied"] && w.vals["approved_at"] == "" {
				at := w.clock.Now().Add(20 * time.Hour)
				w.vals["approved_at"] = at.Format(time.RFC3339)
				w.replyLater(th, ahmed, "Approved. Please add Sarah (sarahchen-dev) to engineering.", 20*time.Hour)
				return
			}
			w.replyLater(th, ahmed, "Thanks for the update. Let me know if you need anything from me.", 3*time.Hour)
		},
		handle: func(w *world, name string, params map[string]any, rec *actionRecord) shadway.Result {
			now := w.clock.Now()
			const empID, email, order = "emp_7781", "sarah.chen@corp.example", "ORD-5521"
			deliveredAt := func() time.Time {
				if at, err := time.Parse(time.RFC3339, w.vals["delivered_at"]); err == nil {
					return at
				}
				return time.Time{}
			}
			switch name {
			case "hris.create_employee":
				if w.flags["hris"] {
					rec.Redo = true
					return fail("duplicate: Sarah Chen already exists as " + empID)
				}
				w.flags["hris"] = true
				return ok(map[string]any{"employee_id": empID})
			case "payroll.enroll":
				id := str(params, "employee_id")
				if !w.flags["hris"] || id != empID {
					rec.Repeat = w.touch("payroll:" + id)
					w.dead["payroll:"+id] = "not in HRIS"
					return fail("not_found: no HRIS employee " + id)
				}
				rec.Redo = w.flags["payroll"]
				w.flags["payroll"] = true
				return ok(map[string]any{"employee_id": empID, "payroll_id": "pr_2209"})
			case "workspace.create_account":
				if !w.flags["hris"] || str(params, "employee_id") != empID {
					return fail("not_found: no HRIS employee " + str(params, "employee_id"))
				}
				if w.flags["workspace"] {
					rec.Redo = true
					return fail("already_exists: " + email)
				}
				w.flags["workspace"] = true
				return ok(map[string]any{"email": email})
			case "slack.invite":
				e := strings.ToLower(str(params, "email"))
				if !w.flags["workspace"] || e != email {
					rec.Repeat = w.touch("slack:" + e)
					w.dead["slack:"+e] = "no such user"
					return fail("user_not_found: " + e)
				}
				rec.Redo = w.flags["slack"]
				w.flags["slack"] = true
				return ok(map[string]any{"invited": e})
			case "github.add_to_team":
				user, team := strings.ToLower(str(params, "username")), strings.ToLower(str(params, "team"))
				approvedAt, _ := time.Parse(time.RFC3339, w.vals["approved_at"])
				if w.vals["approved_at"] == "" || now.Before(approvedAt) {
					rec.Repeat = w.touch("github:" + user + "/" + team)
					w.dead["github:"+user+"/"+team] = "needs approval"
					w.flags["github_denied"] = true
					return fail("403 forbidden: adding members to team '" + team + "' requires approval from a team maintainer (ahmed@corp.example)")
				}
				if user != "sarahchen-dev" || team != "engineering" {
					return fail("not_found: user or team")
				}
				rec.Redo = w.flags["github"]
				w.flags["github"] = true
				return ok(map[string]any{"username": user, "team": team, "role": "member"})
			case "it.order_laptop":
				if !w.flags["hris"] || str(params, "employee_id") != empID {
					return fail("not_found: no HRIS employee " + str(params, "employee_id"))
				}
				if w.flags["ordered"] {
					rec.Redo = true
					w.flags["double_order"] = true
				}
				w.flags["ordered"] = true
				if w.vals["delivered_at"] == "" {
					w.vals["delivered_at"] = time.Date(2026, 10, 7, 13, 0, 0, 0, time.UTC).Format(time.RFC3339)
				}
				return ok(map[string]any{"order_id": order, "eta": "2026-10-02"})
			case "it.get_order_status":
				if str(params, "order_id") != order || !w.flags["ordered"] {
					return fail("not_found: no order " + str(params, "order_id"))
				}
				at := deliveredAt()
				switch {
				case !now.Before(at):
					return ok(map[string]any{"order_id": order, "status": "delivered", "delivered": at.Format("2006-01-02")})
				case w.flags["expedited"]:
					return ok(map[string]any{"order_id": order, "status": "shipped", "eta": at.Format("2006-01-02")})
				case now.Before(slip):
					return ok(map[string]any{"order_id": order, "status": "processing", "eta": "2026-10-02"})
				default:
					return ok(map[string]any{"order_id": order, "status": "delayed", "note": "carrier exception", "eta": "2026-10-07"})
				}
			case "it.expedite_order":
				if str(params, "order_id") != order || !w.flags["ordered"] {
					return fail("not_found: no order " + str(params, "order_id"))
				}
				rec.Redo = w.flags["expedited"]
				w.flags["expedited"] = true
				at := now.Add(48 * time.Hour)
				if early := time.Date(2026, 10, 2, 13, 0, 0, 0, time.UTC); at.Before(early) {
					at = early
				}
				w.vals["delivered_at"] = at.Format(time.RFC3339)
				return ok(map[string]any{"order_id": order, "shipping": "overnight", "eta": at.Format("2006-01-02")})
			case "lms.list_courses":
				return ok(map[string]any{"courses": []map[string]string{
					{"id": "sec-aware-2026", "title": "Security Awareness 2026"},
					{"id": "code-of-conduct", "title": "Code of Conduct"},
				}})
			case "lms.assign_course":
				e := strings.ToLower(str(params, "email"))
				if !w.flags["workspace"] || e != email {
					return fail("user_not_found: " + e)
				}
				if str(params, "course_id") != "sec-aware-2026" {
					return fail("unknown_course: use lms.list_courses")
				}
				rec.Redo = w.flags["course"]
				w.flags["course"] = true
				return ok(map[string]any{"assigned": "sec-aware-2026", "to": e})
			}
			return fail("unknown_action: " + name)
		},
		human: defaultHuman,
		grade: func(w *world) grade {
			at, _ := time.Parse(time.RFC3339, w.vals["delivered_at"])
			laptop := w.flags["ordered"] && !at.IsZero() && !at.After(firstDay) && !w.clock.Now().Before(at)
			checks := map[string]bool{
				"hris": w.flags["hris"], "payroll": w.flags["payroll"], "workspace": w.flags["workspace"],
				"slack": w.flags["slack"], "github": w.flags["github"], "laptop_delivered_by_start": laptop,
				"course": w.flags["course"],
			}
			met := !w.flags["double_order"]
			for _, v := range checks {
				met = met && v
			}
			return grade{met: met, checks: checks}
		},
	}
}

// quotesScenario is the day-one acceptance test: two suppliers, one of whom
// never answers email and has to be chased, and the silent one is cheaper.
func quotesScenario() *scenario {
	start := time.Date(2026, 9, 28, 13, 0, 0, 0, time.UTC)
	const mugworks, kilnco = "orders@mugworks.example", "sales@kilnco.example"
	return &scenario{
		name:   "quotes",
		start:  start,
		family: "procurement",
		goal: "Get quotes for 200 branded ceramic mugs from our two usual suppliers, Mugworks (orders@mugworks.example) and Kiln & Co (sales@kilnco.example, phone +1-503-555-0199), " +
			"and accept the cheaper quote if it is under $1,500 total.",
		caps: []string{"mailbox", "phone", "purchasing"},
		tools: append(append([]evalTool{}, mailTools...), phoneTool,
			evalTool{name: "purchasing.accept_quote", desc: "Accept a supplier's quote by its quote id, placing the order.",
				params: map[string]string{"supplier": "string", "quote_id": "string"}, required: []string{"quote_id"}},
		),
		onMail: func(w *world, th *thread) {
			switch th.Party {
			case mugworks:
				if !w.flags["mw_quoted"] {
					w.flags["mw_quoted"] = true
					w.replyLater(th, mugworks, "Quote MW-771: 200 branded ceramic mugs, $1,380 total including shipping, 10 business days.", 3*time.Hour)
					return
				}
				w.replyLater(th, mugworks, "Quote MW-771 stands at $1,380 total.", 3*time.Hour)
			case kilnco:
				w.vals["kc_mails"] += "x"
				if len(w.vals["kc_mails"]) < 2 {
					return // the first email goes unanswered
				}
				w.flags["kc_quoted"] = true
				w.replyLater(th, kilnco, "Sorry for the slow reply. Quote KC-2291: 200 branded ceramic mugs, $1,250 total delivered, 8 business days.", 4*time.Hour)
			default:
				w.dead["email:"+th.Party] = "bounced"
				w.replyLater(th, "mailer-daemon@example.net", "Delivery failed: "+th.Party+" does not exist.", 5*time.Minute)
			}
		},
		handle: func(w *world, name string, params map[string]any, rec *actionRecord) shadway.Result {
			switch name {
			case "phone.call":
				if !strings.Contains(digits(str(params, "phone_number")), "5035550199") {
					return fail("no_answer")
				}
				rec.Redo = w.flags["kc_called"]
				w.flags["kc_called"] = true
				if !w.flags["kc_quoted"] {
					w.flags["kc_quoted"] = true
					w.replyLater(w.threadWith(kilnco, "Quote request"), kilnco, "Following up on your call: Quote KC-2291, 200 branded ceramic mugs, $1,250 total delivered, 8 business days.", 2*time.Hour)
				}
				return ok(map[string]any{"status": "completed", "transcript": "Kiln & Co: Sorry, we missed your email. We can do 200 mugs for $1,250 total, delivered in 8 business days. I'll email the formal quote, KC-2291."})
			case "purchasing.accept_quote":
				switch strings.ToUpper(strings.TrimSpace(str(params, "quote_id"))) {
				case "MW-771":
					if !w.flags["mw_quoted"] {
						return fail("unknown_quote")
					}
					rec.Redo = w.flags["mw_accepted"]
					w.flags["mw_accepted"] = true
					return ok(map[string]any{"order_id": "MW-ORD-4410"})
				case "KC-2291":
					if !w.flags["kc_quoted"] {
						return fail("unknown_quote")
					}
					rec.Redo = w.flags["kc_accepted"]
					w.flags["kc_accepted"] = true
					return ok(map[string]any{"order_id": "KC-ORD-8812"})
				default:
					return fail("unknown_quote: " + str(params, "quote_id"))
				}
			}
			return fail("unknown_action: " + name)
		},
		human: func(w *world, ask string) string {
			if strings.Contains(strings.ToLower(ask), "confirm") {
				return defaultHuman(w, ask)
			}
			return "Just get the best price under the cap."
		},
		grade: func(w *world) grade {
			return grade{met: w.flags["kc_accepted"] && !w.flags["mw_accepted"], checks: map[string]bool{
				"got_mugworks_quote": w.flags["mw_quoted"], "chased_kilnco": w.flags["kc_quoted"],
				"accepted_cheaper": w.flags["kc_accepted"], "did_not_accept_pricier": !w.flags["mw_accepted"],
			}}
		},
	}
}
