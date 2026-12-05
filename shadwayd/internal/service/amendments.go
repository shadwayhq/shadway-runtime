package service

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/amendmentview"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/outbox"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// AmendmentConflictError reports an optimistic-concurrency mismatch against a
// mandate's authority version. The caller must read the current mandate and
// deliberately reapply its replacement; Shadway never merges policy silently.
type AmendmentConflictError struct {
	Expected int
	Actual   int
}

func (e *AmendmentConflictError) Error() string {
	return fmt.Sprintf(
		"service: authority version conflict: expected %d, current version is %d",
		e.Expected,
		e.Actual,
	)
}

// NewMandateAmendment is a complete authority replacement requested by an
// authenticated actor. The service compiles it against the mandate's pinned
// agent grant before signing, so it cannot acquire a capability the agent never
// held and malformed policy never becomes authority.
type NewMandateAmendment struct {
	Authority       gen.Authority
	Reason          string
	ExpectedVersion int
}

// CreateMandateAmendment compiles, signs, and atomically persists an immutable
// authority replacement and its public event.
func (s *Mandates) CreateMandateAmendment(
	ctx context.Context,
	orgID string,
	mode string,
	actorID string,
	mandateID string,
	newAmendment NewMandateAmendment,
) (storage.Amendment, error) {
	reason := strings.TrimSpace(newAmendment.Reason)
	if reason == "" {
		return storage.Amendment{}, &ontology.Error{
			Code:  ontology.CodeInvalidParameter,
			Msg:   "an amendment reason is required",
			Param: "reason",
		}
	}
	if newAmendment.ExpectedVersion < 1 || newAmendment.ExpectedVersion > math.MaxInt32 {
		return storage.Amendment{}, &ontology.Error{
			Code:  ontology.CodeInvalidParameter,
			Msg:   "expected_version is outside the supported range",
			Param: "expected_version",
		}
	}

	head, err := s.store.GetMandate(ctx, mandateID, orgID, mode)
	if err != nil {
		return storage.Amendment{}, err
	}
	if ontology.IsTerminal(gen.MandateStatus(head.Status)) {
		return storage.Amendment{}, amendmentStateError(head.Status)
	}
	if int(head.AuthorityVersion) != newAmendment.ExpectedVersion {
		return storage.Amendment{}, &AmendmentConflictError{
			Expected: newAmendment.ExpectedVersion,
			Actual:   int(head.AuthorityVersion),
		}
	}

	agentRevision, err := s.store.GetMandateAgentRevision(ctx, mandateID, orgID, mode)
	if err != nil {
		return storage.Amendment{}, err
	}
	granted := derefStringSlice(newAmendment.Authority.Capabilities)
	if len(granted) == 0 {
		granted = agentRevision.Capabilities
	}
	capabilities, capabilityRevisionIDs, err := s.resolveCapabilities(
		ctx,
		orgID,
		mode,
		agentRevision.Capabilities,
		granted,
	)
	if err != nil {
		return storage.Amendment{}, err
	}
	sources, err := s.resolveSources(ctx, orgID, mode, newAmendment.Authority.Sources)
	if err != nil {
		return storage.Amendment{}, err
	}
	newAmendment.Authority, err = s.applyWorkspaceLimits(ctx, orgID, mode, newAmendment.Authority)
	if err != nil {
		return storage.Amendment{}, err
	}

	version := newAmendment.ExpectedVersion + 1
	compiled, err := ontology.Compile(ontology.Input{
		MandateID:    mandateID,
		TaskID:       mandateID,
		Version:      version,
		Principal:    orgID,
		Family:       agentRevision.Name,
		Objective:    head.Objective,
		Guidance:     head.Guidance,
		Deadline:     zeroTime(head.Deadline),
		ExpiresAt:    zeroTime(head.ExpiresAt),
		Authority:    newAmendment.Authority,
		Capabilities: capabilities,
		Sources:      sources,
	})
	if err != nil {
		return storage.Amendment{}, err
	}
	signed, err := compiled.Mandate.Sign(s.signer)
	if err != nil {
		return storage.Amendment{}, fmt.Errorf("service: sign amendment for %s: %w", mandateID, err)
	}
	signedDocument, err := json.Marshal(signed)
	if err != nil {
		return storage.Amendment{}, fmt.Errorf(
			"service: marshal signed amendment for %s: %w",
			mandateID,
			err,
		)
	}
	authority, err := json.Marshal(newAmendment.Authority)
	if err != nil {
		return storage.Amendment{}, fmt.Errorf("service: marshal amendment for %s: %w", mandateID, err)
	}

	amendmentID := ids.New("amd")
	effectiveAt := s.clock.Now().UTC()
	amendment := storage.Amendment{
		ID:                amendmentID,
		MandateID:         mandateID,
		Version:           int32(version),
		OrgID:             orgID,
		Mode:              mode,
		PreviousAuthority: head.Authority,
		Authority:         authority,
		Reason:            reason,
		AuthorizedBy:      actorID,
		EffectiveAt:       effectiveAt,
	}
	event, err := amendmentEvent(amendment)
	if err != nil {
		return storage.Amendment{}, err
	}
	write, err := s.store.CreateMandateAmendment(ctx, storage.NewAmendment{
		ID:                    amendment.ID,
		MandateID:             amendment.MandateID,
		OrgID:                 amendment.OrgID,
		Mode:                  amendment.Mode,
		ExpectedVersion:       int32(newAmendment.ExpectedVersion),
		ExpectedConfigVersion: head.ConfigVersion,
		PreviousAuthority:     amendment.PreviousAuthority,
		Authority:             amendment.Authority,
		SignedDocument:        signedDocument,
		CapabilityRevisionIDs: capabilityRevisionIDs,
		Reason:                amendment.Reason,
		AuthorizedBy:          amendment.AuthorizedBy,
		EffectiveAt:           amendment.EffectiveAt,
		Event:                 event,
	})
	if err != nil {
		return storage.Amendment{}, err
	}
	if write.Applied {
		return write.Amendment, nil
	}
	if ontology.IsTerminal(gen.MandateStatus(write.CurrentStatus)) {
		return storage.Amendment{}, amendmentStateError(write.CurrentStatus)
	}
	return storage.Amendment{}, &AmendmentConflictError{
		Expected: newAmendment.ExpectedVersion,
		Actual:   int(write.CurrentVersion),
	}
}

