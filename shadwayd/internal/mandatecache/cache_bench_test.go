package mandatecache

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

// BenchmarkVerify compares what an authority check pays for the signed mandate
// without the cache (decode and verify every time, as the guards did before)
// against a cache hit. The database read is excluded from both.
func BenchmarkVerify(b *testing.B) {
	sig := testSigner(b)
	doc := signedDoc(b, sig, "mnd_bench", "wire_money", "account.delete")
	load := func(context.Context) ([]byte, error) { return doc, nil }

	b.Run("uncached decode and verify", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var m shadway.Mandate
			if err := json.Unmarshal(doc, &m); err != nil {
				b.Fatal(err)
			}
			if err := m.Verify(sig); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("cache hit", func(b *testing.B) {
		c := New(sig, 0)
		key := Key{MandateID: "mnd_bench", Version: 1}
		if _, err := c.Verified(context.Background(), key, load); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		for b.Loop() {
			if _, err := c.Verified(context.Background(), key, load); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("cache hit parallel", func(b *testing.B) {
		c := New(sig, 0)
		key := Key{MandateID: "mnd_bench", Version: 1}
		if _, err := c.Verified(context.Background(), key, load); err != nil {
			b.Fatal(err)
		}
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, err := c.Verified(context.Background(), key, load); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
}
