package openaichat_test

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver/openaichat"
)

func TestCacheWriteDialects(t *testing.T) {
	cases := []struct{ name, details string }{
		{name: "openrouter", details: `{"cached_tokens":60,"cache_write_tokens":30}`},
		{name: "dashscope", details: `{"cached_tokens":60,"cache_creation_input_tokens":30}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{
   "prompt_tokens":100,"completion_tokens":5,"prompt_tokens_details":` + tc.details + `}}`
			comp, envelope, err := openaichat.Decode(tc.name, []byte(payload), nil)
			if err != nil || envelope != nil {
				t.Fatalf("decode error=%v envelope=%+v", err, envelope)
			}
			usage := comp.Usage
			if usage == nil || usage.UncachedInputTokens == nil || *usage.UncachedInputTokens != 10 || usage.CacheWriteTokens == nil || *usage.CacheWriteTokens != 30 {
				t.Fatalf("usage=%+v", usage)
			}
			if usage.CacheWrite5mTokens != nil || usage.CacheWrite1hTokens != nil {
				t.Fatal("unreported lifetime was invented")
			}
		})
	}
}

func TestCacheUsageRejectsInvalidCounts(t *testing.T) {
	cases := []struct{ name, details string }{
		{name: "read over total without writes", details: `{"cached_tokens":101}`},
		{name: "write over total without reads", details: `{"cache_write_tokens":101}`},
		{name: "over total", details: `{"cached_tokens":60,"cache_write_tokens":50}`},
		{name: "negative", details: `{"cached_tokens":-1,"cache_write_tokens":0}`},
		{name: "conflicting dialects", details: `{"cached_tokens":0,"cache_write_tokens":5,"cache_creation_input_tokens":6}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{
   "prompt_tokens":100,"completion_tokens":5,"prompt_tokens_details":` + tc.details + `}}`
			if _, _, err := openaichat.Decode("test", []byte(payload), nil); err == nil {
				t.Fatal("invalid accounting accepted")
			}
		})
	}
}

// An absent cache category is billed by the vendor as ordinary input, so the
// uncached (priced) quantity is always derived, while the absent category
// itself is never invented.
func TestUncachedInputIsAlwaysDerived(t *testing.T) {
	cases := []struct {
		name         string
		usage        string
		wantUncached int64
		wantCached   bool
	}{
		{name: "no details", usage: `"prompt_tokens":100,"completion_tokens":5`, wantUncached: 100},
		{name: "empty details", usage: `"prompt_tokens":100,"completion_tokens":5,"prompt_tokens_details":{}`, wantUncached: 100},
		{name: "reads only", usage: `"prompt_tokens":100,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":60}`, wantUncached: 40, wantCached: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{` + tc.usage + `}}`
			comp, _, err := openaichat.Decode("test", []byte(payload), nil)
			if err != nil {
				t.Fatal(err)
			}
			usage := comp.Usage
			if usage == nil || usage.UncachedInputTokens == nil || *usage.UncachedInputTokens != tc.wantUncached {
				t.Fatalf("usage=%+v, want %d uncached", usage, tc.wantUncached)
			}
			if usage.CacheWriteTokens != nil || (usage.CachedTokens != nil) != tc.wantCached {
				t.Fatalf("an unreported cache category was invented: %+v", usage)
			}
		})
	}
}
