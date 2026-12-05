package modelcatalog

import (
	"slices"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/billing/metronome"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

func standard(t *testing.T) *Catalog {
	t.Helper()
	c, err := Parse(metronome.StandardCatalog)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func ptr(s string) *string { return &s }

func TestPricesComeFromTheRateCard(t *testing.T) {
	c := standard(t)
	cases := []struct {
		id   string
		want Pricing
	}{
		{id: "anthropic/claude-sonnet-4-5", want: Pricing{Input: "3.00", Output: "15.00", CacheRead: ptr("0.30"), CacheWrite5m: ptr("3.75"), CacheWrite1h: ptr("6.00")}},
		{id: "anthropic/claude-fable-5-1", want: Pricing{Input: "10.00", Output: "50.00", CacheRead: ptr("0.25"), CacheWrite5m: ptr("12.50"), CacheWrite1h: ptr("20.00")}},
		{id: "openrouter/z-ai/glm-5.3", want: Pricing{Input: "0.84", Output: "2.64", CacheRead: ptr("0.156")}},
		{id: "openrouter/openai/gpt-6-luna", want: Pricing{Input: "0.10", Output: "0.50", CacheRead: ptr("0.01"), CacheWrite5m: ptr("0.125")}},
		{id: "anthropic/claude-haiku-5-5", want: Pricing{Input: "0.10", Output: "0.50", CacheRead: ptr("0.01"), CacheWrite5m: ptr("0.125"), CacheWrite1h: ptr("0.20")}},
		{id: "openrouter/anthropic/claude-haiku-5.5", want: Pricing{Input: "0.10", Output: "0.50", CacheRead: ptr("0.01"), CacheWrite5m: ptr("0.125"), CacheWrite1h: ptr("0.20")}},
		{id: "dashscope/qwen3-235b-a22b-instruct-2507", want: Pricing{Input: "0.23", Output: "0.92"}},
		{id: "dashscope/qwen3.8-flash", want: Pricing{Input: "0.14", Output: "0.42"}},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			m, ok := c.Lookup(tc.id)
			if !ok {
				t.Fatalf("%s is not in the catalog", tc.id)
			}
			if !equalPricing(m.Pricing, tc.want) {
				t.Fatalf("pricing = %s, want %s", describePricing(m.Pricing), describePricing(tc.want))
			}
		})
	}
}

func TestEveryRatedModelIsListedOnce(t *testing.T) {
	models := standard(t).Models()
	if len(models) != 20 {
		t.Fatalf("catalog has %d models, want the rate card's 20", len(models))
	}
	seen := map[string]bool{}
	for _, m := range models {
		if seen[m.ID] {
			t.Fatalf("%s listed twice", m.ID)
		}
		seen[m.ID] = true
	}
}

func TestNamesDevelopersAndFeatures(t *testing.T) {
	c := standard(t)
	vt := []modeldriver.Feature{modeldriver.FeatureVision, modeldriver.FeatureTools}
	tools := []modeldriver.Feature{modeldriver.FeatureTools}
	cases := []struct {
		id            string
		wantName      string
		wantDeveloper string
		wantVendor    string
		wantFeatures  []modeldriver.Feature
		wantLegacy    bool
	}{
		{id: "anthropic/claude-sonnet-4-5", wantName: "Claude Sonnet 4.5", wantDeveloper: "anthropic", wantVendor: "anthropic", wantFeatures: vt, wantLegacy: true},
		{id: "openrouter/anthropic/claude-sonnet-4.5", wantName: "Claude Sonnet 4.5", wantDeveloper: "anthropic", wantVendor: "openrouter", wantFeatures: vt, wantLegacy: true},
		{id: "anthropic/claude-haiku-4-5", wantName: "Claude Haiku 4.5", wantDeveloper: "anthropic", wantVendor: "anthropic", wantFeatures: vt, wantLegacy: true},
		{id: "anthropic/claude-haiku-5-5", wantName: "Claude Haiku 5.5", wantDeveloper: "anthropic", wantVendor: "anthropic", wantFeatures: vt},
		{id: "openrouter/anthropic/claude-haiku-5.5", wantName: "Claude Haiku 5.5", wantDeveloper: "anthropic", wantVendor: "openrouter", wantFeatures: vt},
		{id: "dashscope/qwen3-235b-a22b-instruct-2507", wantName: "Qwen3 235B Instruct", wantDeveloper: "alibaba", wantVendor: "dashscope", wantFeatures: tools, wantLegacy: true},
		{id: "dashscope/qwen3-235b-a22b-thinking-2507", wantName: "Qwen3 235B Thinking", wantDeveloper: "alibaba", wantVendor: "dashscope", wantFeatures: tools, wantLegacy: true},
		{id: "openrouter/openai/gpt-6-sol", wantName: "GPT-6 Sol", wantDeveloper: "openai", wantVendor: "openrouter", wantFeatures: vt},
		{id: "openrouter/z-ai/glm-5.3", wantName: "GLM-5.3", wantDeveloper: "zhipu", wantVendor: "openrouter", wantFeatures: tools},
		{id: "openrouter/deepseek/deepseek-v4.1-flash", wantName: "DeepSeek V4.1 Flash", wantDeveloper: "deepseek", wantVendor: "openrouter", wantFeatures: vt},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			m, ok := c.Lookup(tc.id)
			if !ok {
				t.Fatalf("%s is not in the catalog", tc.id)
			}
			if m.Name != tc.wantName || m.Developer != tc.wantDeveloper || m.Vendor != tc.wantVendor || m.Legacy != tc.wantLegacy || !slices.Equal(m.Features, tc.wantFeatures) {
				t.Fatalf("got %+v", m)
			}
		})
	}
}

