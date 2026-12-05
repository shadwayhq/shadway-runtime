package agent

import (
	"slices"
	"strconv"
	"strings"

	"github.com/shadwayhq/shadway-runtime"
)

// reduce folds one recorded event into the runtime-owned working set. It runs
// in the workflow body, after the event is appended to history and before the
// state save that rides the same record, so it must be a pure function of the
// state and the event: no clock, no IO, no map iteration.
//
// Only runtime-measured outcomes reach the attempts: what the gateway decided,
// what the channel returned, what reconciliation found. Nothing the model said
// about an action changes it.
func reduce(st *State, ev Event) {
	switch ev.EffectiveKind() {
	case EventActionExecuted, EventActionDenied, EventOperationOpened:
		if ev.Action.Name == "" {
			return
		}
		recordAttempt(st, ev)
		rememberWrite(st, ev)
	case EventActionReconciled:
		if ev.Observation != nil {
			recordEffect(st, ev)
		}
	}
}

func recordAttempt(st *State, ev Event) {
	at := Attempt{
		ItemID:           st.Plan.ActiveID,
		Action:           ev.Action.Name,
		Fingerprint:      Fingerprint(ev.Action),
		Target:           attemptTarget(ev.Action),
		Read:             ev.Action.Effect == shadway.EffectRead,
		ExecutionEventID: ev.ID,
		MandateVersion:   ev.Decision.MandateVersion,
		Wake:             ev.Wake,
		Count:            1,
	}
	switch {
	case ev.Result != nil && ev.Result.OK:
		at.Transport = TransportOK
	case ev.Result != nil:
		at.Transport = TransportFailed
		at.Error = ev.Result.Err
	case ev.Decision.Verdict == shadway.Deny:
		at.Transport = TransportDenied
		at.Error = "denied: " + ev.Decision.Reason
	default:
		// A pause that ended without executing: the person declined, or never
		// answered. Neither says anything about whether a retry could work.
		at.Transport = TransportDeclined
		at.Error = ev.Note
	}
	at.Error = clipRunes(at.Error, maxAttemptErrRunes)
	if cond, ok := recoveryCondition(ev.Decision, ev.Result, nil); ok {
		at.RetryClass = cond
	} else if at.Transport == TransportDenied && ev.Decision.RetryAt.IsZero() && isPolicyDenial(ev.Decision.Reason) {
		at.RetryClass = retryPolicyDenial
	}

	// Fold a repeat of the same attempt with the same outcome into one line, so
	// ten identical status polls cost one entry, not ten. The newest execution
	// becomes the citable one.
	for i := len(st.Attempts) - 1; i >= 0; i-- {
		prev := &st.Attempts[i]
		if prev.Fingerprint == at.Fingerprint && prev.Transport == at.Transport && prev.Effect == "" &&
			prev.ItemID == at.ItemID && prev.Error == at.Error {
			prev.Count++
			prev.LastWake = at.Wake
			prev.ExecutionEventID = at.ExecutionEventID
			prev.RetryClass = at.RetryClass
			prev.MandateVersion = at.MandateVersion
			return
		}
	}
	st.AttemptSeq++
	at.ID = "a" + strconv.Itoa(st.AttemptSeq)
	st.Attempts = append(st.Attempts, at)
	compactAttempts(st)
}

// maxWrites bounds State.Writes. A job that has made this many distinct
// writes forgets its oldest; an identical repeat that far apart is rare, and
// the bound keeps the state a model run loads small.
const maxWrites = 128

// WriteRecord is one write that went through: the digest of its exact params
// and the attempt that made it.
type WriteRecord struct {
	Digest    string `json:"digest"`
	AttemptID string `json:"attempt_id"`
}

// rememberWrite records a write the channel carried out (or an operation it
// opened). Reads are free to repeat and are not kept.
func rememberWrite(st *State, ev Event) {
	if ev.Action.Effect == shadway.EffectRead || ev.Result == nil || !ev.Result.OK {
		return
	}
	var id string
	for i := len(st.Attempts) - 1; i >= 0; i-- {
		if st.Attempts[i].ExecutionEventID == ev.ID {
			id = st.Attempts[i].ID
			break
		}
	}
	if id == "" {
		return
	}
	digest := exactDigest(ev.Action)
	st.Writes = slices.DeleteFunc(st.Writes, func(w WriteRecord) bool { return w.Digest == digest })
	st.Writes = append(st.Writes, WriteRecord{Digest: digest, AttemptID: id})
	if over := len(st.Writes) - maxWrites; over > 0 {
		st.Writes = st.Writes[over:]
	}
}

