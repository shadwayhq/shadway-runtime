package ontology

import (
	"fmt"

	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
)

// The mandate status matrix. Status is server-owned: a client moves a mandate by
// issuing a command (pause, resume, cancel), never by assigning a status, and the
// running task moves it by reaching a lifecycle point. This file is the single
// pure definition of both — which commands are legal from which status, and which
// public status a runtime lifecycle event implies — so the service and the runtime
// adapter can never disagree about what a mandate is doing.

// Command is a client-issued lifecycle request against a mandate.
type Command string

const (
	// CommandPause asks the run to stop at its next durable boundary. It does not
	// move the status itself — it sets the pause request the task honors — so it is
	// legal only while the task is live enough to reach that boundary.
	CommandPause Command = "pause"
	// CommandResume starts a fresh run of a paused mandate.
	CommandResume Command = "resume"
	// CommandCancel ends a mandate for good. Legal from any non-terminal status.
	CommandCancel Command = "cancel"
)

// IsTerminal reports whether a status is an end state — no command and no runtime
// event moves a mandate out of it.
func IsTerminal(s gen.MandateStatus) bool {
	switch s {
	case gen.MandateStatusCompleted, gen.MandateStatusFailed,
		gen.MandateStatusExpired, gen.MandateStatusCanceled:
		return true
	}
	return false
}

// CheckCommand reports whether cmd is legal from the current status, returning an
// [*Error] with CodeInvalidState when it is not — the service's 409. The rules:
//
//   - pause: only while the task is live and can reach a boundary — working,
//     waiting_external, or needs_approval.
//   - resume: only from paused (a resume starts a new run).
//   - cancel: from any non-terminal status.
//
// A command against a terminal mandate is always illegal; there is nothing left to
// act on.
func CheckCommand(s gen.MandateStatus, cmd Command) error {
	deny := func() error {
		return &Error{
			Code: CodeInvalidState,
			Msg:  fmt.Sprintf("cannot %s a mandate that is %s", cmd, s),
		}
	}
	switch cmd {
	case CommandPause:
		switch s {
		case gen.MandateStatusWorking, gen.MandateStatusWaitingExternal, gen.MandateStatusNeedsApproval:
			return nil
		}
		return deny()
	case CommandResume:
		if s == gen.MandateStatusPaused {
			return nil
		}
		return deny()
	case CommandCancel:
		if IsTerminal(s) {
			return deny()
		}
		return nil
	}
	return &Error{Code: CodeInvalidRequest, Msg: fmt.Sprintf("unknown command %q", cmd)}
}

// DeriveWakeStatus maps a runtime [agent.WakeObserver] event to the public status
// it implies, and whether the event changes status at all (ok is false for an
// event that carries no status meaning). It is how the runtime adapter turns the
// loop's lifecycle into the mandate.status_changed stream:
//
//   - a wake starting → working
//   - a park on a timed sleep, an awaited event, or a platform-admission wait →
//     waiting_external
//   - a park on requested human input → needs_approval
//   - a finish → the terminal status the run reached, or paused when it timed out
//     waiting for a human (a paused mandate is resumable, not terminal)
//
// The manual-vs-system distinction on a pause, and the approval-requested status
// the Notifier raises, are context this event does not carry; the adapter supplies
// them. This function owns only what a WakeEvent alone determines.
func DeriveWakeStatus(ev agent.WakeEvent) (gen.MandateStatus, bool) {
	switch ev.Kind {
	case agent.WakeStarted:
		return gen.MandateStatusWorking, true
	case agent.WakeParked:
		switch ev.Park {
		case agent.ParkSleep, agent.ParkAwait, agent.ParkAdmission:
			return gen.MandateStatusWaitingExternal, true
		case agent.ParkInput:
			return gen.MandateStatusNeedsApproval, true
		}
		return "", false
	case agent.WakeFinished:
		return terminalStatus(ev.Status)
	}
	return "", false
}

// terminalStatus maps a run's final [agent.Status] to the public terminal status.
// StatusPaused is not terminal publicly — a paused mandate resumes — so it maps to
// paused; every other resting status is an end state.
func terminalStatus(s agent.Status) (gen.MandateStatus, bool) {
	switch s {
	case agent.StatusDone:
		return gen.MandateStatusCompleted, true
	case agent.StatusFailed:
		return gen.MandateStatusFailed, true
	case agent.StatusExpired:
		return gen.MandateStatusExpired, true
	case agent.StatusCanceled:
		return gen.MandateStatusCanceled, true
	case agent.StatusPaused:
		return gen.MandateStatusPaused, true
	}
	return "", false
}
