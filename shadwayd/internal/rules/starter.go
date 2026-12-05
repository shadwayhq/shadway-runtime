package rules

import "github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"

// Starter are the rules a workspace has until it edits its own: ask the job
// owner before Shadway first contacts someone outside, agrees to anything,
// shares anything outside or pays anything; never delete; never call at
// night in the person's time zone. Their ids derive from the workspace and
// mode, so they read the same every time and become the workspace's own rows,
// unchanged, the first time it edits a rule.
func Starter(orgID, mode string) []Rule {
	owner := func() *Answerer { return &Answerer{Kind: AnswererJobOwner} }
	id := func(key string) string { return ids.Derived("rul", "starter:"+orgID+":"+mode+":"+key, 0) }
	return []Rule{
		{
			ID: id("first_contact"), Outcome: Ask, Activities: []Activity{Contact},
			Conditions: Conditions{Reaching: &Reaching{Outside: true, FirstTime: true}}, Answerer: owner(),
		},
		{ID: id("agree"), Outcome: Ask, Activities: []Activity{Agree}, Answerer: owner()},
		{
			ID: id("share_outside"), Outcome: Ask, Activities: []Activity{Share},
			Conditions: Conditions{Reaching: &Reaching{Outside: true}}, Answerer: owner(),
		},
		{ID: id("pay"), Outcome: Ask, Activities: []Activity{Pay}, Answerer: owner()},
		{
			ID: id("delete"), Outcome: Never, Activities: []Activity{Delete}, Instead: InsteadSkip,
			Note: "Archive it instead where the app allows it, and tell the job owner.",
		},
		{
			ID: id("call_hours"), Outcome: Never, Activities: []Activity{Call}, Instead: InsteadWait,
			Conditions: Conditions{Outside: &Hours{Of: HoursOfNow, StartMinute: 8 * 60, EndMinute: 20 * 60}},
		},
	}
}
