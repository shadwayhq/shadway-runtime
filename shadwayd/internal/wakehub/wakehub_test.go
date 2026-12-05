package wakehub

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

func woke(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	case <-time.After(200 * time.Millisecond):
		return false
	}
}

// TestRouting proves each notification wakes exactly the keys it names.
func TestRouting(t *testing.T) {
	cases := []struct {
		name     string
		note     storage.Notification
		wantWake []string
	}{
		{
			name:     "event wakes its mandate and workspace",
			note:     storage.Notification{Channel: storage.ChannelEventAppended, Payload: "org_a|live|mnd_1"},
			wantWake: []string{"mandate", "workspace"},
		},
		{
			name:     "event in another mode wakes nothing here",
			note:     storage.Notification{Channel: storage.ChannelEventAppended, Payload: "org_a|test|mnd_1"},
			wantWake: nil,
		},
		{
			name:     "thread change wakes the thread",
			note:     storage.Notification{Channel: storage.ChannelThreadChanged, Payload: "thr_1"},
			wantWake: []string{"thread"},
		},
		{
			name:     "malformed payload wakes nothing",
			note:     storage.Notification{Channel: storage.ChannelEventAppended, Payload: "org_a"},
			wantWake: nil,
		},
		{
			name:     "unknown channel wakes nothing",
			note:     storage.Notification{Channel: "admission_policy_changed", Payload: "org_a|live"},
			wantWake: nil,
		},
		{
			name:     "resubscribe wakes everyone",
			note:     storage.Notification{Channel: storage.ListenerResubscribed},
			wantWake: []string{"mandate", "workspace", "thread", "other"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			notes := make(chan storage.Notification)
			h := New(notes, DefaultRoutes())
			defer h.Close()
			keys := map[string]string{
				"mandate":   MandateEventsKey("org_a", "live", "mnd_1"),
				"workspace": WorkspaceEventsKey("org_a", "live"),
				"thread":    ThreadKey("thr_1"),
				"other":     MandateEventsKey("org_b", "live", "mnd_2"),
			}
			wakes := make(map[string]<-chan struct{}, len(keys))
			for name, key := range keys {
				ch, cancel := h.Subscribe(key)
				defer cancel()
				wakes[name] = ch
			}
			notes <- tc.note
			for name, ch := range wakes {
				want := slices.Contains(tc.wantWake, name)
				if got := woke(ch); got != want {
					t.Errorf("%s woke = %v, want %v", name, got, want)
				}
			}
		})
	}
}

// TestWakesCoalesce proves a burst of notifications leaves one pending wake
// rather than blocking the router or queueing reads.
func TestWakesCoalesce(t *testing.T) {
	notes := make(chan storage.Notification)
	h := New(notes, DefaultRoutes())
	defer h.Close()
	ch, cancel := h.Subscribe(ThreadKey("thr_1"))
	defer cancel()
	for i := 0; i < 50; i++ {
		notes <- storage.Notification{Channel: storage.ChannelThreadChanged, Payload: "thr_1"}
	}
	if !woke(ch) {
		t.Fatal("no wake after a burst")
	}
	select {
	case <-ch:
		t.Fatal("a burst left more than one pending wake")
	default:
	}
}

// TestCancelUnsubscribes proves a cancelled subscription is forgotten and a
// second cancel is harmless.
func TestCancelUnsubscribes(t *testing.T) {
	notes := make(chan storage.Notification)
	h := New(notes, DefaultRoutes())
	defer h.Close()
	_, cancel := h.Subscribe(ThreadKey("thr_1"))
	if h.Subscribers() != 1 {
		t.Fatalf("subscribers = %d, want 1", h.Subscribers())
	}
	cancel()
	cancel()
	if h.Subscribers() != 0 {
		t.Fatalf("subscribers = %d after cancel, want 0", h.Subscribers())
	}
}

// TestFanOutConcurrent subscribes and cancels from many goroutines while
// notifications flow; under -race it proves the bookkeeping is safe.
func TestFanOutConcurrent(t *testing.T) {
	notes := make(chan storage.Notification)
	h := New(notes, DefaultRoutes())
	defer h.Close()
	stop := make(chan struct{})
	var feeder sync.WaitGroup
	feeder.Add(1)
	go func() {
		defer feeder.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case notes <- storage.Notification{Channel: storage.ChannelEventAppended, Payload: fmt.Sprintf("org|live|mnd_%d", i%10)}:
			}
		}
	}()
	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 100; i++ {
				_, cancel := h.Subscribe(MandateEventsKey("org", "live", fmt.Sprintf("mnd_%d", (g+i)%10)))
				cancel()
			}
		}(g)
	}
	wg.Wait()
	close(stop)
	feeder.Wait()
	if h.Subscribers() != 0 {
		t.Fatalf("subscribers = %d, want 0", h.Subscribers())
	}
}

// TestCloseStopsWhenSourceCloses proves the loop exits when its source does,
// so Close never hangs on a stopped listener.
func TestCloseStopsWhenSourceCloses(t *testing.T) {
	notes := make(chan storage.Notification)
	h := New(notes, DefaultRoutes())
	close(notes)
	done := make(chan struct{})
	go func() { h.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close hung after the source closed")
	}
}
