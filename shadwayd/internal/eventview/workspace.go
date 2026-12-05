package eventview

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// ProjectWorkspace reconstructs the contract WorkspaceEvent from a stored row,
// the same way Project does for mandate events: wrap the base fields around
// the stored data and let the generated union decode it by type.
func ProjectWorkspace(e storage.WorkspaceEvent, mode string) (gen.WorkspaceEvent, error) {
	type subject struct {
		Type string `json:"type"`
		ID   string `json:"id"`
	}
	envelope := struct {
		ID         string          `json:"id"`
		Object     string          `json:"object"`
		Type       string          `json:"type"`
		Sequence   int64           `json:"sequence"`
		Subject    subject         `json:"subject"`
		OccurredAt time.Time       `json:"occurred_at"`
		Livemode   bool            `json:"livemode"`
		Data       json.RawMessage `json:"data"`
	}{
		ID:         e.ID,
		Object:     string(gen.WorkspaceEventBaseObjectWorkspaceEvent),
		Type:       e.Type,
		Sequence:   e.Sequence,
		Subject:    subject{Type: e.SubjectType, ID: e.SubjectID},
		OccurredAt: e.OccurredAt.UTC(),
		Livemode:   mode == "live",
		Data:       json.RawMessage(e.Data),
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return gen.WorkspaceEvent{}, fmt.Errorf("eventview: encode workspace event %s: %w", e.ID, err)
	}
	var ev gen.WorkspaceEvent
	if err := json.Unmarshal(raw, &ev); err != nil {
		return gen.WorkspaceEvent{}, fmt.Errorf("eventview: decode workspace event %s into union: %w", e.ID, err)
	}
	return ev, nil
}
