package anthropic_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/models/anthropic"
)

// newDriver points a driver at a test server that runs handler for each request.
func newDriver(t *testing.T, handler http.HandlerFunc) *anthropic.Driver {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	d, err := anthropic.New("sk-test", anthropic.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d
}

func TestPlanEncodesRequestAndDecodesToolUse(t *testing.T) {
	var seen struct {
		Model     string            `json:"model"`
		MaxTokens int               `json:"max_tokens"`
		System    string            `json:"system"`
		Messages  []json.RawMessage `json:"messages"`
		Tools     []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"input_schema"`
		} `json:"tools"`
		ToolChoice json.RawMessage `json:"tool_choice"`
	}
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-api-key"); got != "sk-test" {
			t.Errorf("x-api-key = %q", got)
		}
		if got := r.Header.Get("anthropic-version"); got == "" {
			t.Error("missing anthropic-version header")
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &seen); err != nil {
			t.Fatalf("server could not decode request: %v", err)
		}
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, `{
			"content": [
				{"type":"text","text":"I'll send it."},
				{"type":"tool_use","id":"toolu_1","name":"email.send","input":{"to":"a@b.com"}}
			],
			"stop_reason":"tool_use"
		}`)
	})

	req := modeldriver.Request{
		Model:    "claude-sonnet-4-5",
		System:   "you are careful",
		Messages: []modeldriver.Message{{Role: modeldriver.RoleUser, Content: "send the invoice"}},
		Tools: []modeldriver.Tool{
			{Name: "email.send", Description: "send an email", InputSchema: json.RawMessage(`{"type":"object","properties":{"to":{"type":"string"}}}`)},
			{Name: "finish"}, // no schema → driver must default to {"type":"object"}
		},
		MaxTokens:   512,
		RequireTool: true,
	}
	comp, err := d.Plan(context.Background(), req)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	// Request encoding.
	if seen.Model != "claude-sonnet-4-5" || seen.MaxTokens != 512 || seen.System != "you are careful" {
		t.Errorf("request envelope = %+v", seen)
	}
	if len(seen.Tools) != 2 {
		t.Fatalf("tools = %+v", seen.Tools)
	}
	if string(seen.Tools[1].InputSchema) != `{"type":"object"}` {
		t.Errorf("schemaless tool should default to an object schema, got %s", seen.Tools[1].InputSchema)
	}
	if string(seen.ToolChoice) != `{"type":"any"}` {
		t.Errorf("RequireTool should send tool_choice any, got %s", seen.ToolChoice)
	}

	// Response decoding.
	if comp.Text != "I'll send it." {
		t.Errorf("text = %q", comp.Text)
	}
	if comp.StopReason != modeldriver.StopToolUse {
		t.Errorf("stop reason = %q, want tool_use", comp.StopReason)
	}
	if len(comp.ToolCalls) != 1 || comp.ToolCalls[0].Name != "email.send" || comp.ToolCalls[0].ID != "toolu_1" {
		t.Fatalf("tool calls = %+v", comp.ToolCalls)
	}
	if string(comp.ToolCalls[0].Input) != `{"to":"a@b.com"}` {
		t.Errorf("tool input = %s", comp.ToolCalls[0].Input)
	}
}

// TestPlanLegacyContentStaysBareString pins the historical wire shape: a
// message without Parts must encode content as a bare JSON string, not a
// content-block array, so the multimodal addition cannot disturb existing
// planner traffic.
func TestPlanLegacyContentStaysBareString(t *testing.T) {
	var rawMessages []json.RawMessage
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []json.RawMessage `json:"messages"`
		}
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &body)
		rawMessages = body.Messages
		io.WriteString(w, `{"content":[],"stop_reason":"end_turn"}`)
	})
	if _, err := d.Plan(context.Background(), modeldriver.Request{
		Model:    "m",
		Messages: []modeldriver.Message{{Role: modeldriver.RoleUser, Content: "send the invoice"}},
	}); err != nil {
		t.Fatal(err)
	}
	if len(rawMessages) != 1 {
		t.Fatalf("messages = %v", rawMessages)
	}
	want := `{"role":"user","content":"send the invoice"}`
	if string(rawMessages[0]) != want {
		t.Errorf("message wire form = %s, want %s", rawMessages[0], want)
	}
}

func TestPlanEncodesMultimodalParts(t *testing.T) {
	var rawMessages []json.RawMessage
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []json.RawMessage `json:"messages"`
		}
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &body)
		rawMessages = body.Messages
		io.WriteString(w, `{"content":[],"stop_reason":"end_turn"}`)
	})
	if _, err := d.Plan(context.Background(), modeldriver.Request{
		Model: "m",
		Messages: []modeldriver.Message{{
			Role: modeldriver.RoleUser,
			Parts: []modeldriver.ContentPart{
				{Type: modeldriver.PartText, Text: "what is on screen?"},
				{Type: modeldriver.PartImage, MediaType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}},
			},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if len(rawMessages) != 1 {
		t.Fatalf("messages = %v", rawMessages)
	}
	var msg struct {
		Content []struct {
			Type   string `json:"type"`
			Text   string `json:"text"`
			Source struct {
				Type      string `json:"type"`
				MediaType string `json:"media_type"`
				Data      string `json:"data"`
			} `json:"source"`
		} `json:"content"`
	}
	if err := json.Unmarshal(rawMessages[0], &msg); err != nil {
		t.Fatalf("decode message: %v", err)
	}
	if len(msg.Content) != 2 {
		t.Fatalf("content blocks = %+v", msg.Content)
	}
	if msg.Content[0].Type != "text" || msg.Content[0].Text != "what is on screen?" {
		t.Errorf("text block = %+v", msg.Content[0])
	}
	img := msg.Content[1]
	if img.Type != "image" || img.Source.Type != "base64" || img.Source.MediaType != "image/png" {
		t.Errorf("image block = %+v", img)
	}
	if decoded, err := base64.StdEncoding.DecodeString(img.Source.Data); err != nil || string(decoded) != "\x89PNG" {
		t.Errorf("image data round-trip = %q, %v", decoded, err)
	}
}

func TestPlanRejectsUnknownPartType(t *testing.T) {
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("request must not reach the server")
	})
	_, err := d.Plan(context.Background(), modeldriver.Request{
		Model: "m",
		Messages: []modeldriver.Message{{
			Role:  modeldriver.RoleUser,
			Parts: []modeldriver.ContentPart{{Type: "audio"}},
		}},
	})
	if err == nil {
		t.Error("Plan should refuse an unknown content part type")
	}
}

func TestSupportsFeature(t *testing.T) {
	d, err := anthropic.New("sk-test")
	if err != nil {
		t.Fatal(err)
	}
	if !d.SupportsFeature("claude-sonnet-4-5", modeldriver.FeatureVision) {
		t.Error("vision should be supported")
	}
	if !d.SupportsFeature("claude-sonnet-4-5", modeldriver.FeatureTools) {
		t.Error("tools should be supported")
	}
	if d.SupportsFeature("claude-sonnet-4-5", "telepathy") {
		t.Error("an unknown feature must not be declared")
	}
}

func TestPlanDefaultsMaxTokens(t *testing.T) {
	var seenMax int
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			MaxTokens int `json:"max_tokens"`
		}
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &body)
		seenMax = body.MaxTokens
		io.WriteString(w, `{"content":[],"stop_reason":"end_turn"}`)
	})
	if _, err := d.Plan(context.Background(), modeldriver.Request{
		Model:    "claude-x",
		Messages: []modeldriver.Message{{Role: modeldriver.RoleUser, Content: "hi"}},
	}); err != nil {
		t.Fatal(err)
	}
	if seenMax <= 0 {
		t.Errorf("max_tokens should default to a positive value, got %d", seenMax)
	}
}

func TestStopReasonMapping(t *testing.T) {
	cases := map[string]modeldriver.StopReason{
		"end_turn":      modeldriver.StopEndTurn,
		"stop_sequence": modeldriver.StopEndTurn,
		"tool_use":      modeldriver.StopToolUse,
		"max_tokens":    modeldriver.StopMaxTokens,
		"weird_new_one": modeldriver.StopOther,
	}
	for wire, want := range cases {
		d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"content":[],"stop_reason":"`+wire+`"}`)
		})
		comp, err := d.Plan(context.Background(), modeldriver.Request{
			Model: "m", Messages: []modeldriver.Message{{Role: modeldriver.RoleUser, Content: "x"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if comp.StopReason != want {
			t.Errorf("stop_reason %q mapped to %q, want %q", wire, comp.StopReason, want)
		}
	}
}

func TestErrorsAreClassified(t *testing.T) {
	cases := map[string]struct {
		status    int
		body      string
		wantClass modeldriver.ErrorClass
		wantCode  string
	}{
		"overloaded is transient":        {status: 529, body: `{"type":"error","error":{"type":"overloaded_error","message":"slow down"}}`, wantClass: modeldriver.ClassTransient, wantCode: "overloaded_error"},
		"rate limit":                     {status: 429, body: `{"type":"error","error":{"type":"rate_limit_error","message":"wait"}}`, wantClass: modeldriver.ClassRateLimited, wantCode: "rate_limit_error"},
		"bad key is auth":                {status: 401, body: `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`, wantClass: modeldriver.ClassAuth, wantCode: "authentication_error"},
		"invalid request":                {status: 400, body: `{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`, wantClass: modeldriver.ClassInvalidRequest, wantCode: "invalid_request_error"},
		"unknown model":                  {status: 404, body: `{"type":"error","error":{"type":"not_found_error","message":"model"}}`, wantClass: modeldriver.ClassModelUnavailable, wantCode: "not_found_error"},
		"status fallback without a type": {status: 502, body: `bad gateway`, wantClass: modeldriver.ClassTransient},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			_, err := d.Plan(context.Background(), modeldriver.Request{
				Model: "m", Messages: []modeldriver.Message{{Role: modeldriver.RoleUser, Content: "x"}},
			})
			var e *modeldriver.Error
			if !errors.As(err, &e) {
				t.Fatalf("want *modeldriver.Error, got %v", err)
			}
			if e.Vendor != "anthropic" || e.Class != tc.wantClass || e.StatusCode != tc.status || e.Code != tc.wantCode {
				t.Errorf("error = %+v, want class %s status %d code %q", e, tc.wantClass, tc.status, tc.wantCode)
			}
		})
	}
}

