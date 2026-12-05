package typesafe

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

func request() shadway.JudgeRequest {
	return shadway.JudgeRequest{
		State: json.RawMessage(`{"element":{"role":"button","name":"Place order"}}`),
		Questions: []shadway.Question{
			{ID: "effect_class", Kind: shadway.QuestionChoice, Prompt: "What does it do?", Options: []shadway.Option{{Name: "navigate", Description: "moves"}, {Name: "pay"}}},
			{ID: "on_task", Kind: shadway.QuestionYesNo, Prompt: "Is it on task?"},
			{ID: "risk", Kind: shadway.QuestionScore, Prompt: "How risky?", Options: []shadway.Option{{Name: "low", Description: "harmless"}, {Name: "high", Description: "costly"}}},
		},
	}
}

// documentedResponse is the response body shape the API documents.
const documentedResponse = `{
  "model": "jev-1.13.0",
  "answers": {
    "effect_class": {"type": "choice", "choice": "pay", "confidence": 0.78, "probabilities": {"pay": 0.85, "navigate": 0.15}},
    "on_task": {"type": "noul", "noul": 0.9},
    "risk": {"type": "score", "score": 1.0, "confidence": 1.0, "legend": {"0": "harmless", "1": "costly"}, "probabilities": {"0": 0.0, "1": 1.0}}
  },
  "usage": {"input_tokens": 392, "output_tokens": 65}
}`

func TestJudgeSpeaksTheDocumentedWireShape(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/systemone" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer sk-test" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Errorf("decode body: %v", err)
		}
		_, _ = io.WriteString(w, documentedResponse)
	}))
	defer srv.Close()

	j, err := New("sk-test", WithBaseURL(srv.URL))
	if err != nil {
		t.Fatal(err)
	}
	judgment, err := j.Judge(context.Background(), request())
	if err != nil {
		t.Fatalf("Judge: %v", err)
	}

	if got["model"] != DefaultModel {
		t.Errorf("model = %v, want %s", got["model"], DefaultModel)
	}
	questions, _ := got["questions"].(map[string]any)
	choice, _ := questions["effect_class"].(map[string]any)
	if choice["type"] != "choice" || choice["instructions"] != "What does it do?" {
		t.Errorf("choice question = %v", choice)
	}
	criteria, _ := choice["criteria"].(map[string]any)
	if criteria["navigate"] != "moves" || criteria["pay"] != nil {
		t.Errorf("choice criteria = %v", criteria)
	}
	if noul, _ := questions["on_task"].(map[string]any); noul["type"] != "noul" || noul["criteria"] != nil {
		t.Errorf("noul question = %v", noul)
	}
	if score, _ := questions["risk"].(map[string]any); score["type"] != "score" {
		t.Errorf("score question = %v", score)
	}

	if judgment.Model != "jev-1.13.0" || judgment.Source != shadway.JudgmentModel {
		t.Errorf("judgment meta = %q %q", judgment.Model, judgment.Source)
	}
	class, _ := judgment.Answer("effect_class")
	if class.Choice != "pay" || class.Confidence != 0.78 || class.Probabilities["pay"] != 0.85 {
		t.Errorf("choice answer = %+v", class)
	}
	onTask, _ := judgment.Answer("on_task")
	if onTask.Yes != 0.9 || onTask.Confidence < 0.79 || onTask.Confidence > 0.81 {
		t.Errorf("yes/no answer = %+v, want derived confidence 0.8", onTask)
	}
	risk, _ := judgment.Answer("risk")
	if risk.Choice != "high" || risk.Score != 1 || risk.Probabilities["high"] != 1 {
		t.Errorf("score answer = %+v", risk)
	}
}

