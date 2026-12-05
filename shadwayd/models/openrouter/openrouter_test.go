package openrouter_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/models/openrouter"
)

// newDriver points a driver at a test server that runs handler for each request.
func newDriver(t *testing.T, handler http.HandlerFunc, opts ...openrouter.Option) *openrouter.Driver {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	d, err := openrouter.New("sk-or-test", append([]openrouter.Option{openrouter.WithBaseURL(srv.URL)}, opts...)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d
}

// oneMessage is the minimal request body every Plan needs.
func oneMessage(content string) []modeldriver.Message {
	return []modeldriver.Message{{Role: modeldriver.RoleUser, Content: content}}
}

const emptyTurn = `{"id":"gen-1","model":"m","choices":[{"message":{"content":""},"finish_reason":"stop"}]}`

func TestPlanEncodesRequestAndDecodesToolCalls(t *testing.T) {
	var seen struct {
		Model     string            `json:"model"`
		MaxTokens int               `json:"max_tokens"`
		SessionID string            `json:"session_id"`
		Models    []string          `json:"models"`
		Messages  []json.RawMessage `json:"messages"`
		Tools     []struct {
			Type     string `json:"type"`
			Function struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
	}
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer sk-or-test" {
			t.Errorf("Authorization = %q", got)
		}
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &seen); err != nil {
			t.Fatalf("server could not decode request: %v", err)
		}
		w.Header().Set("content-type", "application/json")
		io.WriteString(w, `{
			"id":"gen-abc","model":"qwen/qwen3-235b-a22b-2507","provider":"Fireworks",
			"choices":[{"message":{
				"content":"I'll send it.",
				"tool_calls":[{"id":"call_1","type":"function","function":{"name":"sw_0","arguments":"{\"to\":\"a@b.com\"}"}}]
			},"finish_reason":"tool_calls"}],
			"usage":{"prompt_tokens":120,"completion_tokens":18,"cost":0.000123456789,
				"prompt_tokens_details":{"cached_tokens":100},
				"completion_tokens_details":{"reasoning_tokens":5}}
		}`)
	})

	req := modeldriver.Request{
		Model:          "qwen/qwen3-235b-a22b-2507",
		System:         "you are careful",
		Messages:       oneMessage("send the invoice"),
		SessionID:      "tsk_123",
		FallbackModels: []string{"anthropic/claude-sonnet-4.6"},
		Tools: []modeldriver.Tool{
			{Name: "email.send", Description: "send an email", InputSchema: json.RawMessage(`{"type":"object","properties":{"to":{"type":"string"}}}`)},
			{Name: "finish"}, // no schema → driver must default to {"type":"object"}
		},
		MaxTokens: 512,
	}
	comp, err := d.Plan(context.Background(), req)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}

	// Request encoding.
	if seen.Model != "qwen/qwen3-235b-a22b-2507" || seen.MaxTokens != 512 || seen.SessionID != "tsk_123" {
		t.Errorf("request envelope = %+v", seen)
	}
	if len(seen.Models) != 1 || seen.Models[0] != "anthropic/claude-sonnet-4.6" {
		t.Errorf("fallback models = %v", seen.Models)
	}
	if len(seen.Messages) != 2 || string(seen.Messages[0]) != `{"role":"system","content":"you are careful"}` {
		t.Errorf("messages = %s", seen.Messages)
	}
	if len(seen.Tools) != 2 {
		t.Fatalf("tools = %+v", seen.Tools)
	}
	if seen.Tools[0].Type != "function" || seen.Tools[0].Function.Name != "sw_0" {
		t.Errorf("tool 0 = %+v", seen.Tools[0])
	}
	if !strings.HasPrefix(seen.Tools[0].Function.Description, "[email.send] ") {
		t.Errorf("tool description should carry the real name, got %q", seen.Tools[0].Function.Description)
	}
	if seen.Tools[1].Function.Name != "sw_1" || string(seen.Tools[1].Function.Parameters) != `{"type":"object"}` {
		t.Errorf("schemaless tool = %+v", seen.Tools[1])
	}

	// Response decoding.
	if comp.Text != "I'll send it." {
		t.Errorf("text = %q", comp.Text)
	}
	if comp.StopReason != modeldriver.StopToolUse {
		t.Errorf("stop reason = %q, want tool_use", comp.StopReason)
	}
	if len(comp.ToolCalls) != 1 || comp.ToolCalls[0].Name != "email.send" || comp.ToolCalls[0].ID != "call_1" {
		t.Fatalf("tool calls = %+v", comp.ToolCalls)
	}
	if string(comp.ToolCalls[0].Input) != `{"to":"a@b.com"}` {
		t.Errorf("tool input = %s", comp.ToolCalls[0].Input)
	}
	if comp.Model != "qwen/qwen3-235b-a22b-2507" || comp.Provider != "Fireworks" || comp.RequestID != "gen-abc" {
		t.Errorf("provenance = model %q provider %q id %q", comp.Model, comp.Provider, comp.RequestID)
	}
	if comp.Usage == nil {
		t.Fatal("usage should be reported")
	}
	if comp.Usage.InputTokens != 120 || comp.Usage.OutputTokens != 18 {
		t.Errorf("tokens = %+v", comp.Usage)
	}
	if comp.Usage.CachedTokens == nil || *comp.Usage.CachedTokens != 100 {
		t.Errorf("cached tokens = %v", comp.Usage.CachedTokens)
	}
	if comp.Usage.ReasoningTokens == nil || *comp.Usage.ReasoningTokens != 5 {
		t.Errorf("reasoning tokens = %v", comp.Usage.ReasoningTokens)
	}
	if comp.Usage.CostNanoUSD == nil || *comp.Usage.CostNanoUSD != 123457 {
		t.Errorf("cost nano = %v, want 123457 (0.000123456789 USD rounded)", comp.Usage.CostNanoUSD)
	}
}

