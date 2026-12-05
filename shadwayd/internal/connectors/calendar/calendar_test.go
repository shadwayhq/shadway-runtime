package calendar_test

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/calendar"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/connectortest"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors/google/googletest"
)

type bearer struct{ base http.RoundTripper }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+googletest.Token)
	return b.base.RoundTrip(r)
}

func noSleep(context.Context, time.Duration) error { return nil }

func conn(g *googletest.Server) connectors.Connection {
	return connectors.Connection{ID: "con_gc", ConnectorID: calendar.ID, HTTP: &http.Client{Transport: bearer{base: g.Client().Transport}}}
}

func TestConformance(t *testing.T) {
	g := googletest.New(t)
	connectortest.Run(t, connectortest.Spec{
		New: func(t *testing.T, effects connectors.Effects, _ *slog.Logger) connectors.Connector {
			return calendar.New(google.Options{APIBaseURL: g.URL, Effects: effects, Sleep: noSleep})
		},
		Connection: func(*testing.T) connectors.Connection { return conn(g) },
		Secrets:    []string{googletest.Token},
		Dispatches: g.Effects,
		Cases: map[string]connectortest.Case{
			"event.lookup": {Request: connectors.Request{Object: "event", Operation: connectors.OpLookup,
				Params: map[string]any{"time_min": "2026-09-01T00:00:00Z", "time_max": "2026-09-10T00:00:00Z"}}},
			"event.create": {Request: connectors.Request{Object: "event", Operation: connectors.OpCreate, IdempotencyKey: "k-create",
				Params: map[string]any{"summary": "Site walk", "start": "2026-09-04T14:00:00Z", "end": "2026-09-04T15:00:00Z", "attendees": []any{"pm@example.com"}}}},
			"event.update": {Request: connectors.Request{Object: "event", Operation: connectors.OpUpdate, IdempotencyKey: "k-update",
				Params: map[string]any{"event_id": "ev1", "start": "2026-09-02T10:00:00Z", "end": "2026-09-02T10:15:00Z"}}},
		},
		Errors: []connectortest.ErrorCase{
			{Name: "missing event", Request: connectors.Request{Object: "event", Operation: connectors.OpLookup, Params: map[string]any{"event_id": "nope"}}, WantCode: connectors.CodeNotFound},
			{Name: "missing times", Request: connectors.Request{Object: "event", Operation: connectors.OpCreate, IdempotencyKey: "k-bad",
				Params: map[string]any{"summary": "x"}}, WantCode: connectors.CodeBadInput},
			{Name: "forbidden", Request: connectors.Request{Object: "event", Operation: connectors.OpLookup, Params: map[string]any{"event_id": "ev1"}},
				Arrange: func(*testing.T) { g.Fail("", 403, "forbidden", 1) }, WantCode: connectors.CodeRejected},
			{Name: "rate limited", Request: connectors.Request{Object: "event", Operation: connectors.OpLookup, Params: map[string]any{"event_id": "ev1"}},
				Arrange: func(*testing.T) { g.Fail("", 429, "rateLimitExceeded", 4) }, WantCode: connectors.CodeUnavailable},
			{Name: "patch lost", Request: connectors.Request{Object: "event", Operation: connectors.OpUpdate, IdempotencyKey: "k-lost",
				Params: map[string]any{"event_id": "ev1", "summary": "Moved"}}, Arrange: func(*testing.T) { g.Fail(http.MethodPatch, 502, "backendError", 1) },
				WantCode: connectors.CodeUnknownOutcome},
		},
		Metadata: []connectors.Scope{{Level: "calendar"}, {}},
		Triggers: map[string]connectortest.TriggerCase{
			"event_changed": {Change: func(*testing.T) { g.AddEvent("Inspection") }},
		},
	})
}

func TestCreateReplayAfterLostResponseAdoptsTheEvent(t *testing.T) {
	g := googletest.New(t)
	effects := connectortest.NewMemoryEffects()
	c := calendar.New(google.Options{APIBaseURL: g.URL, Effects: effects, Sleep: noSleep})
	req := connectors.Request{Object: "event", Operation: connectors.OpCreate, IdempotencyKey: "k1",
		Params: map[string]any{"summary": "Walk", "start": "2026-09-04T14:00:00Z", "end": "2026-09-04T15:00:00Z"}}
	first, err := c.Do(context.Background(), conn(g), req)
	if err != nil {
		t.Fatal(err)
	}
	// A fresh store (another worker) still lands on the same event: the id
	// is derived from the key and Google refuses a duplicate.
	other := calendar.New(google.Options{APIBaseURL: g.URL, Effects: connectortest.NewMemoryEffects(), Sleep: noSleep})
	second, err := other.Do(context.Background(), conn(g), req)
	if err != nil || second.Output["id"] != first.Output["id"] || g.Effects() != 1 {
		t.Fatalf("second = %+v %v effects=%d", second, err, g.Effects())
	}
}

func TestFreeBusy(t *testing.T) {
	g := googletest.New(t)
	c := calendar.New(google.Options{APIBaseURL: g.URL, Sleep: noSleep})
	resp, err := c.Do(context.Background(), conn(g), connectors.Request{Object: "event", Operation: connectors.OpCall,
		Params: map[string]any{"operation": "free_busy", "calendars": []any{"pm@example.com"}, "time_min": "2026-09-02T00:00:00Z", "time_max": "2026-09-03T00:00:00Z"}})
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := resp.Output["schedules"].([]any); len(s) != 1 {
		t.Fatalf("free/busy = %+v", resp.Output)
	}
}