func TestJudgeClassifiesFailures(t *testing.T) {
	cases := []struct {
		name      string
		status    int
		body      string
		header    map[string]string
		wantClass modeldriver.ErrorClass
		wantRetry time.Duration
	}{
		{"rate limited", 429, `{"detail":"slow down"}`, map[string]string{"Retry-After": "3"}, modeldriver.ClassRateLimited, 3 * time.Second},
		{"outage", 503, `oops`, nil, modeldriver.ClassTransient, 0},
		{"bad key", 401, `{"error":"invalid key"}`, nil, modeldriver.ClassAuth, 0},
		{"bad request", 422, `{"detail":[{"msg":"too many options"}]}`, nil, modeldriver.ClassInvalidRequest, 0},
		{"answer outside the options", 200, strings.Replace(documentedResponse, `"choice": "pay"`, `"choice": "delete"`, 1), nil, modeldriver.ClassMalformedResponse, 0},
		{"missing answer", 200, `{"model":"jev-1","answers":{}}`, nil, modeldriver.ClassMalformedResponse, 0},
		{"no model", 200, strings.Replace(documentedResponse, `"model": "jev-1.13.0",`, ``, 1), nil, modeldriver.ClassMalformedResponse, 0},
		{"not json", 200, `<html>`, nil, modeldriver.ClassMalformedResponse, 0},
		{"noul out of range", 200, strings.Replace(documentedResponse, `"noul": 0.9`, `"noul": 1.9`, 1), nil, modeldriver.ClassMalformedResponse, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				for k, v := range tc.header {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			j, _ := New("sk-test", WithBaseURL(srv.URL))
			_, err := j.Judge(context.Background(), request())
			var e *modeldriver.Error
			if !errors.As(err, &e) {
				t.Fatalf("err = %v, want a classified error", err)
			}
			if e.Class != tc.wantClass || e.RetryAfter != tc.wantRetry {
				t.Fatalf("class/retry = %s/%v, want %s/%v", e.Class, e.RetryAfter, tc.wantClass, tc.wantRetry)
			}
		})
	}
}

func TestJudgeTimesOut(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	j, _ := New("sk-test", WithBaseURL(srv.URL), WithHTTPClient(&http.Client{Timeout: 50 * time.Millisecond}))
	_, err := j.Judge(context.Background(), request())
	if modeldriver.ClassOf(err) != modeldriver.ClassTransient {
		t.Fatalf("timeout err = %v, want transient", err)
	}
}

func TestNewRequiresKey(t *testing.T) {
	if _, err := New(""); !errors.Is(err, shadway.ErrJudgeNotConfigured) {
		t.Fatalf("New(\"\") = %v, want ErrJudgeNotConfigured", err)
	}
}

func TestJudgeRejectsInvalidRequestBeforeSending(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer srv.Close()
	j, _ := New("sk-test", WithBaseURL(srv.URL))
	if _, err := j.Judge(context.Background(), shadway.JudgeRequest{State: shadway.TextState("x")}); err == nil || called {
		t.Fatalf("invalid request: err=%v called=%v", err, called)
	}
}

// TestLive calls the real API. It runs only when SHADWAYD_TYPESAFE_API_KEY is
// set, so CI without the secret skips it.
func TestLive(t *testing.T) {
	key := os.Getenv("SHADWAYD_TYPESAFE_API_KEY")
	if key == "" {
		t.Skip("SHADWAYD_TYPESAFE_API_KEY unset; skipping live decision-API test")
	}
	j, err := New(key, WithBaseURL(os.Getenv("SHADWAYD_TYPESAFE_BASE_URL")), WithModel(os.Getenv("SHADWAYD_TYPESAFE_MODEL")),
		WithHTTPClient(&http.Client{Timeout: 10 * time.Second}))
	if err != nil {
		t.Fatal(err)
	}
	got, err := j.Judge(context.Background(), request())
	if err != nil {
		t.Fatalf("live Judge: %v", err)
	}
	if a, _ := got.Answer("effect_class"); a.Choice != "pay" {
		t.Errorf("live: a Place order button judged %q, want pay", a.Choice)
	}
}
