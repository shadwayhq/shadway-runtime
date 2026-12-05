package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// The planner-level stall governor. The browser operation already stops a run
// whose pages stop changing (browserbind/progress.go); this is the same idea for
// every capability. It measures progress as a change in TASK STATE, never as
// activity: four different successful searches that teach the task nothing are
// a stall, while one reply that satisfies a wait is progress. MAST finds step
// repetition the single largest cause of agent failure, and Magentic-One's
// stall counter (replan past two) is the pattern; here the runtime measures the
// counter instead of asking the model whether it is making progress.

// GuardMode decides whether the working-set guards (the stall governor, the
// repeat block, the evidence-backed finish) run, and whether they enforce or
// only warn. The zero value leaves them off, so an embedder's loop behaves
// exactly as before; a host turns on warn first, so each guard runs against
// real traffic and reports what it would have done before it is trusted to
// stop anything.
type GuardMode string

const (
	// GuardOff disables the guards: no notices, no loop notes, no blocking.
	GuardOff GuardMode = ""
	// GuardWarn notices and records what a guard would have blocked, and blocks
	// nothing. The pre-guard behavior is unchanged.
	GuardWarn GuardMode = "warn"
	// GuardEnforce blocks.
	GuardEnforce GuardMode = "enforce"
)

// Stall thresholds, in planning wakes without progress.
const (
	DefaultStallWarnAfter  = 3
	DefaultStallPauseAfter = 6
	DefaultStallAskAfter   = 30
	// DefaultMaxRejectedFinishes is how many refused finishes a run gets before
	// the loop stops arguing with the model and asks the person.
	DefaultMaxRejectedFinishes = 2
)

// progressDigest hashes the parts of state whose change means the task moved:
// closed items, verified facts, satisfied waits, commitments, blocker changes,
// and operation phases. Activity is deliberately absent: attempts, reads, and
// notes change every wake whether or not anything was learned.
func progressDigest(st State) string {
	var b strings.Builder
	for _, it := range st.Plan.Items {
		switch it.Status {
		case WorkDone:
			if it.Closure != ClosureUnconfirmed {
				fmt.Fprintf(&b, "item:%s:%s\n", it.ID, it.Closure)
			}
		case WorkDropped:
			fmt.Fprintf(&b, "item:%s:dropped\n", it.ID)
		case WorkBlocked:
			fmt.Fprintf(&b, "blocked:%s\n", it.ID)
		}
	}
	for _, f := range st.World.Facts {
		if f.Status == FactVerified {
			fmt.Fprintf(&b, "fact:%s=%v@%d\n", f.Key, f.Value, f.ObservedAt.Unix())
		}
	}
	for _, c := range st.Continuations {
		if c.Status == ContinuationSatisfied {
			fmt.Fprintf(&b, "wait:%s\n", c.ID)
		}
	}
	for _, c := range st.Commitments {
		fmt.Fprintf(&b, "commitment:%s:%s\n", c.ID, c.Status)
	}
	for _, s := range st.OperationSnapshots {
		fmt.Fprintf(&b, "op:%s:%s:%s:%d\n", s.ID, s.Status, s.Phase, len(s.Facts))
	}
	for _, at := range st.Attempts {
		if at.Effect == EffectConfirmed {
			fmt.Fprintf(&b, "effect:%s\n", at.ID)
		}
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:12])
}

// stallVerdict is what the governor decided for one wake.
type stallVerdict int

const (
	stallNone stallVerdict = iota
	stallWarn
	stallPause
)

// assessProgress updates the stall counter for a wake that just planned and
// acted. A wake counts toward a stall only when it chose to keep going
// (continue) and nothing in task state changed; a wake that parks to wait for
// a reply or a date is waiting, not spinning, and neither advances nor resets
// the count. input marks a wake the person just answered, which is progress by
// definition.
func assessProgress(st *State, next DirectiveKind, wake int, input bool, warnAfter, pauseAfter int) stallVerdict {
	digest := progressDigest(*st)
	if digest != st.Progress.Digest || input {
		st.Progress.Digest = digest
		st.Progress.StallWakes = 0
		st.Progress.LastProgressWake = wake
		return stallNone
	}
	switch next {
	case DirectiveContinue, "":
	default:
		return stallNone
	}
	st.Progress.StallWakes++
	switch {
	case st.Progress.StallWakes >= pauseAfter:
		return stallPause
	case st.Progress.StallWakes >= warnAfter:
		return stallWarn
	default:
		return stallNone
	}
}

// stallDiagnostic names what the task is stuck on, for the notice and for the
// question put to the person: the active item and its most recent attempts.
func stallDiagnostic(st State) string {
	var b strings.Builder
	fmt.Fprintf(&b, "no progress in %d turns", st.Progress.StallWakes)
	if it, ok := st.Plan.itemOf(st.Plan.ActiveID); ok {
		fmt.Fprintf(&b, " on %s (%s)", it.ID, it.Title)
	}
	var recent []string
	for i := len(st.Attempts) - 1; i >= 0 && len(recent) < 3; i-- {
		at := st.Attempts[i]
		line := at.Action
		if at.Target != "" {
			line += " " + at.Target
		}
		line += " → " + string(at.Transport)
		if at.Error != "" {
			line += " (" + clipRunes(at.Error, 80) + ")"
		}
		recent = append(recent, line)
	}
	if len(recent) > 0 {
		b.WriteString("; last tried: " + strings.Join(recent, "; "))
	}
	return b.String()
}