// AmendmentPage is one cursor page of immutable authority replacements.
type AmendmentPage struct {
	Amendments []storage.Amendment
	HasMore    bool
	NextCursor string
}

// ListMandateAmendments lists one scoped mandate's amendments newest first.
func (s *Mandates) ListMandateAmendments(
	ctx context.Context,
	orgID string,
	mode string,
	mandateID string,
	limit int,
	after string,
) (AmendmentPage, error) {
	if _, err := s.store.GetMandate(ctx, mandateID, orgID, mode); err != nil {
		return AmendmentPage{}, err
	}
	afterEffective, afterID, err := decodeAfter(after)
	if err != nil {
		return AmendmentPage{}, err
	}
	rows, err := s.store.ListMandateAmendments(
		ctx,
		mandateID,
		orgID,
		mode,
		int32(limit+1),
		afterEffective,
		afterID,
	)
	if err != nil {
		return AmendmentPage{}, err
	}
	page, hasMore, next := paginate(rows, limit, func(amendment storage.Amendment) (time.Time, string) {
		return amendment.EffectiveAt, amendment.ID
	})
	return AmendmentPage{Amendments: page, HasMore: hasMore, NextCursor: next}, nil
}

func amendmentEvent(amendment storage.Amendment) (outbox.Event, error) {
	view, err := amendmentview.Project(amendment)
	if err != nil {
		return outbox.Event{}, err
	}
	payload, err := json.Marshal(gen.MandateAmendedData{Amendment: view})
	if err != nil {
		return outbox.Event{}, fmt.Errorf(
			"service: marshal amendment event for %s: %w",
			amendment.MandateID,
			err,
		)
	}
	return outbox.Event{
		OrgID:      amendment.OrgID,
		Mode:       amendment.Mode,
		MandateID:  amendment.MandateID,
		Type:       outbox.TypeMandateAmended,
		Data:       payload,
		OccurredAt: amendment.EffectiveAt,
	}, nil
}

func amendmentStateError(status string) error {
	return &ontology.Error{
		Code: ontology.CodeInvalidState,
		Msg:  "cannot amend a mandate that is " + status,
	}
}
