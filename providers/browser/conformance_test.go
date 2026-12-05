package browser_test

// The provider standard's acceptance test: providertest.RunProvider derives
// its assertions from the Descriptor itself — rejection fuzz from the declared
// vocabulary, replay proofs from the Idempotent flags — over the fake Steel
// backend. browser.run never dispatches to the vendor at all, so the
// dispatch counter proves the strongest form of the claim: zero, always.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/browser"
	"github.com/shadwayhq/shadway-runtime/providers/browser/internal/steeltest"
	"github.com/shadwayhq/shadway-runtime/providertest"
)

// memStore is an in-memory RunStore for the conformance run, minting run ids
// the way the production adapter does.
type memStore struct {
	mu      sync.Mutex
	records map[string]browser.RunRecord
	minted  int
}

func newMemStore() *memStore { return &memStore{records: make(map[string]browser.RunRecord)} }

func (s *memStore) GetRun(_ context.Context, operationID string) (browser.RunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[operationID]
	if !ok {
		return browser.RunRecord{}, browser.ErrNotFound
	}
	return rec, nil
}

func (s *memStore) ClaimRun(_ context.Context, rec browser.RunRecord) (browser.RunRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.records[rec.OperationID]; ok {
		return current, false, nil
	}
	s.minted++
	rec.RunID = mintedID(s.minted)
	s.records[rec.OperationID] = rec
	return rec, true, nil
}

// mints reports how many runs were durably created — browser.run's "backend
// effect" for the harness's dedupe-versus-resend counter, since the channel
// never dispatches to the vendor at all.
func (s *memStore) mints() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.minted
}

func (s *memStore) GetRunByID(_ context.Context, runID string) (browser.RunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.records {
		if rec.RunID == runID {
			return rec, nil
		}
	}
	return browser.RunRecord{}, browser.ErrNotFound
}

func (s *memStore) RequestCancel(_ context.Context, operationID string) (browser.RunRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[operationID]
	if !ok {
		return browser.RunRecord{}, browser.ErrNotFound
	}
	return rec, nil
}

func (s *memStore) seed(rec browser.RunRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[rec.OperationID] = rec
}

// mintedID builds a shape-valid brn_ id (Crockford base32 body).
func mintedID(n int) string {
	return "brn_0123456789ABCDEFGHJK" + string(rune('A'+n%26))
}

type memClock struct{ now time.Time }

func (c memClock) Now() time.Time { return c.now }

func TestConformance(t *testing.T) {
	now := time.Date(2026, 8, 20, 10, 0, 0, 0, time.UTC)
	srv := steeltest.NewServer()
	t.Cleanup(srv.Close)

	const seededRunID = "brn_0123456789ABCDEFGHJKSEED"

	store := newMemStore()
	newDescriptor := func(t *testing.T) provider.Descriptor {
		// get_run/cancel_run read a run the task already placed: seed ownership.
		store.seed(browser.RunRecord{
			OperationID:   "exec:t-conformance:seed:0",
			TaskID:        "t-conformance",
			RunID:         seededRunID,
			Status:        browser.RunRunning,
			StepsTaken:    3,
			CurrentURL:    "https://portal.example.com/orders",
			ResultSummary: "reading the order list",
		})
		p, err := browser.New(browser.Config{
			APIKey:  steeltest.APIKey,
			BaseURL: srv.URL(),
			Store:   store,
			Clock:   memClock{now: now},
		})
		if err != nil {
			t.Fatal(err)
		}
		return p.Descriptor()
	}

	// The effect counter is the store's run mints plus any vendor dispatch (the
	// latter must stay zero: the channel never talks to Steel).
	dispatches := func() int { return store.mints() + srv.Dispatches() }

	providertest.RunProvider(t, providertest.Spec{
		New:        newDescriptor,
		Dispatches: dispatches,
		Now:        now,
		Executions: map[string]shadway.Execution{
			browser.ActionRun: {
				Action: shadway.Action{Name: browser.ActionRun, Params: map[string]any{
					"objective": "find the current status of PO-1042 on the vendor portal",
					"start_url": "https://portal.example.com",
				}},
				Authority:      shadway.Authority{Prohibitions: []string{"do not purchase anything"}},
				IdempotencyKey: "exec:t-conformance:0:0",
			},
			browser.ActionGetRun: {
				Action: shadway.Action{Name: browser.ActionGetRun, Params: map[string]any{
					"run_id": seededRunID,
				}},
				IdempotencyKey: "exec:t-conformance:1:0",
			},
			browser.ActionCancelRun: {
				Action: shadway.Action{Name: browser.ActionCancelRun, Params: map[string]any{
					"run_id": seededRunID,
				}},
				IdempotencyKey: "exec:t-conformance:2:0",
			},
		},
	})
}
