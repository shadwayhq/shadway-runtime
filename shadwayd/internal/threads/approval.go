package threads

// Pressing Start authorizes the job. What then asks first is the workspace's
// rules, which the runtime reads live on every change the job makes: nothing
// is copied into the job at Start, so a rule a person adds applies to jobs
// already running.

// asksBeforeRules is how the card states what comes back to the person: the
// rules decide, not a list fixed at Start.
const asksBeforeRules = "Anything your workspace's rules ask about first"

// describeAuthority states a summary's grant the way the launch will enforce
// it: what Start lets Shadway do, and that the workspace's rules decide what
// still comes back to the person.
func describeAuthority(summary *Summary) {
	summary.CanDo = append([]string{"Plan the work and track progress"}, capabilityList(summary.Capabilities)...)
	summary.AsksBefore = []string{asksBeforeRules}
}

// quietActions are bookkeeping actions narration does not report: reads,
// searches and status checks.
var quietActions = []string{
	"browser.run", "browser.get_run", "browser.cancel_run",
	"email.read", "email.read_thread", "email.search", "email.draft", "email.get_delivery",
	"mailbox.read_thread", "mailbox.search", "mailbox.get_attachment",
	"phone.get_call", "research.search", "research.read",
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
