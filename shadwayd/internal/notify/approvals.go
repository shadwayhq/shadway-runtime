package notify

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/shadwayhq/shadway-runtime"
)

const (
	// escalationInterval is how often due backups are asked. A backup is
	// asked hours after the assignee, so half a minute of lag is invisible.
	escalationInterval = 30 * time.Second
	// digestInterval is how often the loop looks for digests that fell due.
	digestInterval = 5 * time.Minute
	// escalationBatch bounds one sweep; a short batch means the backlog is clear.
	escalationBatch = 200
	// sweepTimeout bounds one pass so a slow database cannot wedge the loop.
	sweepTimeout = 20 * time.Second
)

// EscalationStore is the slice of storage the approval loop drives.
type EscalationStore interface {
	EscalateDueApprovals(ctx context.Context, now time.Time, limit int32) (int, error)
}

// DecisionExpirer closes overdue decisions; see service.DecisionExpirer.
type DecisionExpirer interface {
	ExpireDecisions(ctx context.Context, now time.Time, limit int32) (int, error)
}

// ApprovalLoopConfig wires an ApprovalLoop. Digests, Sender, Emails, Members
// and AppBaseURL may be nil or empty: the loop then escalates without
// mailing digests, and a digest that falls due is settled as skipped.
type ApprovalLoopConfig struct {
	Store  EscalationStore
	Clock  shadway.Clock
	Logger *slog.Logger

	Digests    DigestStore
	Sender     Sender
	Emails     EmailResolver
	Members    MembershipChecker
	AppBaseURL string
	// DigestHourUTC is the UTC hour from which each day's digest goes out.
	DigestHourUTC int
	// Decisions, when set, closes questions nobody answered in time on the
	// escalation tick, so the job hears and can go on without the answer.
	Decisions DecisionExpirer
}

// ApprovalLoop is the background work routed approvals need beyond the
// request itself: it asks each route's backup once the assignee has had the
// route's delay to answer, and sends the daily approval digest to the people
// who asked for it. The escalation claim and the backup's email are one
// database transaction, and each digest is claimed per person and day, so
// several processes can run the loop without asking or mailing twice.
type ApprovalLoop struct {
	cfg    ApprovalLoopConfig
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

// NewApprovalLoop returns a stopped loop; call Start to run it.
func NewApprovalLoop(cfg ApprovalLoopConfig) *ApprovalLoop {
	return &ApprovalLoop{cfg: cfg, done: make(chan struct{})}
}

// Start runs the loop until Stop. It is safe to call more than once.
func (l *ApprovalLoop) Start() {
	l.once.Do(func() {
		ctx, cancel := context.WithCancel(context.Background())
		l.cancel = cancel
		go l.run(ctx)
	})
}

// Stop cancels the loop and waits for it to exit.
func (l *ApprovalLoop) Stop() {
	if l.cancel == nil {
		return
	}
	l.cancel()
	<-l.done
}

func (l *ApprovalLoop) run(ctx context.Context) {
	defer close(l.done)
	ticker := time.NewTicker(escalationInterval)
	defer ticker.Stop()
	digests := time.NewTicker(digestInterval)
	defer digests.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			l.Escalate(ctx)
			l.ExpireDecisions(ctx)
		case <-digests.C:
			l.SendDigests(ctx)
		}
	}
}

// ExpireDecisions closes every overdue decision, in bounded batches.
func (l *ApprovalLoop) ExpireDecisions(ctx context.Context) {
	if l.cfg.Decisions == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, sweepTimeout)
	defer cancel()
	for {
		n, err := l.cfg.Decisions.ExpireDecisions(ctx, l.cfg.Clock.Now().UTC(), escalationBatch)
		if err != nil {
			if ctx.Err() == nil {
				l.cfg.Logger.Warn("notify: expire decisions", "err", err)
			}
			return
		}
		if n < escalationBatch {
			return
		}
	}
}

// Escalate asks every due backup, in bounded batches. Tests call it directly.
func (l *ApprovalLoop) Escalate(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, sweepTimeout)
	defer cancel()
	for {
		n, err := l.cfg.Store.EscalateDueApprovals(ctx, l.cfg.Clock.Now().UTC(), escalationBatch)
		if err != nil {
			if ctx.Err() == nil {
				l.cfg.Logger.Warn("notify: escalate approvals", "err", err)
			}
			return
		}
		if n < escalationBatch {
			return
		}
	}
}

// SendDigests mails each digest that fell due. Tests call it directly.
func (l *ApprovalLoop) SendDigests(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, digestInterval)
	defer cancel()
	l.sendDigests(ctx)
}
