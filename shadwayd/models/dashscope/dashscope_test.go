package dashscope_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/models/dashscope"
)

func newDriver(t *testing.T, handler http.HandlerFunc, opts ...dashscope.Option) *dashscope.Driver {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	d, err := dashscope.New("sk-test", append([]dashscope.Option{dashscope.WithBaseURL(srv.URL)}, opts...)...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d
}

func oneMessage(content string) []modeldriver.Message {
	return []modeldriver.Message{{Role: modeldriver.RoleUser, Content: content}}
}

// TestPlanEncodesRequestAndDecodesToolCall pins the request shape DashScope
// accepts (no session_id, no models, the queue-wait header) and the tool-call
// shape it returns — the exact response observed live from
// qwen3-235b-a22b-instruct-2507.
func TestPlanEncodesRequestAndDecodesToolCall(t *testing.T) {
	var seen map[string]json.RawMessage
	var wait string
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Errorf("Authorization = %q", got)
		}
		if r.URL.Path != "/chat/completions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		wait = r.Header.Get("X-DashScope-Wait-Timeout")
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &seen); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"","role":"assistant","tool_calls":[{"function":{"arguments":"{\"to\": \"a@b.com\", \"body\": \"hello\"}","name":"sw_0"},"id":"call_492d","index":0,"type":"function"}]},"finish_reason":"tool_calls","index":0,"logprobs":null}],"object":"chat.completion","usage":{"prompt_tokens":174,"completion_tokens":29,"total_tokens":203},"created":1,"model":"qwen3-235b-a22b-instruct-2507","id":"chatcmpl-6720"}`)
	}, dashscope.WithQueueWait(45*time.Second))

	comp, err := d.Plan(context.Background(), modeldriver.Request{
		Model: "qwen3-235b-a22b-instruct-2507", System: "Use tools.", Messages: oneMessage("Send an email"),
		SessionID: "tsk_1", FallbackModels: []string{"other"},
		Tools: []modeldriver.Tool{{Name: "email.send", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if _, ok := seen["session_id"]; ok {
		t.Error("session_id must not be sent to a vendor without session affinity")
	}
	if _, ok := seen["models"]; ok {
		t.Error("models must not be sent to a vendor without model fallback")
	}
	if wait != "45" {
		t.Errorf("queue wait header = %q, want 45", wait)
	}
	if len(comp.ToolCalls) != 1 || comp.ToolCalls[0].Name != "email.send" || string(comp.ToolCalls[0].Input) != `{"to": "a@b.com", "body": "hello"}` {
		t.Fatalf("tool calls = %+v", comp.ToolCalls)
	}
	if comp.StopReason != modeldriver.StopToolUse {
		t.Errorf("stop reason = %q", comp.StopReason)
	}
	if comp.Model != "qwen3-235b-a22b-instruct-2507" || comp.Provider != "alibaba" || comp.RequestID != "chatcmpl-6720" {
		t.Errorf("provenance = %q %q %q", comp.Model, comp.Provider, comp.RequestID)
	}
	if comp.Usage == nil || comp.Usage.InputTokens != 174 || comp.Usage.OutputTokens != 29 || comp.Usage.CostNanoUSD != nil {
		t.Errorf("usage = %+v (cost must be unknown, not zero)", comp.Usage)
	}
}

// TestErrorsAreClassified pins the vendor's live error shapes: a string code
// inside an OpenAI-style envelope, with the free-tier exhaustion as billing and
// per-minute quotas as rate limits.
func TestErrorsAreClassified(t *testing.T) {
	cases := map[string]struct {
		status    int
		body      string
		wantClass modeldriver.ErrorClass
		wantCode  string
	}{
		"bad key":             {status: 401, body: `{"error":{"message":"Incorrect API key provided.","type":"invalid_request_error","param":null,"code":"invalid_api_key"},"request_id":"r"}`, wantClass: modeldriver.ClassAuth, wantCode: "invalid_api_key"},
		"unknown model":       {status: 404, body: `{"error":{"message":"The model does not exist","type":"invalid_request_error","code":"model_not_found"}}`, wantClass: modeldriver.ClassModelUnavailable, wantCode: "model_not_found"},
		"free tier exhausted": {status: 403, body: `{"error":{"message":"The free tier of the model has been exhausted.","type":"forbidden","code":"AllocationQuota.FreeTierOnly"}}`, wantClass: modeldriver.ClassBilling, wantCode: "AllocationQuota.FreeTierOnly"},
		"rpm limit":           {status: 429, body: `{"error":{"message":"Requests rate limit exceeded","type":"rate_limit_error","code":"limit_requests"}}`, wantClass: modeldriver.ClassRateLimited, wantCode: "limit_requests"},
		"tpm quota":           {status: 429, body: `{"error":{"message":"Allocated quota exceeded","type":"insufficient_quota","code":"insufficient_quota"}}`, wantClass: modeldriver.ClassRateLimited, wantCode: "insufficient_quota"},
		"content inspection":  {status: 400, body: `{"error":{"message":"Output data may contain inappropriate content.","type":"data_inspection_failed","code":"data_inspection_failed"}}`, wantClass: modeldriver.ClassInvalidRequest, wantCode: "data_inspection_failed"},
		"bad parameter":       {status: 400, body: `{"error":{"message":"bad","type":"invalid_request_error","code":"some_new_code"}}`, wantClass: modeldriver.ClassInvalidRequest, wantCode: "some_new_code"},
		"internal error":      {status: 500, body: `{"error":{"message":"boom","type":"server_error","code":"InternalError"}}`, wantClass: modeldriver.ClassTransient, wantCode: "InternalError"},
		"plain text 502":      {status: 502, body: `bad gateway`, wantClass: modeldriver.ClassTransient},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			_, err := d.Plan(context.Background(), modeldriver.Request{Model: "m", Messages: oneMessage("x")})
			var e *modeldriver.Error
			if !errors.As(err, &e) {
				t.Fatalf("want *modeldriver.Error, got %v", err)
			}
			if e.Vendor != "dashscope" || e.Class != tc.wantClass || e.StatusCode != tc.status || e.Code != tc.wantCode {
				t.Errorf("error = %+v, want class %s status %d code %q", e, tc.wantClass, tc.status, tc.wantCode)
			}
		})
	}
}

// TestNamelessParallelToolCallIsMalformedNotFatal pins the live failure: the
// vendor occasionally emits a parallel tool call with an empty function name.
// The turn is refused (no proposal may be invented for it) but classified as
// a retriable malformed response, so the loop asks again rather than dying.
func TestNamelessParallelToolCallIsMalformedNotFatal(t *testing.T) {
	d := newDriver(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"choices":[{"message":{"content":"","tool_calls":[{"function":{"arguments":"{\"summary\":\"sending\"}","name":"sw_1"},"id":"call_a","index":0,"type":"function"},{"function":{"arguments":"{\"to\":[\"a@b.com\"]}","name":""},"id":"call_b","index":1,"type":"function"}]},"finish_reason":"tool_calls"}],"model":"qwen3-235b-a22b-instruct-2507","id":"chatcmpl-1"}`)
	})
	_, err := d.Plan(context.Background(), modeldriver.Request{
		Model: "m", Messages: oneMessage("x"), Tools: []modeldriver.Tool{{Name: "email.send"}, {Name: "note"}},
	})
	if err == nil {
		t.Fatal("a nameless tool call must not become a completion")
	}
	var e *modeldriver.Error
	if !errors.As(err, &e) || e.Class != modeldriver.ClassMalformedResponse || !e.Class.Retriable() {
		t.Fatalf("want a retriable malformed_response, got %v", err)
	}
}

