package agent

// CheckSufficiency reports whether an action's cited basis meets its execution
// requirements: at least MinBasis of the cited assertions hold a status of at
// least MinStatus. It is pure. Extra weakly-supported citations are allowed —
// what matters is that enough strong ones back the action — so an action can
// name context freely as long as the load-bearing claims are established enough.
//
// The reason is a stable, machine-greppable string for the ledger and the
// planner, never prose: "insufficient_basis" when too few citations qualify.
func CheckSufficiency(req ExecutionRequirements, basis []Assertion) (bool, string) {
	if req.MinBasis == 0 && req.MinStatus == "" {
		return true, ""
	}
	qualifying := 0
	for _, a := range basis {
		if statusMeets(a.Status, req.MinStatus) {
			qualifying++
		}
	}
	if qualifying < req.MinBasis {
		return false, "insufficient_basis"
	}
	return true, ""
}

// statusConfidence ranks the positive confidence ladder. The failing statuses
// (disputed, contradicted, unsupported, stale) are deliberately absent, so they
// rank zero and meet no positive floor: a contradicted assertion can never
// satisfy a MinStatus requirement, however many of them an action cites.
var statusConfidence = map[EpistemicStatus]int{
	StatusEstablished:  4,
	StatusCorroborated: 3,
	StatusPlausible:    2,
	StatusUncertain:    1,
}

// statusMeets reports whether have is at least as strong as min. An empty min
// is no requirement.
func statusMeets(have, min EpistemicStatus) bool {
	if min == "" {
		return true
	}
	return statusConfidence[have] >= statusConfidence[min]
}