// duplicateWrite reports the attempt an identical write already went through
// as, if any. Identical means the same action with exactly the same params,
// not the capability's repeat identity: a second reminder to the same address
// says something new and may go, while a second laptop order for the same
// employee, word for word, is the job losing track of what it did. A write
// reconciliation later refuted did not happen, so repeating it is allowed.
func duplicateWrite(st State, action shadway.Action) (Attempt, bool) {
	if action.Effect == shadway.EffectRead {
		return Attempt{}, false
	}
	digest := exactDigest(action)
	for _, w := range st.Writes {
		if w.Digest != digest {
			continue
		}
		for _, at := range st.Attempts {
			if at.ID != w.AttemptID {
				continue
			}
			switch {
			case at.Read, at.Effect == EffectRefuted:
				// It only looked, or it did not happen.
				return Attempt{}, false
			case at.OperationID != "" && at.Effect != EffectConfirmed:
				// The operation it opened finished without completing; trying
				// again is the point.
				return Attempt{}, false
			}
			return at, true
		}
		// The attempt was compacted away; the write record still proves it went
		// through.
		return Attempt{ID: w.AttemptID, Action: action.Name}, true
	}
	return Attempt{}, false
}

// isPolicyDenial reports whether a denial is the mandate's structural refusal,
// as opposed to a limit that resets (spend, action caps) or a runtime cap that
// frees up (open operations).
func isPolicyDenial(reason string) bool {
	switch reason {
	case "matched_deny", "matched_prohibition", "no_matching_allow", "no_capability":
		return true
	default:
		return false
	}
}

// recordEffect attaches reconciliation's judgment to the attempt it judged. The
// transport result stays as the channel reported it; the two answer different
// questions ("did the call go through" and "did the thing happen") and both
// are kept.
func recordEffect(st *State, ev Event) {
	execID := strings.TrimSuffix(ev.ID, "reconciliation") + "execution"
	effect := EffectUnknown
	switch ev.Observation.Status {
	case shadway.ObservationConfirmed:
		effect = EffectConfirmed
	case shadway.ObservationRefuted:
		effect = EffectRefuted
	}
	for i := len(st.Attempts) - 1; i >= 0; i-- {
		at := &st.Attempts[i]
		if at.ExecutionEventID != execID {
			continue
		}
		if at.Count > 1 {
			// The fold grouped earlier executions that were never judged. Split
			// this one off so the judgment attaches to exactly one execution.
			at.Count--
			judged := *at
			st.AttemptSeq++
			judged.ID = "a" + strconv.Itoa(st.AttemptSeq)
			judged.Count = 1
			st.Attempts = append(st.Attempts, judged)
			at = &st.Attempts[len(st.Attempts)-1]
		}
		at.ReconciliationEventID = ev.ID
		at.Effect = effect
		if effect == EffectRefuted {
			at.RetryClass = shadway.RecoveryVerificationRefute
		}
		return
	}
}

// compactAttempts keeps the attempt log bounded without ever dropping a
// failure: the oldest successful attempts on closed items go first, since the
// item's summary already carries what they achieved.
func compactAttempts(st *State) {
	for len(st.Attempts) > maxAttempts {
		drop := -1
		for i, at := range st.Attempts {
			if !at.failed() && at.ItemID != "" && st.Plan.terminal(at.ItemID) {
				drop = i
				break
			}
		}
		if drop < 0 {
			for i, at := range st.Attempts {
				if !at.failed() {
					drop = i
					break
				}
			}
		}
		if drop < 0 {
			return
		}
		st.Attempts = append(st.Attempts[:drop], st.Attempts[drop+1:]...)
	}
}

// repeatBlocked reports the earlier attempt that proves this action cannot
// succeed, if any. The capability's repeat identity decides what "the same"
// means; the attempt's retry class decides whether the earlier failure is
// about the attempt itself (a permanent failure, a refuted effect, a policy
// denial under this mandate version) or about the moment (a rate limit, an
// unanswered approval), which never blocks.
func repeatBlocked(st State, action shadway.Action, mandateVersion int) (Attempt, bool) {
	fp := Fingerprint(action)
	for i := len(st.Attempts) - 1; i >= 0; i-- {
		at := st.Attempts[i]
		if at.Fingerprint != fp {
			continue
		}
		if at.Transport == TransportOK && at.Effect != EffectRefuted {
			// The newest record of this attempt succeeded; whatever failed before
			// it no longer speaks for it.
			return Attempt{}, false
		}
		if at.blocksRepeat(mandateVersion) && !progressedSince(st, at) {
			return at, true
		}
	}
	return Attempt{}, false
}

// progressedSince reports whether task state has changed since an attempt
// last failed. A failure is permanent only for the world it failed in: the 403
// that needed a maintainer's approval is worth retrying once the approval
// reply arrives, and progress (an answered wait, a new verified fact, the
// person's input) is how the runtime knows the world moved.
func progressedSince(st State, at Attempt) bool {
	return st.Progress.LastProgressWake > max(at.Wake, at.LastWake)
}

// nextWake is the first wake number a run of this state may use: zero for a
// fresh task, one past the last recorded wake for a resumed or reopened one.
// Pure over State, so a replayed run computes the same base.
func nextWake(st *State) int {
	if len(st.History) == 0 && len(st.Attempts) == 0 {
		return 0
	}
	last := st.Progress.LastProgressWake
	for _, ev := range st.History {
		last = max(last, ev.Wake)
	}
	for _, at := range st.Attempts {
		last = max(last, at.Wake, at.LastWake)
	}
	for _, it := range st.Plan.Items {
		last = max(last, it.OpenedWake, it.StartedWake, it.ClosedWake)
	}
	return last + 1
}
