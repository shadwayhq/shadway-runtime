// Package typesafe implements the core's [shadway.Judge] port against a
// typed-question decision API ("System One"): one POST carries a state and a map
// of choice, score, and yes/no ("noul") questions, and the answers come back
// typed, with a probability for every option and a confidence.
//
// It is a dumb transport. It renders the questions, posts them, validates the
// answers against the questions asked, and classifies failures with the
// modeldriver error classes so the service's circuit breaker and admission
// wrappers treat it like any other model call. What an answer means — whether a
// step runs or asks — is decided by the caller's decision table, never here.
package typesafe

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

const (
	// DefaultBaseURL is the API host when none is configured.
	DefaultBaseURL = "https://api.typesafe.ai"
	// DefaultModel is the model alias asked when none is configured. The
	// answering version comes back on every response and keys the verdict cache.
	DefaultModel = "jev-latest"
	// defaultTimeout bounds one call. The API answers in well under a second;
	// a slow call is worth less than asking a person, so this is tight.
	defaultTimeout = 3 * time.Second
	// maxResponseBytes bounds how much of a response is read.
	maxResponseBytes = 1 << 20
	// vendor names this judge in classified errors.
	vendor = "typesafe"
)

// Judge is the decision-API client. It is safe for concurrent use.
type Judge struct {
	apiKey  string
	baseURL string
	model   string
	http    *http.Client
}

var _ shadway.Judge = (*Judge)(nil)

// Option configures a [Judge].
type Option func(*Judge)

// WithBaseURL overrides the API host (tests point it at an httptest server).
func WithBaseURL(u string) Option {
	return func(j *Judge) {
		if u != "" {
			j.baseURL = strings.TrimRight(u, "/")
		}
	}
}

// WithModel overrides the model alias.
func WithModel(m string) Option {
	return func(j *Judge) {
		if m != "" {
			j.model = m
		}
	}
}

// WithHTTPClient supplies the HTTP client.
func WithHTTPClient(c *http.Client) Option {
	return func(j *Judge) { j.http = c }
}

// New builds a judge. The API key is required: a deployment without one does
// not construct a judge at all, and the composition root reports the judge as
// not configured.
func New(apiKey string, opts ...Option) (*Judge, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("typesafe: %w", shadway.ErrJudgeNotConfigured)
	}
	j := &Judge{apiKey: apiKey, baseURL: DefaultBaseURL, model: DefaultModel, http: &http.Client{Timeout: defaultTimeout}}
	for _, o := range opts {
		o(j)
	}
	return j, nil
}

// Model returns the configured model alias, the stable part of a cache key.
func (j *Judge) Model() string { return j.model }

// Wire shapes. Question ids are the map keys; they are not shown to the model.
type (
	wireRequest struct {
		State     json.RawMessage         `json:"state"`
		Model     string                  `json:"model"`
		Questions map[string]wireQuestion `json:"questions"`
	}
	wireQuestion struct {
		Type         string `json:"type"`
		Instructions string `json:"instructions"`
		// Criteria is a name→description map (choice), an ordered list of level
		// descriptions (score), or omitted (noul).
		Criteria any `json:"criteria,omitempty"`
	}
	wireResponse struct {
		Model   string                `json:"model"`
		Answers map[string]wireAnswer `json:"answers"`
	}
	wireAnswer struct {
		Type          string             `json:"type"`
		Choice        string             `json:"choice"`
		Noul          *float64           `json:"noul"`
		Score         *float64           `json:"score"`
		Confidence    *float64           `json:"confidence"`
		Probabilities map[string]float64 `json:"probabilities"`
	}
)