func TestPlanLegacyContentStaysBareString(t *testing.T) {
	var rawMessages []json.RawMessage
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []json.RawMessage `json:"messages"`
		}
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &body)
		rawMessages = body.Messages
		io.WriteString(w, emptyTurn)
	})
	if _, err := d.Plan(context.Background(), modeldriver.Request{Model: "m", Messages: oneMessage("send the invoice")}); err != nil {
		t.Fatal(err)
	}
	if len(rawMessages) != 1 {
		t.Fatalf("messages = %v", rawMessages)
	}
	if want := `{"role":"user","content":"send the invoice"}`; string(rawMessages[0]) != want {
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
		io.WriteString(w, emptyTurn)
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
	var msg struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			ImageURL struct {
				URL string `json:"url"`
			} `json:"image_url"`
		} `json:"content"`
	}
	if err := json.Unmarshal(rawMessages[0], &msg); err != nil {
		t.Fatalf("decode message: %v", err)
	}
	if len(msg.Content) != 2 || msg.Content[0].Type != "text" || msg.Content[0].Text != "what is on screen?" {
		t.Fatalf("content = %+v", msg.Content)
	}
	img := msg.Content[1]
	const prefix = "data:image/png;base64,"
	if img.Type != "image_url" || !strings.HasPrefix(img.ImageURL.URL, prefix) {
		t.Fatalf("image part = %+v", img)
	}
	if decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(img.ImageURL.URL, prefix)); err != nil || string(decoded) != "\x89PNG" {
		t.Errorf("image data round-trip = %q, %v", decoded, err)
	}
}

func TestPlanRejectsUnknownPartType(t *testing.T) {
	d := newDriver(t, func(http.ResponseWriter, *http.Request) {
		t.Error("request must not reach the server")
	})
	_, err := d.Plan(context.Background(), modeldriver.Request{
		Model:    "m",
		Messages: []modeldriver.Message{{Role: modeldriver.RoleUser, Parts: []modeldriver.ContentPart{{Type: "audio"}}}},
	})
	if err == nil {
		t.Error("Plan should refuse an unknown content part type")
	}
}

