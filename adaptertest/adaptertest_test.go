package adaptertest_test

import (
	"context"
	"strconv"
	"sync"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/adaptertest"
	"github.com/shadwayhq/shadway-runtime/agent"
	"github.com/shadwayhq/shadway-runtime/ingress"
)

type storageKey struct {
	kind  string
	scope string
	id    string
}

type memoryState struct {
	mu     sync.Mutex
	values map[storageKey]string
}

func newMemoryState() *memoryState {
	return &memoryState{values: make(map[storageKey]string)}
}

func (s *memoryState) insert(key storageKey, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.values[key]; !exists {
		s.values[key] = value
	}
}

func (s *memoryState) count(key storageKey) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.values[key]; exists {
		return 1
	}
	return 0
}

func (s *memoryState) value(key storageKey) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.values[key]
}

type memoryAgentRecorder struct{ state *memoryState }

func (r *memoryAgentRecorder) Record(_ context.Context, taskID string, ev agent.Event) error {
	r.state.insert(storageKey{kind: "agent", scope: taskID, id: ev.ID}, ev.Note)
	return nil
}

type memoryContextRecorder struct{ state *memoryState }

func (r *memoryContextRecorder) RecordContext(_ context.Context, cc agent.CompiledContext) error {
	r.state.insert(storageKey{kind: "context", id: cc.ID}, cc.Prompt.Meta["fingerprint"])
	return nil
}

type memoryIngressRecorder struct{ state *memoryState }

func (r *memoryIngressRecorder) Record(_ context.Context, ev shadway.ExternalEvent) error {
	fingerprint, _ := ev.Payload["fingerprint"].(string)
	r.state.insert(storageKey{kind: "ingress", scope: ev.Provider, id: ev.ProviderEventID}, fingerprint)
	return nil
}

type memoryNotifier struct{ state *memoryState }

func (n *memoryNotifier) Notify(_ context.Context, note shadway.Notification) error {
	n.state.insert(storageKey{kind: "notification", id: note.IdempotencyKey}, note.Body)
	return nil
}

type memoryWaker struct{ state *memoryState }

func (w *memoryWaker) Wake(taskID, _ string, messageID string, sig agent.Signal) error {
	w.state.insert(storageKey{kind: "wake", scope: taskID, id: messageID}, sig.Note)
	return nil
}

func TestMemorySinksConform(t *testing.T) {
	t.Run("agent_recorder", func(t *testing.T) {
		adaptertest.RunAgentRecorder(t, adaptertest.AgentRecorderSpec{
			New: func(testing.TB) agent.Recorder {
				return &memoryAgentRecorder{state: newMemoryState()}
			},
			Reopen: func(_ testing.TB, current agent.Recorder) agent.Recorder {
				return &memoryAgentRecorder{state: current.(*memoryAgentRecorder).state}
			},
			Count: func(_ context.Context, current agent.Recorder, taskID, eventID string) (int, error) {
				return current.(*memoryAgentRecorder).state.count(storageKey{kind: "agent", scope: taskID, id: eventID}), nil
			},
			Fingerprint: func(_ context.Context, current agent.Recorder, taskID, eventID string) (string, error) {
				return current.(*memoryAgentRecorder).state.value(storageKey{kind: "agent", scope: taskID, id: eventID}), nil
			},
		})
	})

	t.Run("context_recorder", func(t *testing.T) {
		adaptertest.RunContextRecorder(t, adaptertest.ContextRecorderSpec{
			New: func(testing.TB) agent.ContextRecorder {
				return &memoryContextRecorder{state: newMemoryState()}
			},
			Reopen: func(_ testing.TB, current agent.ContextRecorder) agent.ContextRecorder {
				return &memoryContextRecorder{state: current.(*memoryContextRecorder).state}
			},
			Count: func(_ context.Context, current agent.ContextRecorder, _, contextID string) (int, error) {
				return current.(*memoryContextRecorder).state.count(storageKey{kind: "context", id: contextID}), nil
			},
			Fingerprint: func(_ context.Context, current agent.ContextRecorder, _, contextID string) (string, error) {
				return current.(*memoryContextRecorder).state.value(storageKey{kind: "context", id: contextID}), nil
			},
		})
	})

	t.Run("ingress_recorder", func(t *testing.T) {
		adaptertest.RunIngressRecorder(t, adaptertest.IngressRecorderSpec{
			New: func(testing.TB) ingress.Recorder {
				return &memoryIngressRecorder{state: newMemoryState()}
			},
			Reopen: func(_ testing.TB, current ingress.Recorder) ingress.Recorder {
				return &memoryIngressRecorder{state: current.(*memoryIngressRecorder).state}
			},
			Count: func(_ context.Context, current ingress.Recorder, provider, eventID string) (int, error) {
				return current.(*memoryIngressRecorder).state.count(storageKey{kind: "ingress", scope: provider, id: eventID}), nil
			},
			Fingerprint: func(_ context.Context, current ingress.Recorder, provider, eventID string) (string, error) {
				return current.(*memoryIngressRecorder).state.value(storageKey{kind: "ingress", scope: provider, id: eventID}), nil
			},
		})
	})

	t.Run("notifier", func(t *testing.T) {
		adaptertest.RunNotifier(t, adaptertest.NotifierSpec{
			New: func(testing.TB) shadway.Notifier {
				return &memoryNotifier{state: newMemoryState()}
			},
			Reopen: func(_ testing.TB, current shadway.Notifier) shadway.Notifier {
				return &memoryNotifier{state: current.(*memoryNotifier).state}
			},
			Count: func(_ context.Context, current shadway.Notifier, key string) (int, error) {
				return current.(*memoryNotifier).state.count(storageKey{kind: "notification", id: key}), nil
			},
			Fingerprint: func(_ context.Context, current shadway.Notifier, key string) (string, error) {
				return current.(*memoryNotifier).state.value(storageKey{kind: "notification", id: key}), nil
			},
		})
	})

	t.Run("waker", func(t *testing.T) {
		adaptertest.RunWaker(t, adaptertest.WakerSpec{
			New: func(testing.TB) ingress.Waker {
				return &memoryWaker{state: newMemoryState()}
			},
			Reopen: func(_ testing.TB, current ingress.Waker) ingress.Waker {
				return &memoryWaker{state: current.(*memoryWaker).state}
			},
			Count: func(_ context.Context, current ingress.Waker, taskID, messageID string) (int, error) {
				return current.(*memoryWaker).state.count(storageKey{kind: "wake", scope: taskID, id: messageID}), nil
			},
			Fingerprint: func(_ context.Context, current ingress.Waker, taskID, messageID string) (string, error) {
				return current.(*memoryWaker).state.value(storageKey{kind: "wake", scope: taskID, id: messageID}), nil
			},
		})
	})
}

