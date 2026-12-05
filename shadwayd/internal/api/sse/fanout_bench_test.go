package sse

import (
	"fmt"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
)

// BenchmarkStreamFanOut measures SSE event latency end to end over HTTP: one
// event is appended, its notification is sent, and the iteration ends when
// every open workspace stream has written the frame. The backstop is an hour,
// so only the wake path delivers.
func BenchmarkStreamFanOut(b *testing.B) {
	for _, n := range []int{1, 50, 200} {
		b.Run(fmt.Sprintf("%d streams", n), func(b *testing.B) {
			h, notes, hub := newWakeHarness(b, time.Hour)
			readers := make([]func() frame, n)
			for i := range readers {
				_, r := h.open(b, "/v1/events/stream", nil)
				readers[i] = func() frame { return readFrame(b, r) }
			}
			waitSubscribed(b, hub, n)
			seq := int64(0)
			done := make(chan struct{}, n)
			b.ResetTimer()
			for b.Loop() {
				seq++
				h.events.append(seq)
				for _, read := range readers {
					go func() { read(); done <- struct{}{} }()
				}
				notes <- storage.Notification{Channel: storage.ChannelEventAppended, Payload: testOrg + "|test|" + testMandate}
				for range n {
					<-done
				}
			}
		})
	}
}