// TestToolAliasRoundTrip pins the transport's promise: any legal Shadway tool
// name, however hostile to an upstream's function grammar, goes out as an opaque
// alias and comes back as itself.
func TestToolAliasRoundTrip(t *testing.T) {
	names := []string{"email.send", "finish", "claims.bulk__lookup", "a.b.c", "customer_support.send_follow_up_with_a_deliberately_long_verb_segment_exceeding_sixty_four_characters"}
	var seenNames []string
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &body)
		seenNames = seenNames[:0]
		for _, tool := range body.Tools {
			seenNames = append(seenNames, tool.Function.Name)
		}
		// Call every alias back so each unaliases to its own name.
		var calls []string
		for i := range body.Tools {
			calls = append(calls, `{"id":"c","type":"function","function":{"name":"sw_`+itoa(i)+`","arguments":"{}"}}`)
		}
		io.WriteString(w, `{"choices":[{"message":{"content":null,"tool_calls":[`+strings.Join(calls, ",")+`]},"finish_reason":"tool_calls"}]}`)
	})
	tools := make([]modeldriver.Tool, len(names))
	for i, n := range names {
		tools[i] = modeldriver.Tool{Name: n}
	}
	comp, err := d.Plan(context.Background(), modeldriver.Request{Model: "m", Messages: oneMessage("x"), Tools: tools})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	for i, n := range seenNames {
		if want := "sw_" + itoa(i); n != want {
			t.Errorf("wire tool %d = %q, want %q", i, n, want)
		}
	}
	if len(comp.ToolCalls) != len(names) {
		t.Fatalf("tool calls = %d, want %d", len(comp.ToolCalls), len(names))
	}
	for i, call := range comp.ToolCalls {
		if call.Name != names[i] {
			t.Errorf("call %d unaliased to %q, want %q", i, call.Name, names[i])
		}
	}
}

func TestUnknownAliasInResponseErrors(t *testing.T) {
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"tool_calls":[{"id":"c","type":"function","function":{"name":"email.send","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
	})
	_, err := d.Plan(context.Background(), modeldriver.Request{
		Model: "m", Messages: oneMessage("x"), Tools: []modeldriver.Tool{{Name: "email.send"}},
	})
	if err == nil {
		t.Fatal("a tool call naming a tool that was never offered must be refused")
	}
	if modeldriver.ClassOf(err) != modeldriver.ClassMalformedResponse {
		t.Errorf("an unoffered tool name is a malformed (retriable) response, got %v", err)
	}
	if !strings.Contains(err.Error(), "payload:") {
		t.Error("the error must carry a payload snippet for diagnosis")
	}
}

func TestPlanDecodesArgumentsShapes(t *testing.T) {
	cases := map[string]struct {
		arguments string
		wantInput string
		wantErr   bool
	}{
		"standard JSON string":   {arguments: `"{\"to\":\"a@b.com\",\"n\":{\"k\":[1,2]}}"`, wantInput: `{"to":"a@b.com","n":{"k":[1,2]}}`},
		"empty string is empty":  {arguments: `""`, wantInput: `{}`},
		"absent is empty":        {arguments: `null`, wantInput: `{}`},
		"object passed through":  {arguments: `{"to":"a@b.com"}`, wantInput: `{"to":"a@b.com"}`},
		"malformed JSON in text": {arguments: `"{\"to\":"`, wantErr: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, `{"choices":[{"message":{"tool_calls":[{"id":"c","type":"function","function":{"name":"sw_0","arguments":`+tc.arguments+`}}]},"finish_reason":"tool_calls"}]}`)
			})
			comp, err := d.Plan(context.Background(), modeldriver.Request{
				Model: "m", Messages: oneMessage("x"), Tools: []modeldriver.Tool{{Name: "email.send"}},
			})
			if tc.wantErr {
				if err == nil {
					t.Fatal("want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			if got := string(comp.ToolCalls[0].Input); got != tc.wantInput {
				t.Errorf("input = %s, want %s", got, tc.wantInput)
			}
		})
	}
}

