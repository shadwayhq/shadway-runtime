// Package eventview owns the one public projection of a stored event. The REST
// list/get handlers and the SSE stream both read events through it, so the JSON
// a poller sees and the JSON a stream delivers can never drift apart.
package eventview

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/api/gen"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// Project reconstructs the full contract Event from a stored row. The row holds
// the base fields plus the variant's `data` object as raw JSON; we wrap them
// into the on-wire envelope and let the generated discriminated union decode
// it. Building the union this way — rather than switching on type by hand —
// means a new event variant needs no change here.
func Project(e storage.Event, mode string) (gen.Event, error) {
	envelope := struct {
		Id         string          `json:"id"`
		Object     string          `json:"object"`
		Type       string          `json:"type"`
		Mandate    string          `json:"mandate"`
		Sequence   int64           `json:"sequence"`
		OccurredAt time.Time       `json:"occurred_at"`
		Livemode   bool            `json:"livemode"`
		Data       json.RawMessage `json:"data"`
	}{
		Id:         e.ID,
		Object:     string(gen.EventBaseObjectEvent),
		Type:       e.Type,
		Mandate:    e.MandateID,
		Sequence:   e.Sequence,
		OccurredAt: e.OccurredAt.UTC(),
		Livemode:   mode == "live",
		Data:       json.RawMessage(e.Data),
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return gen.Event{}, fmt.Errorf("eventview: encode event %s: %w", e.ID, err)
	}
	var ev gen.Event
	if err := json.Unmarshal(raw, &ev); err != nil {
		return gen.Event{}, fmt.Errorf("eventview: decode event %s into union: %w", e.ID, err)
	}
	return ev, nil
}
