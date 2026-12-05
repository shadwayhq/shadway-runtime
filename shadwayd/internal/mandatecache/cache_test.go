package mandatecache

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/signer"
)

func testSigner(t testing.TB) shadway.Signer {
	t.Helper()
	key, err := signer.Generate()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := signer.New("k1", map[string]ed25519.PrivateKey{"k1": key})
	if err != nil {
		t.Fatal(err)
	}
	return sig
}

func signedDoc(t testing.TB, sig shadway.Signer, id string, prohibitions ...string) []byte {
	t.Helper()
	m, err := shadway.Mandate{
		ID: id, Version: 1, TaskID: id, Principal: "org_test", Subject: "someone",
		Capabilities: []string{"email"},
		Allow:        []shadway.Rule{{ID: "allow-email.send", Action: "email.send"}},
		Prohibitions: prohibitions,
		ExpiresAt:    time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC),
		OnBoundary:   shadway.BoundaryPause,
	}.Sign(sig)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return doc
}

// countingLoader returns doc and counts how often the cache asked for it.
func countingLoader(doc []byte, calls *atomic.Int64) Loader {
	return func(context.Context) ([]byte, error) {
		calls.Add(1)
		return doc, nil
	}
}

// TestVerifiedOutcomes proves each kind of document gets the right answer, and
// that both answers — verified and unverifiable — are computed once per key.
func TestVerifiedOutcomes(t *testing.T) {
	sig := testSigner(t)
	good := signedDoc(t, sig, "mnd_good", "wire_money")

	var tampered shadway.Mandate
	if err := json.Unmarshal(good, &tampered); err != nil {
		t.Fatal(err)
	}
	tampered.Prohibitions = nil // widen authority after signing
	tamperedDoc, err := json.Marshal(tampered)
	if err != nil {
		t.Fatal(err)
	}

	otherSigner := testSigner(t)
	foreign := signedDoc(t, otherSigner, "mnd_foreign")

	cases := []struct {
		name           string
		doc            []byte
		wantUnverified bool
	}{
		{name: "valid signature", doc: good},
		{name: "tampered after signing", doc: tamperedDoc, wantUnverified: true},
		{name: "signed by another key", doc: foreign, wantUnverified: true},
		{name: "not a mandate", doc: []byte(`{"id":`), wantUnverified: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := New(sig, 8)
			var calls atomic.Int64
			key := Key{MandateID: "mnd", Version: 1}
			for i := 0; i < 3; i++ {
				_, err := c.Verified(context.Background(), key, countingLoader(tc.doc, &calls))
				if got := errors.Is(err, ErrUnverified); got != tc.wantUnverified {
					t.Fatalf("attempt %d: unverified = %v (err %v), want %v", i, got, err, tc.wantUnverified)
				}
			}
			if calls.Load() != 1 {
				t.Fatalf("loader called %d times, want 1", calls.Load())
			}
			if hits, misses := c.Stats(); hits != 2 || misses != 1 {
				t.Fatalf("hits, misses = %d, %d; want 2, 1", hits, misses)
			}
		})
	}
}

// TestVerifiedNewVersionIsANewKey proves an amendment (a new config version) is
// never answered from the previous version's entry.
func TestVerifiedNewVersionIsANewKey(t *testing.T) {
	sig := testSigner(t)
	c := New(sig, 8)
	var calls atomic.Int64
	v1 := signedDoc(t, sig, "mnd_a")
	v2 := signedDoc(t, sig, "mnd_a", "wire_money")

	m, err := c.Verified(context.Background(), Key{MandateID: "mnd_a", Version: 1}, countingLoader(v1, &calls))
	if err != nil || len(m.Prohibitions) != 0 {
		t.Fatalf("v1 = %v, %v; want no prohibitions", m.Prohibitions, err)
	}
	m, err = c.Verified(context.Background(), Key{MandateID: "mnd_a", Version: 2}, countingLoader(v2, &calls))
	if err != nil || len(m.Prohibitions) != 1 {
		t.Fatalf("v2 = %v, %v; want the amended prohibition", m.Prohibitions, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("loader called %d times, want 2 (one per version)", calls.Load())
	}
}

// TestVerifiedLoaderErrorIsNotCached proves a transient load failure is retried
// on the next call rather than remembered.
func TestVerifiedLoaderErrorIsNotCached(t *testing.T) {
	sig := testSigner(t)
	c := New(sig, 8)
	key := Key{MandateID: "mnd_b", Version: 1}
	boom := errors.New("connection reset")
	if _, err := c.Verified(context.Background(), key, func(context.Context) ([]byte, error) { return nil, boom }); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the loader's error", err)
	}
	if c.Len() != 0 {
		t.Fatalf("len = %d after a load failure, want 0", c.Len())
	}
	var calls atomic.Int64
	if _, err := c.Verified(context.Background(), key, countingLoader(signedDoc(t, sig, "mnd_b"), &calls)); err != nil {
		t.Fatalf("retry = %v, want success", err)
	}
}

// TestEvictsLeastRecentlyUsed proves the bound holds and a recently used entry
// survives while the coldest one is evicted.
func TestEvictsLeastRecentlyUsed(t *testing.T) {
	sig := testSigner(t)
	c := New(sig, 2)
	var calls atomic.Int64
	doc := signedDoc(t, sig, "mnd_c")
	ctx := context.Background()
	k1 := Key{MandateID: "mnd_c", Version: 1}
	k2 := Key{MandateID: "mnd_c", Version: 2}
	k3 := Key{MandateID: "mnd_c", Version: 3}

	for _, k := range []Key{k1, k2, k1, k3} { // k1 is touched after k2, so k2 is coldest
		if _, err := c.Verified(ctx, k, countingLoader(doc, &calls)); err != nil {
			t.Fatal(err)
		}
	}
	if c.Len() != 2 {
		t.Fatalf("len = %d, want 2", c.Len())
	}
	before := calls.Load()
	if _, err := c.Verified(ctx, k1, countingLoader(doc, &calls)); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != before {
		t.Fatal("k1 was evicted, want it kept as recently used")
	}
	if _, err := c.Verified(ctx, k2, countingLoader(doc, &calls)); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != before+1 {
		t.Fatal("k2 was still cached, want it evicted as least recently used")
	}
}

// TestConcurrentUse hammers the cache from many goroutines over more keys than
// it holds; run under -race it proves the LRU bookkeeping is safe.
func TestConcurrentUse(t *testing.T) {
	sig := testSigner(t)
	c := New(sig, 16)
	docs := make([][]byte, 32)
	for i := range docs {
		docs[i] = signedDoc(t, sig, fmt.Sprintf("mnd_%d", i))
	}
	var (
		wg    sync.WaitGroup
		calls atomic.Int64
		fails atomic.Int64
	)
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				n := (g*7 + i) % len(docs)
				m, err := c.Verified(context.Background(), Key{MandateID: fmt.Sprintf("mnd_%d", n), Version: 1}, countingLoader(docs[n], &calls))
				if err != nil || m.ID != fmt.Sprintf("mnd_%d", n) {
					fails.Add(1)
				}
			}
		}(g)
	}
	wg.Wait()
	if fails.Load() != 0 {
		t.Fatalf("%d lookups returned the wrong mandate or an error", fails.Load())
	}
	if c.Len() > 16 {
		t.Fatalf("len = %d, want at most 16", c.Len())
	}
}
