package discovery

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/storage"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/models/openrouter"
)

// TestLiveDiscovery runs the real model pipeline over every test mailbox and
// checks the suggestions a person would see. It costs a few cents a run, so
// it only runs when DISCOVERY_LIVE_OPENROUTER_KEY is set:
//
//	DISCOVERY_LIVE_OPENROUTER_KEY=... DISCOVERY_LIVE_RUNS=3 go test ./internal/discovery -run TestLiveDiscovery -v
func TestLiveDiscovery(t *testing.T) {
	key := os.Getenv("DISCOVERY_LIVE_OPENROUTER_KEY")
	if key == "" {
		t.Skip("set DISCOVERY_LIVE_OPENROUTER_KEY to run the live evaluation")
	}
	model := os.Getenv("DISCOVERY_LIVE_MODEL")
	if model == "" {
		model = "openrouter/deepseek/deepseek-v4.1-flash"
	}
	runs := 1
	if n, err := strconv.Atoi(os.Getenv("DISCOVERY_LIVE_RUNS")); err == nil && n > 0 {
		runs = n
	}
	order, err := openrouter.ParseProviderOrder(openrouter.DefaultProviderOrder)
	if err != nil {
		t.Fatal(err)
	}
	features := map[string][]modeldriver.Feature{strings.TrimPrefix(model, "openrouter/"): {modeldriver.FeatureTools}}
	driver, err := openrouter.New(key, openrouter.WithProviderOrder(order), openrouter.WithModelFeatures(features))
	if err != nil {
		t.Fatal(err)
	}
	registry := modeldriver.NewRegistry()
	registry.Register("openrouter", driver)
	m, err := NewModel(registry, model)
	if err != nil {
		t.Fatal(err)
	}
	r := &runner{model: m, log: slog.New(slog.NewTextHandler(io.Discard, nil)), now: func() time.Time { return fixtureNow }}

	for _, box := range allMailboxes() {
		t.Run(box.name, func(t *testing.T) {
			for run := 1; run <= runs; run++ {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
				res, err := readMail(ctx, box, readOptions{Concurrency: 2})
				if err != nil {
					cancel()
					t.Fatal(err)
				}
				a := analyze(res, fixtureNow)
				p := Profile{PersonName: box.display, PersonalEmail: IsPersonalDomain(domainOf(box.self))}
				started := time.Now()
				p = r.refineProfile(ctx, liveRow(box), p, res.Signatures, a.People)
				found := r.findJobs(ctx, a, p, fixtureNow)
				ready := r.chooseReady(ctx, p, a.People, found)
				cancel()

				t.Logf("run %d (%s) profile: %s, %s at %s", run, time.Since(started).Round(time.Second), p.PersonName, p.Title, p.Company)
				for _, j := range found {
					t.Logf("  found  %-55s | %s | %s", j.Title, j.Why, j.Length)
				}
				for _, j := range ready {
					t.Logf("  ready  %-55s | %s", j.Title, j.Why)
				}
				if box.expectNone && len(found) > 0 {
					t.Errorf("run %d: found %d jobs in a mailbox with no real work", run, len(found))
				}
				for _, j := range found {
					text := strings.ToLower(j.Title + " " + j.Why + " " + j.Prompt)
					for _, f := range box.forbidden {
						if containsWord(text, f) {
							t.Errorf("run %d: job %q mentions %q", run, j.Title, f)
						}
					}
				}
				for _, want := range box.expectFound {
					hit := false
					for _, j := range found {
						for _, w := range want {
							if strings.Contains(strings.ToLower(j.Title+" "+j.Why), w) {
								hit = true
							}
						}
					}
					if !hit {
						t.Errorf("run %d: no found job about %v", run, want)
					}
				}
				if len(ready) != 4 {
					t.Errorf("run %d: %d ready-made jobs, want 4", run, len(ready))
				}
			}
		})
	}
}

func liveRow(box *mailbox) storage.Discovery {
	return storage.Discovery{Email: box.self, DisplayName: box.display}
}

func containsWord(text, word string) bool {
	for _, w := range strings.FieldsFunc(text, splitWord) {
		if w == word {
			return true
		}
	}
	return false
}
