package inbound

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/agent"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/service"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ReopenWindow is how long after a job's last exchange with a contact a new
// text from them reopens it rather than starting fresh.
const ReopenWindow = 30 * 24 * time.Hour

// DispositionReopened records that a text reopened a finished job.
const DispositionReopened = "reopened"

// Reopener starts a new run of a finished job. *service.Mandates satisfies it.
type Reopener interface {
	ReopenMandate(ctx context.Context, r service.ReopenRequest) (string, error)
}

// EventRecorder records an external event on a job's stream without waking
// it. *ingressadapt.Recorder satisfies it; recording is idempotent on the
// provider event identity.
type EventRecorder interface {
	Record(ctx context.Context, ev shadway.ExternalEvent) error
}

// ReopenStep reopens the most recent finished job with this contact, within
// ReopenWindow, and starts it on the new text. The reopened run carries the
// text as its first wake rather than receiving a signal, so it cannot plan
// from its old history and finish again before reading it.
type ReopenStep struct {
	Jobs     Reopener
	Recorder EventRecorder
	Store    interface {
		LatestMandateRun(ctx context.Context, mandateID string) (storage.MandateRun, error)
	}
	Logger *slog.Logger
	// Media downloads MMS attachments into the reopened job. Optional.
	Media MediaFetcher
}

var _ Step = (*ReopenStep)(nil)

// Handle implements Step.
func (s *ReopenStep) Handle(ctx context.Context, m Message) (Outcome, bool, error) {
	job, ok := reopenCandidate(m.Jobs, m.Message.OccurredAt)
	if !ok {
		return Outcome{}, false, nil
	}
	run, err := s.Store.LatestMandateRun(ctx, job.MandateID)
	if err != nil {
		return Outcome{}, false, err
	}
	ev := externalEvent(m, run.TaskID)
	ev.Artifacts = mediaArtifacts(ctx, s.Media, m.Message, time.Now().UTC(), s.Logger)
	// Record first, on the finished run: the job's timeline shows the text
	// whether or not the reopen then succeeds, and a retry re-records nothing.
	if err := s.Recorder.Record(ctx, ev); err != nil {
		return Outcome{}, false, err
	}
	ev.TaskID, ev.Artifacts = "", nil
	taskID, err := s.Jobs.ReopenMandate(ctx, service.ReopenRequest{
		OrgID: m.Conversation.OrgID, Mode: m.Conversation.Mode, MandateID: job.MandateID,
		Reason: "a new text from " + m.Conversation.ContactAddress,
		Wake:   agent.EventSignal(ev),
		Message: storage.SettleLease{
			ID: m.Message.ID, LeaseToken: m.Message.LeaseToken,
			ConversationID: m.Conversation.ID, Disposition: DispositionReopened,
		},
	})
	switch {
	case taskID != "":
		// Committed. A failed start is left to the created-mandate
		// reconciler; the message is already settled with the reopen.
		if err != nil {
			s.Logger.Warn("inbound: start reopened job", "mandate", job.MandateID, "err", err)
		}
		return Outcome{Disposition: DispositionReopened, MandateID: job.MandateID, Settled: true}, true, nil
	case declined(err):
		// Policy said no (plan capacity, a capability the agent lost, a
		// state change): the text moves on to the next step.
		s.Logger.Info("inbound: job not reopened", "mandate", job.MandateID, "reason", err)
		return Outcome{}, false, nil
	default:
		return Outcome{}, false, err
	}
}

// reopenCandidate returns the most recently active finished job within the
// window. Jobs arrive most recent first; a canceled job is skipped because a
// person ended it on purpose.
func reopenCandidate(jobs []storage.ConversationJob, at time.Time) (storage.ConversationJob, bool) {
	for _, j := range jobs {
		if at.Sub(j.LastActiveAt) > ReopenWindow {
			return storage.ConversationJob{}, false
		}
		switch gen.MandateStatus(j.Status) {
		case gen.MandateStatusCompleted, gen.MandateStatusFailed, gen.MandateStatusExpired:
			return j, true
		}
	}
	return storage.ConversationJob{}, false
}

// declined reports whether a reopen failed for a policy reason rather than an
// infrastructure one. Policy failures pass the text on; the rest retry. A lost
// reopen (the job moved, or the lease on the message did) retries too: the
// retry either finds the job live and delivers to it, or finds the message
// already routed by whoever holds the newer lease.
func declined(err error) bool {
	var planErr *storage.PlanLimitError
	var ontErr *ontology.Error
	return errors.Is(err, service.ErrNotReopenable) || errors.As(err, &planErr) || errors.As(err, &ontErr)
}
