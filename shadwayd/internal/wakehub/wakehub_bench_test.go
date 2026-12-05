package wakehub

import (
	"fmt"
	"sync"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// BenchmarkFanOut measures one event notification reaching every stream that
// follows its workspace, the SSE fan-out path, at several audience sizes. Each
// iteration waits until every subscriber has consumed its wake.
func BenchmarkFanOut(b *testing.B) {
	for _, n := range []int{1, 100, 1000} {
		b.Run(fmt.Sprintf("%d subscribers", n), func(b *testing.B) {
			notes := make(chan storage.Notification)
			h := New(notes, DefaultRoutes())
			defer h.Close()
			wakes := make([]<-chan struct{}, n)
			for i := range wakes {
				ch, cancel := h.Subscribe(WorkspaceEventsKey("org_bench", "live"))
				defer cancel()
				wakes[i] = ch
			}
			note := storage.Notification{Channel: storage.ChannelEventAppended, Payload: "org_bench|live|mnd_bench"}
			var wg sync.WaitGroup
			b.ReportAllocs()
			for b.Loop() {
				notes <- note
				wg.Add(n)
				for _, ch := range wakes {
					go func() { <-ch; wg.Done() }()
				}
				wg.Wait()
			}
		})
	}
}