type dedupeKey struct {
	provider string
	eventID  string
}

type lease struct {
	state   ingress.ClaimState
	token   string
	expired bool
}

type memoryDedupeState struct {
	mu      sync.Mutex
	next    int
	records map[dedupeKey]lease
}

type memoryDedupe struct{ state *memoryDedupeState }

func newMemoryDedupe() *memoryDedupe {
	return &memoryDedupe{state: &memoryDedupeState{records: make(map[dedupeKey]lease)}}
}

func (d *memoryDedupe) Claim(_ context.Context, provider, eventID string) (ingress.Claim, error) {
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	key := dedupeKey{provider: provider, eventID: eventID}
	current, exists := d.state.records[key]
	if exists && current.state == ingress.ClaimCompleted {
		return ingress.Claim{State: ingress.ClaimCompleted}, nil
	}
	if exists && !current.expired {
		return ingress.Claim{State: ingress.ClaimBusy}, nil
	}
	d.state.next++
	token := "lease-" + strconv.Itoa(d.state.next)
	d.state.records[key] = lease{state: ingress.ClaimBusy, token: token}
	return ingress.Claim{State: ingress.ClaimAcquired, Token: token}, nil
}

func (d *memoryDedupe) Complete(_ context.Context, provider, eventID, token string) error {
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	key := dedupeKey{provider: provider, eventID: eventID}
	current, exists := d.state.records[key]
	if exists && current.state == ingress.ClaimBusy && !current.expired && current.token == token {
		d.state.records[key] = lease{state: ingress.ClaimCompleted}
	}
	return nil
}

func (d *memoryDedupe) Release(_ context.Context, provider, eventID, token string) error {
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	key := dedupeKey{provider: provider, eventID: eventID}
	current, exists := d.state.records[key]
	if exists && current.state == ingress.ClaimBusy && !current.expired && current.token == token {
		delete(d.state.records, key)
	}
	return nil
}

func (d *memoryDedupe) expire(provider, eventID, token string) {
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	key := dedupeKey{provider: provider, eventID: eventID}
	current, exists := d.state.records[key]
	if exists && current.state == ingress.ClaimBusy && current.token == token {
		current.expired = true
		d.state.records[key] = current
	}
}

func TestMemoryDedupeConforms(t *testing.T) {
	adaptertest.RunDedupe(t, adaptertest.DedupeSpec{
		New: func(testing.TB) ingress.Dedupe { return newMemoryDedupe() },
		Reopen: func(_ testing.TB, current ingress.Dedupe) ingress.Dedupe {
			return &memoryDedupe{state: current.(*memoryDedupe).state}
		},
		ExpireLease: func(_ testing.TB, current ingress.Dedupe, provider, eventID, token string) {
			current.(*memoryDedupe).expire(provider, eventID, token)
		},
	})
}
