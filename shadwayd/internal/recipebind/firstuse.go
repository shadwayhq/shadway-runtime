package recipebind

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/recipe"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ConnectionChecker proves a connection works and holds the permissions its
// app needs, without changing anything in the app.
type ConnectionChecker interface {
	CheckConnection(ctx context.Context, orgID, mode, connectionID string) (ok bool, message string, err error)
}

const (
	// checkLease is how long a first-use check may run before another firing
	// takes it over; the check makes a few reads, so this is generous.
	checkLease = 2 * time.Minute
	// checkRetry is how long a failed check blocks the revision before it
	// may be tried again, for instance after someone reconnects an app.
	checkRetry = 5 * time.Minute
	// checkWait is how long a firing waits for another firing's check.
	checkWait = 30 * time.Second
)

// firstUse makes sure a revision that writes has passed its first-use checks
// before this firing takes any step. The checks run once per revision, not
// once per job: the first firing claims them and the others wait. Nothing is
// written while a check is pending or after it failed.
func (l *liveIO) firstUse(ctx context.Context, g recipe.Graph) *halt {
	if !writes(g) {
		return nil
	}
	store, rev := l.d.store, l.firing.CapabilityRevisionID
	cur, err := store.RevisionCheck(ctx, rev)
	switch {
	case err == nil && cur.Status == storage.CheckPassed:
		return nil
	case err != nil && !errors.Is(err, storage.ErrNotFound):
		return ioHalt(err)
	}
	now := l.now()
	cur, claimed, err := store.ClaimRevisionCheck(ctx, rev, l.firing.OrgID, l.firing.Mode, l.h.Op().ID, now, now.Add(checkLease))
	if err != nil {
		return ioHalt(err)
	}
	if !claimed {
		switch cur.Status {
		case storage.CheckPassed:
			return nil
		case storage.CheckFailed:
			return failf(recipe.Code(cur.Code), "%s", cur.Message)
		}
		if err := l.h.Progress(ctx, "Waiting for this action's first-use checks, which another job is running."); err != nil {
			return ioHalt(err)
		}
		return l.deferUntil(ctx, now.Add(checkWait))
	}
	code, msg := l.runChecks(ctx, appsOf(g))
	out := storage.RevisionCheckOutcome{Passed: code == ""}
	if !out.Passed {
		retry := l.now().Add(checkRetry)
		out.Code, out.Message, out.RetryAfter = string(code), msg, &retry
	}
	if _, err := store.FinishRevisionCheck(ctx, rev, l.h.Op().ID, l.now(), out); errors.Is(err, storage.ErrNotFound) {
		// The claim outlived its lease and another firing took it over; its
		// result is the one that counts.
		return l.deferUntil(ctx, l.now().Add(checkWait))
	} else if err != nil {
		return ioHalt(err)
	}
	if !out.Passed {
		return failf(code, "%s", msg)
	}
	return nil
}

// runChecks opens every connection the revision uses and checks it, reading
// only. It returns the first failure.
func (l *liveIO) runChecks(ctx context.Context, apps []appUse) (recipe.Code, string) {
	if len(apps) > 0 && (l.d.connectors == nil || l.d.connections == nil) {
		return recipe.CodeNotConfigured, "Before its first change, this action needs connected apps, which are not set up on this deployment."
	}
	for _, app := range apps {
		if _, ok := l.d.connectors.Get(app.connector); !ok {
			return recipe.CodeNotConfigured, fmt.Sprintf("Before its first change, this action needs %s, which is not available on this deployment.", app.connector)
		}
		conn, err := l.d.connections.Open(ctx, ConnectionRequest{
			OrgID: l.firing.OrgID, Mode: l.firing.Mode, ConnectorID: app.connector, Connection: app.connection,
		})
		if err != nil {
			return codeOr(err, recipe.CodeUnavailable), fmt.Sprintf("Before its first change, this action checked %s: %v", app.connector, err)
		}
		if l.d.checker == nil {
			continue
		}
		ok, msg, err := l.d.checker.CheckConnection(ctx, l.firing.OrgID, l.firing.Mode, conn.ID)
		if err != nil {
			return recipe.CodeUnavailable, fmt.Sprintf("Before its first change, this action could not check %s.", app.connector)
		}
		if !ok {
			return recipe.CodeRejected, fmt.Sprintf("Before its first change, this action checked %s: %s", app.connector, msg)
		}
	}
	return "", ""
}

// appUse is one connection a revision's steps use.
type appUse struct{ connector, connection string }

// appsOf lists the connections a graph's steps use, in step order.
func appsOf(g recipe.Graph) []appUse {
	var out []appUse
	seen := map[appUse]bool{}
	for _, n := range g.Nodes {
		if n.Connector == nil || n.Connector.Connector == "" {
			continue
		}
		u := appUse{connector: n.Connector.Connector, connection: n.Connector.Connection}
		if !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

// writes reports whether any step on the graph changes something.
func writes(g recipe.Graph) bool {
	for _, n := range g.Nodes {
		if n.IsWrite() || n.Type == recipe.NodeUseAction {
			return true
		}
	}
	return false
}
