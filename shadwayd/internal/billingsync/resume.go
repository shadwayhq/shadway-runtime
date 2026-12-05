package billingsync

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ResumeStore finds mandates a billing block paused that may now run again.
type ResumeStore interface {
	ListBillingResumableMandates(context.Context, int32) ([]storage.BillingPausedMandate, error)
}

var _ ResumeStore = (*storage.Store)(nil)

// MandateResumer starts a new run of a paused mandate through the mandate
// service, the same path a person's resume takes.
type MandateResumer interface {
	ResumeMandate(ctx context.Context, orgID, mode, id, reason string) (storage.Mandate, error)
}

// resumeReason is recorded on the mandate's status change.
const resumeReason = "billing restored"

// ResumeSweep resumes mandates a billing block paused once the organization's
// account is paid up again. Without it, a top-up restored the balance but left
// every interrupted job paused until someone found and resumed each one.
//
// Only pauses marked 'billing' are lifted; a pause a person asked for stays
// until a person lifts it. The sweep is safe on several replicas: resume is a
// compare-and-set on the mandate's status, so a mandate another replica already
// resumed returns a state conflict here, which is ignored.
type ResumeSweep struct {
	loop
	store   ResumeStore
	resumer MandateResumer
	log     *slog.Logger
}

// NewResumeSweep returns a sweep; call Start to run it.
func NewResumeSweep(store ResumeStore, resumer MandateResumer, log *slog.Logger) *ResumeSweep {
	s := &ResumeSweep{store: store, resumer: resumer, log: log}
	s.loop = loop{name: "resume", interval: 10 * time.Second, timeout: 30 * time.Second, pass: s.SweepOnce, log: log}
	return s
}

// SweepOnce resumes up to 50 mandates.
func (s *ResumeSweep) SweepOnce(ctx context.Context) (bool, error) {
	paused, err := s.store.ListBillingResumableMandates(ctx, 50)
	if err != nil {
		return false, err
	}
	var failures []error
	for _, m := range paused {
		_, err := s.resumer.ResumeMandate(ctx, m.OrgID, m.Mode, m.ID, resumeReason)
		var stateErr *ontology.Error
		switch {
		case err == nil:
			s.log.Info("resumed mandate after billing was restored", "org", m.OrgID, "mandate", m.ID)
		case errors.As(err, &stateErr) && stateErr.Code == ontology.CodeInvalidState:
			// Resumed or canceled by someone else since the list was read.
		default:
			failures = append(failures, err)
		}
	}
	return len(paused) == 50 && len(failures) == 0, errors.Join(failures...)
}