func TestPlanDecodesArrayContent(t *testing.T) {
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"content":[{"type":"text","text":"hello "},{"type":"text","text":"world"}]},"finish_reason":"stop"}]}`)
	})
	comp, err := d.Plan(context.Background(), modeldriver.Request{Model: "m", Messages: oneMessage("x")})
	if err != nil {
		t.Fatal(err)
	}
	if comp.Text != "hello world" {
		t.Errorf("text = %q", comp.Text)
	}
}

func TestFinishReasonMapping(t *testing.T) {
	cases := map[string]struct {
		finish    string
		toolCalls bool
		want      modeldriver.StopReason
	}{
		"stop":                     {finish: "stop", want: modeldriver.StopEndTurn},
		"tool_calls":               {finish: "tool_calls", want: modeldriver.StopToolUse},
		"length":                   {finish: "length", want: modeldriver.StopMaxTokens},
		"content_filter":           {finish: "content_filter", want: modeldriver.StopOther},
		"error":                    {finish: "error", want: modeldriver.StopOther},
		"stop with tool calls":     {finish: "stop", toolCalls: true, want: modeldriver.StopToolUse},
		"weird new one":            {finish: "something_else", want: modeldriver.StopOther},
		"length with partial call": {finish: "length", toolCalls: true, want: modeldriver.StopMaxTokens},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			calls := ""
			if tc.toolCalls {
				calls = `,"tool_calls":[{"id":"c","type":"function","function":{"name":"sw_0","arguments":"{}"}}]`
			}
			d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, `{"choices":[{"message":{"content":"x"`+calls+`},"finish_reason":"`+tc.finish+`"}]}`)
			})
			comp, err := d.Plan(context.Background(), modeldriver.Request{
				Model: "m", Messages: oneMessage("x"), Tools: []modeldriver.Tool{{Name: "t.x"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if comp.StopReason != tc.want {
				t.Errorf("finish_reason %q mapped to %q, want %q", tc.finish, comp.StopReason, tc.want)
			}
		})
	}
}

// TestErrorsAreClassified pins the contract the loop depends on: every vendor
// or transport failure comes back as a modeldriver.Error whose Class says what
// to do — and the router's canonical error_type outranks the status.
func TestErrorsAreClassified(t *testing.T) {
	cases := map[string]struct {
		status     int
		body       string
		retryAfter string
		wantClass  modeldriver.ErrorClass
		wantStatus int
		wantCode   string
		wantRetry  time.Duration
	}{
		"402 no credits is billing": {
			status: 402, body: `{"error":{"code":402,"message":"Insufficient credits. This account never purchased credits.","metadata":{"error_type":"payment_required"}}}`,
			wantClass: modeldriver.ClassBilling, wantStatus: 402, wantCode: "payment_required",
		},
		"429 with retry-after is rate limited": {
			status: 429, body: `{"error":{"code":429,"message":"Rate limit exceeded","metadata":{"error_type":"rate_limit_exceeded","provider_code":"rate_limited"}}}`,
			retryAfter: "7", wantClass: modeldriver.ClassRateLimited, wantStatus: 429, wantCode: "rate_limit_exceeded", wantRetry: 7 * time.Second,
		},
		"401 is auth": {
			status: 401, body: `{"error":{"code":401,"message":"Invalid credentials"}}`,
			wantClass: modeldriver.ClassAuth, wantStatus: 401, wantCode: "401",
		},
		"403 guardrail is permission": {
			status: 403, body: `{"error":{"code":403,"message":"blocked","metadata":{"error_type":"permission_denied"}}}`,
			wantClass: modeldriver.ClassPermission, wantStatus: 403, wantCode: "permission_denied",
		},
		"400 context length is invalid request": {
			status: 400, body: `{"error":{"code":400,"message":"too long","metadata":{"error_type":"context_length_exceeded"}}}`,
			wantClass: modeldriver.ClassInvalidRequest, wantStatus: 400, wantCode: "context_length_exceeded",
		},
		"503 no provider is transient": {
			status: 503, body: `{"error":{"code":503,"message":"overloaded","metadata":{"error_type":"provider_overloaded"}}}`,
			wantClass: modeldriver.ClassTransient, wantStatus: 503, wantCode: "provider_overloaded",
		},
		"502 in a 2xx body is transient": {
			status: 200, body: `{"error":{"code":502,"message":"upstream failed"}}`,
			wantClass: modeldriver.ClassTransient, wantStatus: 502, wantCode: "502",
		},
		"404 is model unavailable": {
			status: 404, body: `{"error":{"code":404,"message":"no such model"}}`,
			wantClass: modeldriver.ClassModelUnavailable, wantStatus: 404, wantCode: "404",
		},
		"error_type outranks a misleading status": {
			status: 500, body: `{"error":{"code":500,"message":"out of credits","metadata":{"error_type":"payment_required"}}}`,
			wantClass: modeldriver.ClassBilling, wantStatus: 500, wantCode: "payment_required",
		},
		"non-JSON body keeps the status": {
			status: 520, body: `cloudflare says no`,
			wantClass: modeldriver.ClassUnknown, wantStatus: 520,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			_, err := d.Plan(context.Background(), modeldriver.Request{Model: "m", Messages: oneMessage("x")})
			var e *modeldriver.Error
			if !errors.As(err, &e) {
				t.Fatalf("want *modeldriver.Error, got %v", err)
			}
			if e.Vendor != "openrouter" || e.Class != tc.wantClass || e.StatusCode != tc.wantStatus || e.Code != tc.wantCode {
				t.Errorf("error = %+v, want class %s status %d code %q", e, tc.wantClass, tc.wantStatus, tc.wantCode)
			}
			if e.RetryAfter != tc.wantRetry {
				t.Errorf("retry after = %v, want %v", e.RetryAfter, tc.wantRetry)
			}
			if modeldriver.ClassOf(err) != tc.wantClass {
				t.Errorf("ClassOf = %s, want %s", modeldriver.ClassOf(err), tc.wantClass)
			}
		})
	}
}

func TestTransportFailureIsTransient(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Close() // a closed server refuses the connection
	d, err := openrouter.New("k", openrouter.WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.Plan(context.Background(), modeldriver.Request{Model: "m", Messages: oneMessage("x")})
	if modeldriver.ClassOf(err) != modeldriver.ClassTransient {
		t.Errorf("a connection failure must classify as transient, got %v", err)
	}
}

func TestCancellationIsNotAVendorFault(t *testing.T) {
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := d.Plan(ctx, modeldriver.Request{Model: "m", Messages: oneMessage("x")})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if modeldriver.ClassOf(err) != modeldriver.ClassUnknown {
		t.Error("the caller's own cancellation must not be classified as a vendor failure")
	}
}

func TestAPIErrorSurfacesCode(t *testing.T) {
	t.Run("no choices", func(t *testing.T) {
		d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `{"choices":[]}`)
		})
		if _, err := d.Plan(context.Background(), modeldriver.Request{Model: "m", Messages: oneMessage("x")}); err == nil {
			t.Error("an empty choices list must be an error")
		}
	})
}

func TestAttributionHeaders(t *testing.T) {
	var referer, title string
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		referer, title = r.Header.Get("HTTP-Referer"), r.Header.Get("X-Title")
		io.WriteString(w, emptyTurn)
	}, openrouter.WithAttribution("https://shadway.com", "Shadway"))
	if _, err := d.Plan(context.Background(), modeldriver.Request{Model: "m", Messages: oneMessage("x")}); err != nil {
		t.Fatal(err)
	}
	if referer != "https://shadway.com" || title != "Shadway" {
		t.Errorf("attribution = %q / %q", referer, title)
	}
}

func TestPlanDefaultsMaxTokensAndEncodesTemperature(t *testing.T) {
	var seen struct {
		MaxTokens   int      `json:"max_tokens"`
		Temperature *float64 `json:"temperature"`
	}
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &seen)
		io.WriteString(w, emptyTurn)
	})
	temp := 0.2
	if _, err := d.Plan(context.Background(), modeldriver.Request{Model: "m", Messages: oneMessage("hi"), Temperature: &temp}); err != nil {
		t.Fatal(err)
	}
	if seen.MaxTokens <= 0 {
		t.Errorf("max_tokens should default to a positive value, got %d", seen.MaxTokens)
	}
	if seen.Temperature == nil || *seen.Temperature != 0.2 {
		t.Errorf("temperature = %v", seen.Temperature)
	}
}

func TestSupportsFeatureFailsClosed(t *testing.T) {
	catalog, err := openrouter.ParseCatalog([]byte(`{"data":[
		{"id":"qwen/qwen3-235b-a22b-2507","supported_parameters":["tools","temperature"],"architecture":{"input_modalities":["text"]}},
		{"id":"anthropic/claude-sonnet-4.6","supported_parameters":["tools"],"architecture":{"input_modalities":["text","image"]}},
		{"id":"meta/llama-text-only","supported_parameters":["temperature"],"architecture":{"input_modalities":["text"]}}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	operator := map[string][]modeldriver.Feature{
		"qwen/qwen3-235b-a22b-2507":   {modeldriver.FeatureTools, modeldriver.FeatureVision}, // vision not in catalog → withheld
		"anthropic/claude-sonnet-4.6": {modeldriver.FeatureTools},                            // vision in catalog but not approved → withheld
		"openrouter/auto":             {modeldriver.FeatureTools},                            // not in catalog → unknown
	}

	cases := map[string]struct {
		opts  []openrouter.Option
		model string
		feat  modeldriver.Feature
		want  bool
	}{
		"nothing declared is nothing supported":  {model: "qwen/qwen3-235b-a22b-2507", feat: modeldriver.FeatureTools, want: false},
		"catalog alone grants advertised":        {opts: []openrouter.Option{openrouter.WithCatalog(catalog)}, model: "anthropic/claude-sonnet-4.6", feat: modeldriver.FeatureVision, want: true},
		"catalog alone withholds unadvertised":   {opts: []openrouter.Option{openrouter.WithCatalog(catalog)}, model: "meta/llama-text-only", feat: modeldriver.FeatureTools, want: false},
		"operator alone grants approved":         {opts: []openrouter.Option{openrouter.WithModelFeatures(operator)}, model: "qwen/qwen3-235b-a22b-2507", feat: modeldriver.FeatureVision, want: true},
		"operator alone withholds unlisted":      {opts: []openrouter.Option{openrouter.WithModelFeatures(operator)}, model: "meta/llama-text-only", feat: modeldriver.FeatureTools, want: false},
		"intersection keeps agreed":              {opts: []openrouter.Option{openrouter.WithModelFeatures(operator), openrouter.WithCatalog(catalog)}, model: "qwen/qwen3-235b-a22b-2507", feat: modeldriver.FeatureTools, want: true},
		"intersection drops operator-only":       {opts: []openrouter.Option{openrouter.WithModelFeatures(operator), openrouter.WithCatalog(catalog)}, model: "qwen/qwen3-235b-a22b-2507", feat: modeldriver.FeatureVision, want: false},
		"intersection drops catalog-only":        {opts: []openrouter.Option{openrouter.WithModelFeatures(operator), openrouter.WithCatalog(catalog)}, model: "anthropic/claude-sonnet-4.6", feat: modeldriver.FeatureVision, want: false},
		"intersection drops model catalog lacks": {opts: []openrouter.Option{openrouter.WithModelFeatures(operator), openrouter.WithCatalog(catalog)}, model: "openrouter/auto", feat: modeldriver.FeatureTools, want: false},
		"unknown feature is never declared":      {opts: []openrouter.Option{openrouter.WithModelFeatures(operator)}, model: "qwen/qwen3-235b-a22b-2507", feat: "telepathy", want: false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d, err := openrouter.New("k", tc.opts...)
			if err != nil {
				t.Fatal(err)
			}
			if got := d.SupportsFeature(tc.model, tc.feat); got != tc.want {
				t.Errorf("SupportsFeature(%q, %q) = %v, want %v", tc.model, tc.feat, got, tc.want)
			}
		})
	}
}