func TestOrderIsCurrentByVendorThenLegacy(t *testing.T) {
	var ids []string
	legacySeen := false
	for _, m := range standard(t).Models() {
		if legacySeen && !m.Legacy {
			t.Fatalf("current model %s listed after a legacy model", m.ID)
		}
		legacySeen = legacySeen || m.Legacy
		if !m.Legacy {
			ids = append(ids, m.ID)
		}
	}
	want := []string{
		"anthropic/claude-fable-5-1", "anthropic/claude-opus-5-5", "anthropic/claude-sonnet-5", "anthropic/claude-haiku-5-5",
		"openrouter/openai/gpt-6-astra", "openrouter/openai/gpt-6-sol", "openrouter/openai/gpt-6-luna",
		"openrouter/anthropic/claude-haiku-5.5",
		"openrouter/deepseek/deepseek-v4.1-flash", "openrouter/z-ai/glm-5.3",
		"dashscope/qwen3.8-max", "dashscope/qwen3.8-flash",
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("current order = %v, want %v", ids, want)
	}
}

func TestUnlistedModelFallsBackToItsRawID(t *testing.T) {
	raw := []byte(`{"meters":[
	 {"meter":"model_uncached_input_tokens","rates":[{"group":{"adapter":"openrouter","model":"qwen/qwen9"},"price_cents":0.5}]},
	 {"meter":"model_output_tokens","rates":[{"group":{"adapter":"openrouter","model":"qwen/qwen9"},"price_cents":1}]}]}`)
	c, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	m, _ := c.Lookup("openrouter/qwen/qwen9")
	if m.Name != "qwen/qwen9" || m.Developer != DeveloperAlibaba || m.Legacy || len(m.Features) != 0 {
		t.Fatalf("got %+v", m)
	}
	if m.Pricing.Input != "0.005" || m.Pricing.Output != "0.01" {
		t.Fatalf("pricing = %+v", m.Pricing)
	}
}

func TestParseRejectsHalfPricedModels(t *testing.T) {
	raw := []byte(`{"meters":[{"meter":"model_uncached_input_tokens","rates":[{"group":{"adapter":"anthropic","model":"x"},"price_cents":1}]}]}`)
	if _, err := Parse(raw); err == nil {
		t.Fatal("a model with no output rate was accepted")
	}
}

func TestCentsToDollars(t *testing.T) {
	cases := []struct {
		cents string
		want  string
	}{
		{cents: "300", want: "3.00"},
		{cents: "1500", want: "15.00"},
		{cents: "23", want: "0.23"},
		{cents: "1", want: "0.01"},
		{cents: "12.5", want: "0.125"},
		{cents: "15.6", want: "0.156"},
		{cents: "0.5", want: "0.005"},
		{cents: "0", want: "0.00"},
		{cents: "100000", want: "1000.00"},
	}
	for _, tc := range cases {
		got, err := centsToDollars(tc.cents)
		if err != nil || got != tc.want {
			t.Errorf("centsToDollars(%q) = %q, %v; want %q", tc.cents, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "1e2", "-5", "1.2.3", ".5"} {
		if _, err := centsToDollars(bad); err == nil {
			t.Errorf("centsToDollars(%q) accepted", bad)
		}
	}
}

func equalPricing(a, b Pricing) bool {
	eq := func(x, y *string) bool { return (x == nil) == (y == nil) && (x == nil || *x == *y) }
	return a.Input == b.Input && a.Output == b.Output && eq(a.CacheRead, b.CacheRead) && eq(a.CacheWrite5m, b.CacheWrite5m) && eq(a.CacheWrite1h, b.CacheWrite1h)
}

func describePricing(p Pricing) string {
	s := func(x *string) string {
		if x == nil {
			return "null"
		}
		return *x
	}
	return p.Input + "/" + p.Output + "/" + s(p.CacheRead) + "/" + s(p.CacheWrite5m) + "/" + s(p.CacheWrite1h)
}