func TestSupportsFeatureIsOperatorAllowlistOnly(t *testing.T) {
	none, _ := dashscope.New("k")
	if none.SupportsFeature("qwen3-235b-a22b-instruct-2507", modeldriver.FeatureTools) {
		t.Error("with nothing declared nothing is supported")
	}
	d, _ := dashscope.New("k", dashscope.WithModelFeatures(map[string][]modeldriver.Feature{
		"qwen3-235b-a22b-instruct-2507": {modeldriver.FeatureTools},
	}))
	if !d.SupportsFeature("qwen3-235b-a22b-instruct-2507", modeldriver.FeatureTools) {
		t.Error("declared feature must be supported")
	}
	if d.SupportsFeature("qwen3-235b-a22b-instruct-2507", modeldriver.FeatureVision) {
		t.Error("undeclared feature must be withheld")
	}
	if d.SupportsFeature("qwen3-max", modeldriver.FeatureTools) {
		t.Error("unlisted model must be refused")
	}
}

func TestListModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" || r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("request = %s %s auth %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		io.WriteString(w, `{"object":"list","data":[{"id":"qwen3.8-flash","object":"model"},{"id":"kimi-k3","object":"model"}]}`)
	}))
	t.Cleanup(srv.Close)
	models, err := dashscope.ListModels(context.Background(), srv.Client(), srv.URL, "k")
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0] != "qwen3.8-flash" {
		t.Errorf("models = %v", models)
	}
}

func TestNewRequiresAPIKey(t *testing.T) {
	if _, err := dashscope.New(""); err == nil {
		t.Error("New should reject an empty API key")
	}
}
