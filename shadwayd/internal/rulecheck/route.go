package rulecheck

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/rules"
)

// Bounds on when a rule's backup is asked. Halfway to when the answer is
// needed gives the first answerer most of the time and the backup enough to
// act; without a due date the backup is asked after defaultBackupAfter.
const (
	minBackupAfter     = 15 * time.Minute
	maxBackupAfter     = 24 * time.Hour
	defaultBackupAfter = 4 * time.Hour
)

// Route turns an asking rule into who answers the question it raises. owner
// is the user id of the person who started the job; due, when set, is when
// the answer is needed by. A question still open at due is dropped and the
// change is skipped, since an answer after it can no longer be acted on;
// silence never approves. Route reports false when the rule's answerer is the
// job owner and the job has none (it was started with an API key): the
// question is then open to anyone in the workspace.
func Route(r rules.Rule, owner string, due *time.Time, now time.Time) (shadway.ApprovalRoute, bool) {
	if r.Answerer == nil {
		return shadway.ApprovalRoute{}, false
	}
	assignee, ok := assigneeOf(*r.Answerer, owner)
	if !ok {
		return shadway.ApprovalRoute{}, false
	}
	route := shadway.ApprovalRoute{Assignee: assignee}
	var left time.Duration
	if due != nil && due.After(now) {
		left = due.Sub(now)
		route.Timeout = min(max(left, shadway.MinApprovalTimeout), shadway.MaxApprovalTimeout)
		route.OnTimeout = shadway.OnTimeoutSkip
	}
	if r.Backup != nil {
		backup, ok := assigneeOf(*r.Backup, owner)
		if ok && backup != assignee {
			after := defaultBackupAfter
			if left > 0 {
				after = min(max(left/2, minBackupAfter), maxBackupAfter)
			}
			if route.Timeout > 0 && after >= route.Timeout {
				after = route.Timeout / 2
			}
			if after > 0 {
				route.Backup, route.NotifyAfter = &backup, after
			}
		}
	}
	return route, true
}

func assigneeOf(a rules.Answerer, owner string) (shadway.Assignee, bool) {
	switch a.Kind {
	case rules.AnswererPerson:
		return shadway.Assignee{Kind: shadway.AssigneePerson, Ref: a.Ref}, true
	case rules.AnswererTeam:
		return shadway.Assignee{Kind: shadway.AssigneeRole, Ref: a.Ref}, true
	case rules.AnswererJobOwner:
		if owner == "" {
			return shadway.Assignee{}, false
		}
		return shadway.Assignee{Kind: shadway.AssigneePerson, Ref: owner}, true
	}
	return shadway.Assignee{}, false
}

// Remember records addresses Shadway is about to contact without asking, so
// later rules about first contact treat them as known.
func (c *Checker) Remember(ctx context.Context, orgID, mode string, addresses []string) error {
	if len(addresses) == 0 {
		return nil
	}
	return c.store.RememberContacts(ctx, orgID, mode, addresses)
}

// BuiltIn describes one of Shadway's own actions (or an effect inside one,
// named "phone.call/commit") for the rules: a commitment agrees, a send is a
// message, a call is a call, anything else is a change. audience is who it
// reaches.
func BuiltIn(name string, audience []string) *rules.Effect {
	base, step, _ := strings.Cut(name, "/")
	app, _, _ := strings.Cut(base, ".")
	e := &rules.Effect{App: app, Addresses: slices.Clone(audience)}
	switch {
	case step == "commit":
		e.Activities = []rules.Activity{rules.Agree}
	case slices.Contains(MessageActions, base):
		e.Activities = []rules.Activity{rules.Message}
	case base == CallAction:
		e.Activities = []rules.Activity{rules.Call}
	default:
		e.Activities = []rules.Activity{rules.Change}
	}
	return e
}

// MessageActions are Shadway's own actions that send a message, and
// CallAction the one that places a call.
var MessageActions = []string{"email.send", "email.reply", "mailbox.send", "mailbox.reply", "sms.send", "sms.reply"}

const CallAction = "phone.call"
