package ontology_test

import (
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
)

// allStatuses is every public mandate status, so the command table is asserted
// exhaustively — a status added to the contract without a rule here fails loudly.
var allStatuses = []gen.MandateStatus{
	gen.MandateStatusCreated,
	gen.MandateStatusWorking,
	gen.MandateStatusWaitingExternal,
	gen.MandateStatusNeedsApproval,
	gen.MandateStatusPaused,
	gen.MandateStatusCompleted,
	gen.MandateStatusFailed,
	gen.MandateStatusExpired,
	gen.MandateStatusCanceled,
}

func TestIsTerminal(t *testing.T) {
	terminal := map[gen.MandateStatus]bool{
		gen.MandateStatusCompleted: true,
		gen.MandateStatusFailed:    true,
		gen.MandateStatusExpired:   true,
		gen.MandateStatusCanceled:  true,
	}
	for _, s := range allStatuses {
		if got := ontology.IsTerminal(s); got != terminal[s] {
			t.Errorf("IsTerminal(%s) = %v, want %v", s, got, terminal[s])
		}
	}
}

// TestCommandTable pins every (status, command) pair. The legal cells are the
// whole contract of what a client may do to a mandate.
func TestCommandTable(t *testing.T) {
	legal := map[gen.MandateStatus]map[ontology.Command]bool{
		gen.MandateStatusCreated:         {ontology.CommandCancel: true},
		gen.MandateStatusWorking:         {ontology.CommandPause: true, ontology.CommandCancel: true},
		gen.MandateStatusWaitingExternal: {ontology.CommandPause: true, ontology.CommandCancel: true},
		gen.MandateStatusNeedsApproval:   {ontology.CommandPause: true, ontology.CommandCancel: true},
		gen.MandateStatusPaused:          {ontology.CommandResume: true, ontology.CommandCancel: true},
		gen.MandateStatusCompleted:       {},
		gen.MandateStatusFailed:          {},
		gen.MandateStatusExpired:         {},
		gen.MandateStatusCanceled:        {},
	}
	commands := []ontology.Command{ontology.CommandPause, ontology.CommandResume, ontology.CommandCancel}
	for _, s := range allStatuses {
		for _, cmd := range commands {
			err := ontology.CheckCommand(s, cmd)
			wantLegal := legal[s][cmd]
			if wantLegal && err != nil {
				t.Errorf("CheckCommand(%s, %s) = %v, want legal", s, cmd, err)
			}
			if !wantLegal {
				var oe *ontology.Error
				if !errors.As(err, &oe) || oe.Code != ontology.CodeInvalidState {
					t.Errorf("CheckCommand(%s, %s) = %v, want invalid_state", s, cmd, err)
				}
			}
		}
	}
}

func TestCheckUnknownCommand(t *testing.T) {
	err := ontology.CheckCommand(gen.MandateStatusWorking, ontology.Command("teleport"))
	var oe *ontology.Error
	if !errors.As(err, &oe) || oe.Code != ontology.CodeInvalidRequest {
		t.Errorf("unknown command = %v, want invalid_request", err)
	}
}

func TestDeriveWakeStatus(t *testing.T) {
	cases := []struct {
		name string
		ev   agent.WakeEvent
		want gen.MandateStatus
		ok   bool
	}{
		{"started", agent.WakeEvent{Kind: agent.WakeStarted}, gen.MandateStatusWorking, true},
		{"park sleep", agent.WakeEvent{Kind: agent.WakeParked, Park: agent.ParkSleep}, gen.MandateStatusWaitingExternal, true},
		{"park await", agent.WakeEvent{Kind: agent.WakeParked, Park: agent.ParkAwait}, gen.MandateStatusWaitingExternal, true},
		{"park input", agent.WakeEvent{Kind: agent.WakeParked, Park: agent.ParkInput}, gen.MandateStatusNeedsApproval, true},
		{"finish done", agent.WakeEvent{Kind: agent.WakeFinished, Status: agent.StatusDone}, gen.MandateStatusCompleted, true},
		{"finish failed", agent.WakeEvent{Kind: agent.WakeFinished, Status: agent.StatusFailed}, gen.MandateStatusFailed, true},
		{"finish expired", agent.WakeEvent{Kind: agent.WakeFinished, Status: agent.StatusExpired}, gen.MandateStatusExpired, true},
		{"finish canceled", agent.WakeEvent{Kind: agent.WakeFinished, Status: agent.StatusCanceled}, gen.MandateStatusCanceled, true},
		{"finish paused is not terminal", agent.WakeEvent{Kind: agent.WakeFinished, Status: agent.StatusPaused}, gen.MandateStatusPaused, true},
		{"finish running is meaningless", agent.WakeEvent{Kind: agent.WakeFinished, Status: agent.StatusRunning}, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ontology.DeriveWakeStatus(tc.ev)
			if got != tc.want || ok != tc.ok {
				t.Errorf("DeriveWakeStatus = (%q, %v), want (%q, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}
