package threads

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ruleproposals"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// jobView is the thread's job as its header and Details show it: the
// mandate's status and due date, and the plan's progress. It is two indexed
// reads by primary key. The digest changes exactly when anything a person
// would see does.
func (s *Service) jobView(ctx context.Context, orgID, mode, mandateID string) (*gen.ThreadJob, string, error) {
	m, err := s.deps.Mandates.Mandate(ctx, orgID, mode, mandateID)
	if err != nil {
		return nil, "", err
	}
	job := &gen.ThreadJob{Mandate: mandateID, Status: gen.MandateStatus(m.Status), Due: m.Deadline, Items: []gen.ThreadJobItem{}}
	p, err := s.deps.Store.GetJobProgress(ctx, orgID, mode, mandateID)
	switch {
	case errors.Is(err, storage.ErrNotFound):
		// The job hasn't planned yet; the header shows its status alone.
	case err != nil:
		return nil, "", err
	default:
		job.Done, job.Total, job.Blocked = p.Done, p.Total, p.Blocked
		job.Now, job.BlockedReason = nilEmpty(p.Active), nilEmpty(p.BlockedReason)
		for _, it := range p.Items {
			job.Items = append(job.Items, gen.ThreadJobItem{
				Id: it.ID, Title: it.Title, Status: gen.ThreadJobItemStatus(it.Status), Summary: nilEmpty(it.Summary),
			})
		}
	}
	raw, err := json.Marshal(job)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(raw)
	return job, hex.EncodeToString(sum[:]), nil
}

// attach adds what a snapshot reads beside the thread row: its job, and the
// rules its replies offer.
func (s *Service) attach(ctx context.Context, scope storage.ThreadScope, view *gen.Thread) {
	s.attachJob(ctx, scope, view)
	s.attachRules(ctx, view)
}

// attachRules puts each rule a reply offers on that reply, in its current
// state. Like the job, a failed read leaves the snapshot correct but less
// complete, so it is logged rather than failing the read.
func (s *Service) attachRules(ctx context.Context, view *gen.Thread) {
	if view == nil || s.deps.Rules == nil {
		return
	}
	proposals, err := s.deps.Store.ThreadRuleProposals(ctx, view.Id)
	if err != nil {
		s.log.Warn("threads: read rule proposals for snapshot", "thread_id", view.Id, "error", err)
		return
	}
	if len(proposals) == 0 {
		return
	}
	byMessage := make(map[string]storage.RuleProposal, len(proposals))
	for _, p := range proposals {
		byMessage[p.MessageID] = p
	}
	for i := range view.Messages {
		p, ok := byMessage[view.Messages[i].Id]
		if !ok {
			continue
		}
		rule, err := ruleproposals.View(p)
		if err != nil {
			s.log.Warn("threads: render rule proposal", "proposal_id", p.ID, "error", err)
			continue
		}
		view.Messages[i].Rule = &rule
	}
}

// attachJob adds the thread's job to a snapshot. A snapshot without its job
// is still correct, only less complete, so a failed read is logged rather
// than failing the reply or read that carries it.
func (s *Service) attachJob(ctx context.Context, scope storage.ThreadScope, view *gen.Thread) {
	if view == nil || view.Mandate == nil {
		return
	}
	job, _, err := s.jobView(ctx, scope.OrgID, scope.Mode, *view.Mandate)
	if err != nil {
		s.log.Warn("threads: read job for snapshot", "thread_id", view.Id, "error", err)
		return
	}
	view.Job = job
}

// withProgress adds the job's progress to the mandate projection the model
// reads, so "how's it going?" is answered from the same numbers the header
// shows.
func withProgress(projection []byte, job *gen.ThreadJob) ([]byte, error) {
	if job == nil {
		return projection, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(projection, &fields); err != nil {
		return nil, err
	}
	progress, err := json.Marshal(struct {
		Done          int                 `json:"done"`
		Total         int                 `json:"total"`
		Blocked       int                 `json:"blocked"`
		Now           *string             `json:"now,omitempty"`
		BlockedReason *string             `json:"blockedReason,omitempty"`
		Items         []gen.ThreadJobItem `json:"items"`
	}{job.Done, job.Total, job.Blocked, job.Now, job.BlockedReason, job.Items})
	if err != nil {
		return nil, err
	}
	fields["progress"] = progress
	return json.Marshal(fields)
}

// maxOpenQuestions matches the runtime's cap on a job's open decisions, with
// room for one asked between the read and the reply.
const maxOpenQuestions = 5

// openQuestions lists the job's questions still waiting on a person, oldest
// first, for the chat model to match a typed reply against. Without a
// Decisions dependency the chat can't answer them, so it doesn't read them.
func (s *Service) openQuestions(ctx context.Context, orgID, mode, mandateID string) ([]OpenQuestion, error) {
	if s.deps.Decisions == nil {
		return nil, nil
	}
	rows, err := s.deps.Store.ListApprovals(ctx, orgID, mode, storage.ApprovalFilter{
		Statuses: []string{"pending"}, Kinds: []string{storage.ApprovalKindDecision}, Mandate: mandateID,
	}, maxOpenQuestions, nil, nil)
	if err != nil {
		return nil, err
	}
	out := make([]OpenQuestion, 0, len(rows))
	for i := len(rows) - 1; i >= 0; i-- {
		var ask shadway.Ask
		if err := json.Unmarshal(rows[i].Prompt, &ask); err != nil {
			return nil, fmt.Errorf("threads: decode question %s: %w", rows[i].ID, err)
		}
		q := OpenQuestion{ID: rows[i].ID, Text: ask.Headline, Other: !ask.NoOther, Choices: make([]OpenChoice, 0, len(ask.Choices))}
		for _, c := range ask.Choices {
			q.Choices = append(q.Choices, OpenChoice{ID: c.ID, Label: c.Label})
		}
		out = append(out, q)
	}
	return out, nil
}