// Judge sends one batched call and returns the validated judgment. Any failure
// — transport, status, an answer that does not fit the question — is an error;
// the caller treats it as "ask a person".
func (j *Judge) Judge(ctx context.Context, req shadway.JudgeRequest) (shadway.Judgment, error) {
	if err := req.Validate(); err != nil {
		return shadway.Judgment{}, fmt.Errorf("typesafe: %w", err)
	}
	body, err := json.Marshal(encode(req, j.model))
	if err != nil {
		return shadway.Judgment{}, fmt.Errorf("typesafe: encode request: %w", err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, j.baseURL+"/v1/systemone", bytes.NewReader(body))
	if err != nil {
		return shadway.Judgment{}, fmt.Errorf("typesafe: build request: %w", err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+j.apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := j.http.Do(httpReq)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return shadway.Judgment{}, fmt.Errorf("typesafe: send request: %w", err)
		}
		return shadway.Judgment{}, modeldriver.NewError(vendor, modeldriver.ClassTransient, 0, "", err.Error(), err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return shadway.Judgment{}, modeldriver.NewError(vendor, modeldriver.ClassTransient, resp.StatusCode, "", "read response", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return shadway.Judgment{}, decodeError(resp.StatusCode, resp.Header, payload)
	}
	var wire wireResponse
	if err := json.Unmarshal(payload, &wire); err != nil {
		return shadway.Judgment{}, modeldriver.NewError(vendor, modeldriver.ClassMalformedResponse, resp.StatusCode, "", "decode response", err)
	}
	judgment, err := decode(req, wire)
	if err != nil {
		return shadway.Judgment{}, modeldriver.NewError(vendor, modeldriver.ClassMalformedResponse, resp.StatusCode, "", err.Error(), err)
	}
	return judgment, nil
}

// encode renders the port's questions in the wire shape. A score question's
// levels travel as an ordered list; their option names are recovered from the
// level index on the way back.
func encode(req shadway.JudgeRequest, model string) wireRequest {
	out := wireRequest{State: req.State, Model: model, Questions: make(map[string]wireQuestion, len(req.Questions))}
	for _, q := range req.Questions {
		wq := wireQuestion{Instructions: q.Prompt}
		switch q.Kind {
		case shadway.QuestionChoice:
			wq.Type = "choice"
			criteria := make(map[string]any, len(q.Options))
			for _, o := range q.Options {
				if o.Description == "" {
					criteria[o.Name] = nil
				} else {
					criteria[o.Name] = o.Description
				}
			}
			wq.Criteria = criteria
		case shadway.QuestionScore:
			wq.Type = "score"
			levels := make([]string, 0, len(q.Options))
			for _, o := range q.Options {
				levels = append(levels, cmp.Or(o.Description, o.Name))
			}
			wq.Criteria = levels
		case shadway.QuestionYesNo:
			wq.Type = "noul"
		}
		out.Questions[q.ID] = wq
	}
	return out
}

// decode maps wire answers onto the port's answers and proves they fit the
// questions. The response is untrusted input: a missing answer, a choice outside
// the options, or a probability out of range fails the whole call.
func decode(req shadway.JudgeRequest, wire wireResponse) (shadway.Judgment, error) {
	if wire.Model == "" {
		return shadway.Judgment{}, errors.New("response names no model")
	}
	j := shadway.Judgment{Source: shadway.JudgmentModel, Model: wire.Model}
	for _, q := range req.Questions {
		wa, ok := wire.Answers[q.ID]
		if !ok {
			return shadway.Judgment{}, fmt.Errorf("no answer for %q", q.ID)
		}
		a := shadway.Answer{QuestionID: q.ID, Kind: q.Kind}
		switch q.Kind {
		case shadway.QuestionYesNo:
			if wa.Noul == nil {
				return shadway.Judgment{}, fmt.Errorf("answer %q has no probability", q.ID)
			}
			a.Yes = *wa.Noul
		case shadway.QuestionChoice:
			if wa.Confidence == nil {
				return shadway.Judgment{}, fmt.Errorf("answer %q has no confidence", q.ID)
			}
			a.Choice, a.Confidence, a.Probabilities = wa.Choice, *wa.Confidence, wa.Probabilities
		case shadway.QuestionScore:
			if wa.Confidence == nil || wa.Score == nil {
				return shadway.Judgment{}, fmt.Errorf("answer %q has no score", q.ID)
			}
			a.Score, a.Confidence = *wa.Score, *wa.Confidence
			probs, best, err := levelProbabilities(q, wa.Probabilities)
			if err != nil {
				return shadway.Judgment{}, fmt.Errorf("answer %q: %w", q.ID, err)
			}
			a.Probabilities, a.Choice = probs, best
		}
		j.Answers = append(j.Answers, a)
	}
	j = j.Normalize()
	if err := j.Check(req.Questions); err != nil {
		return shadway.Judgment{}, err
	}
	return j, nil
}

// levelProbabilities maps a score answer's index-keyed distribution onto level
// names and picks the most probable level, the higher one on a tie: callers
// order levels from least to most risky, so a tie reads cautiously.
func levelProbabilities(q shadway.Question, wire map[string]float64) (map[string]float64, string, error) {
	probs := make(map[string]float64, len(wire))
	keys := make([]string, 0, len(wire))
	for k := range wire {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	best, bestP := "", -1.0
	for _, k := range keys {
		i, err := strconv.Atoi(k)
		if err != nil || i < 0 || i >= len(q.Options) {
			return nil, "", fmt.Errorf("unknown level %q", k)
		}
		name := q.Options[i].Name
		probs[name] = wire[k]
		if wire[k] > bestP || (wire[k] == bestP && i > indexOf(q, best)) {
			best, bestP = name, wire[k]
		}
	}
	if best == "" {
		return nil, "", errors.New("no level probabilities")
	}
	return probs, best, nil
}

func indexOf(q shadway.Question, name string) int {
	for i, o := range q.Options {
		if o.Name == name {
			return i
		}
	}
	return -1
}

// classifyStatus maps an HTTP status onto the port's error classes.
func classifyStatus(status int) modeldriver.ErrorClass {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusRequestEntityTooLarge:
		return modeldriver.ClassInvalidRequest
	case http.StatusUnauthorized:
		return modeldriver.ClassAuth
	case http.StatusPaymentRequired:
		return modeldriver.ClassBilling
	case http.StatusForbidden:
		return modeldriver.ClassPermission
	case http.StatusNotFound:
		return modeldriver.ClassModelUnavailable
	case http.StatusTooManyRequests:
		return modeldriver.ClassRateLimited
	case http.StatusRequestTimeout, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return modeldriver.ClassTransient
	}
	return modeldriver.ClassUnknown
}

func decodeError(status int, header http.Header, payload []byte) error {
	var env struct {
		Error  any `json:"error"`
		Detail any `json:"detail"`
	}
	_ = json.Unmarshal(payload, &env)
	message := strings.TrimSpace(fmt.Sprint(cmpAny(env.Error, env.Detail)))
	if message == "" || message == "<nil>" {
		message = strings.TrimSpace(string(payload))
	}
	if len(message) > 300 {
		message = message[:300]
	}
	e := modeldriver.NewError(vendor, classifyStatus(status), status, strconv.Itoa(status), message, nil)
	if secs, err := strconv.Atoi(strings.TrimSpace(header.Get("Retry-After"))); err == nil && secs > 0 {
		e.RetryAfter = time.Duration(secs) * time.Second
	}
	return e
}

func cmpAny(a, b any) any {
	if a != nil {
		return a
	}
	return b
}
