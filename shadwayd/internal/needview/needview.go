// Package needview owns the one public projection of a stored operation need.
// Keeping the mapping in one place ensures the event stream and any later read
// endpoint expose the same secret-free shape: a need carries the human-readable
// question and its lifecycle, never the sealed input or the internal effect link.
package needview

import (
	"encoding/json"
	"fmt"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Project converts the storage read model into the public API representation. mode
// is the owning operation's tenancy mode, the source of the livemode flag the need
// row does not itself carry.
func Project(need storage.OperationNeed, mode string) gen.OperationNeed {
	return ProjectWithRule(need, mode, "")
}

// ProjectWithRule is Project for a need a workspace rule raised, naming the
// rule so a person can change what asks.
func ProjectWithRule(need storage.OperationNeed, mode, ruleID string) gen.OperationNeed {
	return gen.OperationNeed{
		Rule:         nilEmpty(ruleID),
		Id:           need.ID,
		Object:       gen.OperationNeedObjectOperationNeed,
		Operation:    need.OperationID,
		Kind:         gen.OperationNeedKind(need.Kind),
		Status:       gen.OperationNeedStatus(need.Status),
		Question:     need.Question,
		Fields:       projectFields(need.Fields),
		Approval:     projectApproval(need),
		Email:        projectEmail(need),
		ActionDigest: nilEmpty(need.ActionDigest),
		Mandate:      nilEmpty(need.MandateID),
		BrowserRun:   nilEmpty(need.BrowserRunID),
		RequestedAt:  need.RequestedAt,
		ExpiresAt:    need.ExpiresAt,
		AnsweredAt:   need.AnsweredAt,
		Livemode:     mode == "live",
	}
}

// projectFields decodes an input need's field schema into the public shape, or nil
// when the need carries none (an approval or commitment need). A schema that does not
// decode is dropped rather than failing the projection: the field list is advisory
// for rendering, and the need's question stands on its own.
func projectFields(raw []byte) *[]gen.OperationInputField {
	if len(raw) == 0 {
		return nil
	}
	var fields []gen.OperationInputField
	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) == 0 {
		return nil
	}
	return &fields
}

// projectApproval decodes what an approval would allow from the need's detail,
// or nil for an input need or one that carries no detail.
func projectApproval(need storage.OperationNeed) *gen.OperationNeedApproval {
	if need.Kind == storage.NeedInput || len(need.Fields) == 0 || need.Fields[0] != '{' {
		return nil
	}
	var a gen.OperationNeedApproval
	if err := json.Unmarshal(need.Fields, &a); err != nil {
		return nil
	}
	return &a
}

// heldEmailActions are the actions whose held draft a person reads before
// approving it.
var heldEmailActions = map[string]bool{"mailbox.send": true, "mailbox.reply": true, "email.send": true}

// projectEmail decodes the draft of an email a rule held, or nil when the
// need holds anything else.
func projectEmail(need storage.OperationNeed) *gen.OperationNeedEmail {
	if need.Kind == storage.NeedInput || len(need.Fields) == 0 || need.Fields[0] != '{' {
		return nil
	}
	var held struct {
		Action string         `json:"action"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal(need.Fields, &held); err != nil || !heldEmailActions[held.Action] {
		return nil
	}
	str := func(k string) string { v, _ := held.Params[k].(string); return v }
	e := &gen.OperationNeedEmail{
		To: stringList(held.Params["to"]), Cc: stringList(held.Params["cc"]),
		Subject: str("subject"), Body: str("body"),
	}
	if t := str("thread_id"); t != "" {
		e.Thread = &t
	}
	return e
}

// stringList reads a recipient param, which the model writes as a list or
// a single address.
func stringList(v any) []string {
	out := []string{}
	switch t := v.(type) {
	case []any:
		for _, x := range t {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
	case string:
		if t != "" {
			out = append(out, t)
		}
	}
	return out
}

func nilEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// EventData renders the public event payload for a need lifecycle event, the shape
// the outbox stores verbatim. It satisfies storage.NeedEventProjector.
func EventData(need storage.OperationNeed, mode string) (json.RawMessage, error) {
	data, err := json.Marshal(gen.OperationNeedEventData{Need: Project(need, mode)})
	if err != nil {
		return nil, fmt.Errorf("needview: marshal need event %s: %w", need.ID, err)
	}
	return data, nil
}