func TestLoadCatalog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("path = %q", r.URL.Path)
		}
		io.WriteString(w, `{"data":[{"id":"x/y","supported_parameters":["tools"],"architecture":{"input_modalities":["text","image"]}}]}`)
	}))
	t.Cleanup(srv.Close)
	c, err := openrouter.LoadCatalog(context.Background(), srv.Client(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Supports("x/y", modeldriver.FeatureTools) || !c.Supports("x/y", modeldriver.FeatureVision) {
		t.Errorf("catalog features = tools %v vision %v", c.Supports("x/y", modeldriver.FeatureTools), c.Supports("x/y", modeldriver.FeatureVision))
	}
	if c.Supports("missing", modeldriver.FeatureTools) {
		t.Error("an unlisted model must be unsupported")
	}
}

func TestUsageCostIsExact(t *testing.T) {
	cases := map[string]struct {
		cost string
		want int64
	}{
		"plain decimal":      {cost: "0.0172", want: 17_200_000},
		"exponent form":      {cost: "1.5e-05", want: 15_000},
		"rounds half up":     {cost: "0.0000000005", want: 1},
		"rounds down":        {cost: "0.0000000004", want: 0},
		"whole dollars":      {cost: "2", want: 2_000_000_000},
		"zero is reported":   {cost: "0", want: 0},
		"many decimals kept": {cost: "0.123456789123", want: 123_456_789},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, `{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"cost":`+tc.cost+`}}`)
			})
			comp, err := d.Plan(context.Background(), modeldriver.Request{Model: "m", Messages: oneMessage("x")})
			if err != nil {
				t.Fatal(err)
			}
			if comp.Usage == nil || comp.Usage.CostNanoUSD == nil {
				t.Fatal("cost should be reported")
			}
			if *comp.Usage.CostNanoUSD != tc.want {
				t.Errorf("cost %s → %d nano, want %d", tc.cost, *comp.Usage.CostNanoUSD, tc.want)
			}
		})
	}
}

