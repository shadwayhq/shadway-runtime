package openrouter_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// cachedConversation is a stable text prefix marked for caching, a screenshot
// turn marked for caching, and a volatile tail that is not.
func cachedConversation() []modeldriver.Message {
	return []modeldriver.Message{
		{Role: modeldriver.RoleUser, Content: "the task", Cache: true},
		{Role: modeldriver.RoleUser, Cache: true, Parts: []modeldriver.ContentPart{
			{Type: modeldriver.PartText, Text: "page"},
			{Type: modeldriver.PartImage, MediaType: "image/png", Data: []byte{0x89}},
		}},
		{Role: modeldriver.RoleUser, Content: "steps used: 3"},
	}
}

// planMessages runs one Plan against a capturing server and returns the raw
// wire messages and the usage the driver decoded.
func planMessages(t *testing.T, model, response string) ([]json.RawMessage, *modeldriver.Usage) {
	t.Helper()
	var messages []json.RawMessage
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []json.RawMessage `json:"messages"`
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("request body: %v", err)
		}
		messages = body.Messages
		io.WriteString(w, response)
	})
	comp, err := d.Plan(context.Background(), modeldriver.Request{Model: model, System: "sys", Messages: cachedConversation()})
	if err != nil {
		t.Fatal(err)
	}
	return messages, comp.Usage
}

// TestPlanMarksAnthropicCacheBreakpoints pins OpenRouter's documented
// prompt-caching shape: cache_control {"type":"ephemeral"} on the last content
// part of each marked message, the system prompt left as a bare string, and
// unmarked messages untouched.
func TestPlanMarksAnthropicCacheBreakpoints(t *testing.T) {
	const response = `{"id":"gen-1","model":"anthropic/claude-haiku-5.5","choices":[{"message":{"content":""},"finish_reason":"stop"}],
		"usage":{"prompt_tokens":1000,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":900,"cache_write_tokens":50}}}`
	messages, usage := planMessages(t, "anthropic/claude-haiku-5.5", response)
	want := []string{
		`{"role":"system","content":"sys"}`,
		`{"role":"user","content":[{"type":"text","text":"the task","cache_control":{"type":"ephemeral"}}]}`,
		`{"role":"user","content":[{"type":"text","text":"page"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iQ=="},"cache_control":{"type":"ephemeral"}}]}`,
		`{"role":"user","content":"steps used: 3"}`,
	}
	if len(messages) != len(want) {
		t.Fatalf("messages = %s", messages)
	}
	for i := range want {
		if string(messages[i]) != want[i] {
			t.Errorf("message %d = %s, want %s", i, messages[i], want[i])
		}
	}
	if usage == nil || usage.CachedTokens == nil || *usage.CachedTokens != 900 ||
		usage.CacheWriteTokens == nil || *usage.CacheWriteTokens != 50 ||
		usage.UncachedInputTokens == nil || *usage.UncachedInputTokens != 50 {
		t.Errorf("usage = %+v, want 900 read, 50 written, 50 uncached", usage)
	}
}

// TestPlanLeavesOtherVendorsUncached pins that a model whose host caches
// prefixes on its own gets no breakpoint field it might reject.
func TestPlanLeavesOtherVendorsUncached(t *testing.T) {
	messages, _ := planMessages(t, "deepseek/deepseek-v4.1-flash", emptyTurn)
	want := []string{
		`{"role":"system","content":"sys"}`,
		`{"role":"user","content":"the task"}`,
		`{"role":"user","content":[{"type":"text","text":"page"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iQ=="}}]}`,
		`{"role":"user","content":"steps used: 3"}`,
	}
	if len(messages) != len(want) {
		t.Fatalf("messages = %s", messages)
	}
	for i := range want {
		if string(messages[i]) != want[i] {
			t.Errorf("message %d = %s, want %s", i, messages[i], want[i])
		}
	}
}

// TestPlanCachesSystemPrompt pins the system message's breakpoint form for
// an Anthropic model and the plain form for a vendor that caches on its own.
func TestPlanCachesSystemPrompt(t *testing.T) {
	cases := []struct {
		model string
		want  string
	}{
		{model: "anthropic/claude-haiku-5.5", want: `{"role":"system","content":[{"type":"text","text":"brief","cache_control":{"type":"ephemeral"}}]}`},
		{model: "deepseek/deepseek-v4.1-flash", want: `{"role":"system","content":"brief"}`},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			var messages []json.RawMessage
			d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Messages []json.RawMessage `json:"messages"`
				}
				raw, _ := io.ReadAll(r.Body)
				if err := json.Unmarshal(raw, &body); err != nil {
					t.Errorf("request body: %v", err)
				}
				messages = body.Messages
				io.WriteString(w, emptyTurn)
			})
			if _, err := d.Plan(context.Background(), modeldriver.Request{
				Model: tc.model, System: "brief", CacheSystem: true, Messages: oneMessage("turn"),
			}); err != nil {
				t.Fatal(err)
			}
			if len(messages) == 0 || string(messages[0]) != tc.want {
				t.Errorf("system message = %s, want %s", messages, tc.want)
			}
		})
	}
}
