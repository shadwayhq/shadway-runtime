package rulewriter

import (
	"context"
	"os"
	"strconv"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/models/openrouter"
)

// TestHoursEvals checks the real model reads a time limit the right way
// round: the hours are when the change is allowed. It costs money and needs a
// provider, so it runs only when SHADWAYD_CHAT_EVALS=1.
func TestHoursEvals(t *testing.T) {
	key := os.Getenv("SHADWAYD_OPENROUTER_API_KEY")
	if os.Getenv("SHADWAYD_CHAT_EVALS") != "1" || key == "" {
		t.Skip("set SHADWAYD_CHAT_EVALS=1 and SHADWAYD_OPENROUTER_API_KEY to run against the real model")
	}
	order, err := openrouter.ParseProviderOrder(openrouter.DefaultProviderOrder)
	if err != nil {
		t.Fatal(err)
	}
	driver, err := openrouter.New(key, openrouter.WithProviderOrder(order),
		openrouter.WithModelFeatures(map[string][]modeldriver.Feature{"deepseek/deepseek-v4.1-flash": {modeldriver.FeatureTools}}))
	if err != nil {
		t.Fatal(err)
	}
	registry := modeldriver.NewRegistry()
	registry.Register("openrouter", driver)
	w, err := New(registry, "openrouter/deepseek/deepseek-v4.1-flash")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		sentence   string
		start, end int
	}{
		{"Never call anyone before 9am their time.", 9 * 60, 24 * 60},
		{"Never call anyone after 8pm their time.", 0, 20 * 60},
		{"Only call people between 9 and 6 their time.", 9 * 60, 18 * 60},
	}
	for _, tc := range cases {
		for run := 1; run <= 3; run++ {
			t.Run(tc.sentence+"/"+strconv.Itoa(run), func(t *testing.T) {
				d, err := w.Write(context.Background(), tc.sentence, Workspace{Name: "Acme", Currency: "usd"})
				if err != nil {
					t.Fatal(err)
				}
				h := d.Rule.Conditions.Outside
				if h == nil || h.StartMinute != tc.start || h.EndMinute != tc.end {
					t.Fatalf("hours = %+v, want allowed %d to %d", h, tc.start, tc.end)
				}
			})
		}
	}
}
