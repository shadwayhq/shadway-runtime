package service

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ids"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/ontology"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// UpdateConfiguration replaces guidance, timing, and optionally typed authority.
// The pinned agent and objective are intentionally absent from the contract.
func (s *Mandates) UpdateConfiguration(ctx context.Context, orgID, mode, actorID, mandateID string, input gen.MandateConfigurationParams) (storage.Mandate, error) {
	if !input.Confirmed || strings.TrimSpace(input.Reason) == "" || input.ExpectedConfigVersion < 1 || input.ExpectedConfigVersion >= 2147483647 {
		return storage.Mandate{}, &ontology.Error{Code: ontology.CodeInvalidParameter, Msg: "confirmation, reason, and expected configuration version are required", Param: "confirmed"}
	}
	head, err := s.store.GetMandate(ctx, mandateID, orgID, mode)
	if err != nil {
		return storage.Mandate{}, err
	}
	if head.ConfigVersion != int32(input.ExpectedConfigVersion) {
		return storage.Mandate{}, storage.ErrConfigurationConflict
	}
	if ontology.IsTerminal(gen.MandateStatus(head.Status)) {
		return storage.Mandate{}, amendmentStateError(head.Status)
	}
	var authority gen.Authority
	if err := json.Unmarshal(head.Authority, &authority); err != nil {
		return storage.Mandate{}, fmt.Errorf("service: decode configuration authority: %w", err)
	}
	current := authority
	if input.Authority != nil {
		authority = *input.Authority
	}
	agent, err := s.store.GetMandateAgentRevision(ctx, mandateID, orgID, mode)
	if err != nil {
		return storage.Mandate{}, err
	}
	granted := derefStringSlice(authority.Capabilities)
	if len(granted) == 0 {
		granted = agent.Capabilities
	}
	capabilities, revisions, err := s.resolveCapabilities(ctx, orgID, mode, agent.Capabilities, granted)
	if err != nil {
		return storage.Mandate{}, err
	}
	// Only a supplied authority meets the workspace limits: a task authorized
	// before the limits tightened keeps its guidance and timing editable, the
	// same way an agent keeps a model the policy later excluded.
	if input.Authority != nil {
		authority, err = s.applyWorkspaceLimits(ctx, orgID, mode, authority)
		if err != nil {
			return storage.Mandate{}, err
		}
	}
	authorityChanged := input.Authority != nil && !reflect.DeepEqual(current, authority)
	version := int(head.AuthorityVersion)
	if authorityChanged {
		version++
	}
	sources, err := s.resolveSources(ctx, orgID, mode, authority.Sources)
	if err != nil {
		return storage.Mandate{}, err
	}
	compiled, err := ontology.Compile(ontology.Input{
		MandateID: mandateID, TaskID: mandateID, Version: version, Principal: orgID,
		Family: agent.Name, Objective: head.Objective, Guidance: input.Guidance,
		Deadline: zeroTime(input.Deadline), ExpiresAt: zeroTime(input.ExpiresAt),
		Authority: authority, Capabilities: capabilities, Sources: sources,
	})
	if err != nil {
		return storage.Mandate{}, err
	}
	signed, err := compiled.Mandate.Sign(s.signer)
	if err != nil {
		return storage.Mandate{}, fmt.Errorf("service: sign configuration: %w", err)
	}
	document, err := json.Marshal(signed)
	if err != nil {
		return storage.Mandate{}, fmt.Errorf("service: encode signed configuration: %w", err)
	}
	replacement := storage.MandateConfigurationWrite{
		MandateID: mandateID, OrgID: orgID, Mode: mode, ExpectedVersion: head.ConfigVersion,
		Guidance: input.Guidance, Deadline: input.Deadline, ExpiresAt: input.ExpiresAt,
		SignedDocument: document, ActorID: actorID, Reason: input.Reason,
	}
	if authorityChanged {
		authorityJSON, err := json.Marshal(authority)
		if err != nil {
			return storage.Mandate{}, fmt.Errorf("service: encode replacement authority: %w", err)
		}
		amendment := storage.Amendment{
			ID: ids.New("amd"), MandateID: mandateID, Version: int32(version), OrgID: orgID, Mode: mode,
			PreviousAuthority: head.Authority, Authority: authorityJSON, Reason: input.Reason,
			AuthorizedBy: actorID, EffectiveAt: s.clock.Now().UTC(),
		}
		event, err := amendmentEvent(amendment)
		if err != nil {
			return storage.Mandate{}, err
		}
		replacement.Authority = &storage.NewAmendment{
			ID: amendment.ID, Authority: authorityJSON, Reason: input.Reason,
			AuthorizedBy: actorID, EffectiveAt: amendment.EffectiveAt, CapabilityRevisionIDs: revisions, Event: event,
		}
	}
	if err := s.store.ReplaceMandateConfiguration(ctx, replacement); err != nil {
		return storage.Mandate{}, err
	}
	updated, err := s.store.GetMandate(ctx, mandateID, orgID, mode)
	if err != nil {
		return storage.Mandate{}, err
	}
	if s.configWaker != nil {
		s.configWaker.ConfigurationChanged(ctx, mandateID, updated.ConfigVersion)
	}
	return updated, nil
}