func TestNewRequiresAPIKey(t *testing.T) {
	if _, err := anthropic.New(""); err == nil {
		t.Error("New should reject an empty API key")
	}
}

func TestPlanRejectsEmptyMessages(t *testing.T) {
	d, _ := anthropic.New("sk-test")
	if _, err := d.Plan(context.Background(), modeldriver.Request{Model: "m"}); err == nil {
		t.Error("Plan should reject a request with no messages")
	}
}

func TestPlanPlacesCacheBreakpointOnMarkedMessage(t *testing.T) {
	var rawMessages []json.RawMessage
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []json.RawMessage `json:"messages"`
		}
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &body)
		rawMessages = body.Messages
		io.WriteString(w, `{"content":[],"stop_reason":"end_turn"}`)
	})
	if _, err := d.Plan(context.Background(), modeldriver.Request{
		Model: "m",
		Messages: []modeldriver.Message{
			{Role: modeldriver.RoleUser, Content: "<task_contract>...</task_contract>", Cache: true},
			{Role: modeldriver.RoleUser, Content: "<working_set>...</working_set>"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if len(rawMessages) != 2 {
		t.Fatalf("messages = %s", rawMessages)
	}
	var cached struct {
		Content []struct {
			Type         string `json:"type"`
			Text         string `json:"text"`
			CacheControl *struct {
				Type string `json:"type"`
			} `json:"cache_control"`
		} `json:"content"`
	}
	if err := json.Unmarshal(rawMessages[0], &cached); err != nil {
		t.Fatalf("a cached message must use the content-block form: %v (%s)", err, rawMessages[0])
	}
	if len(cached.Content) != 1 || cached.Content[0].Text != "<task_contract>...</task_contract>" ||
		cached.Content[0].CacheControl == nil || cached.Content[0].CacheControl.Type != "ephemeral" {
		t.Errorf("cached message = %s, want one text block with an ephemeral cache_control", rawMessages[0])
	}
	var plain struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(rawMessages[1], &plain); err != nil || plain.Content != "<working_set>...</working_set>" {
		t.Errorf("an unmarked message must keep the bare-string encoding, got %s", rawMessages[1])
	}
}

// TestPlanCachesSystemPrompt pins that a cached system prompt takes the
// block form with a breakpoint, which caches the tools and system together,
// and that an uncached one keeps the bare string.
func TestPlanCachesSystemPrompt(t *testing.T) {
	cases := []struct {
		name  string
		cache bool
		want  string
	}{
		{name: "cached", cache: true, want: `[{"type":"text","text":"brief","cache_control":{"type":"ephemeral"}}]`},
		{name: "uncached", want: `"brief"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var system json.RawMessage
			d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					System json.RawMessage `json:"system"`
				}
				raw, _ := io.ReadAll(r.Body)
				if err := json.Unmarshal(raw, &body); err != nil {
					t.Errorf("request body: %v", err)
				}
				system = body.System
				io.WriteString(w, `{"content":[],"stop_reason":"end_turn"}`)
			})
			if _, err := d.Plan(context.Background(), modeldriver.Request{
				Model: "m", System: "brief", CacheSystem: tc.cache,
				Messages: []modeldriver.Message{{Role: modeldriver.RoleUser, Content: "turn"}},
			}); err != nil {
				t.Fatal(err)
			}
			if string(system) != tc.want {
				t.Errorf("system = %s, want %s", system, tc.want)
			}
		})
	}
}