func TestUsageWithoutCostLeavesCostUnknown(t *testing.T) {
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"content":"x"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`)
	})
	comp, err := d.Plan(context.Background(), modeldriver.Request{Model: "m", Messages: oneMessage("x")})
	if err != nil {
		t.Fatal(err)
	}
	if comp.Usage == nil || comp.Usage.InputTokens != 7 || comp.Usage.OutputTokens != 3 {
		t.Fatalf("usage = %+v", comp.Usage)
	}
	if comp.Usage.CostNanoUSD != nil || comp.Usage.CachedTokens != nil || comp.Usage.ReasoningTokens != nil {
		t.Error("unreported quantities must stay nil, not read as zero")
	}
}

func TestNewRequiresAPIKey(t *testing.T) {
	if _, err := openrouter.New(""); err == nil {
		t.Error("New should reject an empty API key")
	}
}

func TestPlanRejectsEmptyMessages(t *testing.T) {
	d, _ := openrouter.New("k")
	if _, err := d.Plan(context.Background(), modeldriver.Request{Model: "m"}); err == nil {
		t.Error("Plan should reject a request with no messages")
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

func TestPlanRequiresRoutingParameterSupport(t *testing.T) {
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Provider struct {
				RequireParameters bool `json:"require_parameters"`
			} `json:"provider"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		if !request.Provider.RequireParameters {
			t.Error("routing can silently ignore request constraints")
		}
		if _, err := io.WriteString(w, `{"id":"gen-test","model":"model","choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`); err != nil {
			t.Error(err)
		}
	})
	if _, err := d.Plan(context.Background(), modeldriver.Request{Model: "model", MaxTokens: 10, Messages: []modeldriver.Message{{Role: modeldriver.RoleUser, Content: "hello"}}}); err != nil {
		t.Fatal(err)
	}
}
