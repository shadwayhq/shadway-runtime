package phone_test

// The provider standard's acceptance test: providertest.RunProvider derives its
// assertions from the Descriptor itself — rejection fuzz from the declared
// vocabulary, replay proofs from the Idempotent flags, translator checks from
// the declared events — over the fake Retell backend.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/phone"
	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retelltest"
	"github.com/shadwayhq/shadway-runtime/providertest"
)

// memStore is an in-memory CallStore for the conformance run. PutCall keeps the
// status monotonic, mirroring the production store's invariant.
type memStore struct {
	mu      sync.Mutex
	records map[string]phone.CallRecord
}

func newMemStore() *memStore { return &memStore{records: make(map[string]phone.CallRecord)} }

func (s *memStore) GetCall(_ context.Context, operationID string) (phone.CallRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[operationID]
	if !ok {
		return phone.CallRecord{}, phone.ErrNotFound
	}
	return rec, nil
}

func (s *memStore) ClaimCall(_ context.Context, rec phone.CallRecord) (phone.CallRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.records[rec.OperationID]; ok {
		return current, false, nil
	}
	s.records[rec.OperationID] = rec
	return rec, true, nil
}

func (s *memStore) PutCall(_ context.Context, rec phone.CallRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[rec.OperationID] = rec
	return nil
}

func (s *memStore) GetCallByProviderID(_ context.Context, providerCallID string) (phone.CallRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.records {
		if rec.ProviderCallID == providerCallID {
			return rec, nil
		}
	}
	return phone.CallRecord{}, phone.ErrNotFound
}

func (s *memStore) seed(rec phone.CallRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[rec.OperationID] = rec
}

type memClock struct{ now time.Time }

func (c memClock) Now() time.Time { return c.now }

func TestConformance(t *testing.T) {
	now := time.Date(2026, 8, 20, 10, 0, 0, 0, time.UTC)
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)

	numberRef := phone.PackNumber(phone.Number{E164: "+13025550123"})

	// get_call reads a call the task already placed: seed both the store
	// (ownership) and the fake (the readable state).
	const seededCallID = "call_seed"
	srv.SeedCall(seededCallID, "ended", "the supplier confirmed the delay")

	newDescriptor := func(t *testing.T) provider.Descriptor {
		store := newMemStore()
		store.seed(phone.CallRecord{
			OperationID:    "exec:t-conformance:seed:0",
			TaskID:         "t-conformance",
			Ref:            numberRef,
			Status:         phone.CallRegistered,
			ProviderCallID: seededCallID,
		})
		p, err := phone.New(phone.Config{
			APIKey:            retelltest.APIKey,
			BaseURL:           srv.URL(),
			VoiceAgentID:      "agent_default",
			VoiceAgentVersion: 3,
			Store:             store,
			Clock:             memClock{now: now},
		})
		if err != nil {
			t.Fatal(err)
		}
		return p.Descriptor()
	}

	providertest.RunProvider(t, providertest.Spec{
		New:        newDescriptor,
		Dispatches: srv.Dispatches,
		Now:        now,
		Executions: map[string]shadway.Execution{
			phone.ActionCall: {
				Action: shadway.Action{Name: phone.ActionCall, Params: map[string]any{
					"phone_number": "+14155550100",
					"objective":    "confirm the shipment date with the supplier",
				}},
				Credentials:    shadway.Credentials{Ref: numberRef},
				IdempotencyKey: "exec:t-conformance:0:0",
			},
			phone.ActionGetCall: {
				Action: shadway.Action{Name: phone.ActionGetCall, Params: map[string]any{
					"call_id": seededCallID,
				}},
				Credentials:    shadway.Credentials{Ref: numberRef},
				IdempotencyKey: "exec:t-conformance:1:0",
			},
		},
		Deliveries: func(t *testing.T) []providertest.Delivery {
			started := []byte(`{"event":"call_started","call":{"call_id":"call_1",` +
				`"call_status":"ongoing","direction":"outbound",` +
				`"from_number":"+13025550123","to_number":"+14155550100",` +
				`"metadata":{"shadway_operation_id":"exec:t-conformance:0:0"}}}`)
			ended := []byte(`{"event":"call_ended","call":{"call_id":"call_1",` +
				`"call_status":"ended","direction":"outbound",` +
				`"from_number":"+13025550123","to_number":"+14155550100",` +
				`"metadata":{"shadway_operation_id":"exec:t-conformance:0:0"}}}`)
			analyzed := []byte(`{"event":"call_analyzed","call":{"call_id":"call_1",` +
				`"call_status":"ended","direction":"outbound",` +
				`"from_number":"+13025550123","to_number":"+14155550100",` +
				`"call_analysis":{"call_summary":"the supplier confirmed the delay"}}}`)
			return []providertest.Delivery{
				{Header: srv.SignDelivery(started, now), Body: started},
				{Header: srv.SignDelivery(ended, now), Body: ended},
				{Header: srv.SignDelivery(analyzed, now), Body: analyzed},
			}
		},
	})
}
