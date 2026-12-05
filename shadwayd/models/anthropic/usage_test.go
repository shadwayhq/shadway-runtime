package anthropic_test

import (
	"context"
	"io"
	"net/http"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

func TestUsagePreservesCacheCreationLifetimes(t *testing.T) {
	driver := newDriver(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"id":"msg_cache","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
   "usage":{"input_tokens":10,"output_tokens":3,"cache_read_input_tokens":50,
   "cache_creation_input_tokens":20,"cache_creation":{"ephemeral_5m_input_tokens":12,"ephemeral_1h_input_tokens":8}}}`)
	})
	comp, err := driver.Plan(context.Background(), modeldriver.Request{
		Model: "claude-test", Messages: []modeldriver.Message{{Role: modeldriver.RoleUser, Content: "test"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	usage := comp.Usage
	if usage == nil || usage.InputTokens != 10 || usage.OutputTokens != 3 {
		t.Fatalf("native usage=%+v", usage)
	}
	cases := []struct {
		name  string
		value *int64
		want  int64
	}{
		{name: "uncached", value: usage.UncachedInputTokens, want: 10},
		{name: "read", value: usage.CachedTokens, want: 50},
		{name: "write", value: usage.CacheWriteTokens, want: 20},
		{name: "5m", value: usage.CacheWrite5mTokens, want: 12},
		{name: "1h", value: usage.CacheWrite1hTokens, want: 8},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.value == nil || *tc.value != tc.want {
				t.Fatalf("quantity=%v want=%d", tc.value, tc.want)
			}
		})
	}
	if usage.CostNanoUSD != nil {
		t.Fatal("unreported provider cost became known")
	}
}

func TestUsageRejectsInconsistentCacheCreation(t *testing.T) {
	driver := newDriver(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"content":[],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1,
   "cache_creation_input_tokens":5,"cache_creation":{"ephemeral_5m_input_tokens":4,"ephemeral_1h_input_tokens":4}}}`)
	})
	_, err := driver.Plan(context.Background(), modeldriver.Request{
		Model: "claude-test", Messages: []modeldriver.Message{{Role: modeldriver.RoleUser, Content: "test"}},
	})
	if err == nil {
		t.Fatal("inconsistent cache accounting accepted")
	}
}
