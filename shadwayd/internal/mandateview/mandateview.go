// Package mandateview is the single public projection of a mandate: it turns a
// stored mandate head plus its authority document into the contract's gen.Mandate
// wire shape. It lives on its own — importing only the storage read model and the
// generated types — so the three producers of that shape agree by construction: the
// create service (which emits it in the mandate.created event), the read handlers
// (GET and list), and the runtime observer (which emits it in mandate.status_changed).
// A second copy of this mapping is exactly the drift the contract-first discipline
// exists to prevent.
package mandateview

import (
	"encoding/json"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Project builds the public mandate from its head. The head carries the authority
// projection of its current version inline (the read queries join it), so this stays
// a pure function of one value — no IO — which is what lets the runtime observer
// call it inside a durable step.
func Project(m storage.Mandate) (gen.Mandate, error) {
	meta := gen.Metadata{}
	if len(m.Metadata) > 0 {
		if err := json.Unmarshal(m.Metadata, &meta); err != nil {
			return gen.Mandate{}, fmt.Errorf("mandateview: decode metadata for %s: %w", m.ID, err)
		}
	}

	var auth gen.Authority
	if len(m.Authority) > 0 {
		if err := json.Unmarshal(m.Authority, &auth); err != nil {
			return gen.Mandate{}, fmt.Errorf("mandateview: decode authority for %s: %w", m.ID, err)
		}
	}

	guidance := m.Guidance
	if guidance == nil {
		guidance = []string{} // the field is required and non-null on the wire
	}

	var currentApproval *gen.ExpandableApproval
	if m.CurrentApprovalID != nil {
		expandable := new(gen.ExpandableApproval)
		if err := expandable.FromApprovalID(*m.CurrentApprovalID); err != nil {
			return gen.Mandate{}, fmt.Errorf(
				"mandateview: encode current approval for %s: %w",
				m.ID,
				err,
			)
		}
		currentApproval = expandable
	}

	return gen.Mandate{
		Id:               m.ID,
		Object:           gen.MandateObjectMandate,
		Agent:            m.AgentID,
		Authority:        auth,
		AuthorityVersion: int(m.AuthorityVersion),
		ConfigVersion:    configVersion(m.ConfigVersion),
		Objective:        m.Objective,
		Guidance:         guidance,
		Status:           gen.MandateStatus(m.Status),
		CurrentState:     gen.MandateCurrentState{Summary: m.CurrentSummary, WaitingOn: m.WaitingOn},
		CurrentApproval:  currentApproval,
		Deadline:         m.Deadline,
		ExpiresAt:        m.ExpiresAt,
		CreatedBy:        m.CreatedBy,
		Livemode:         m.Mode == "live",
		Metadata:         meta,
		CreatedAt:        m.CreatedAt,
		UpdatedAt:        m.UpdatedAt,
	}, nil
}

func configVersion(version int32) *int {
	value := max(1, int(version))
	return &value
}
