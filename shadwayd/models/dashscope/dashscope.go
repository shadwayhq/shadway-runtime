// Package dashscope implements shadwayd's [modeldriver.Driver] against Alibaba
// Cloud Model Studio's OpenAI-compatible endpoint (DashScope), the first-party
// home of the Qwen models. It is a dumb transport: it renders a request, POSTs
// it, and returns the model's raw tool calls, text, and usage. No planning
// meaning lives here — the service's planner decides what a tool call means.
//
// An agent pins "dashscope/<model>" ("dashscope/qwen3-235b-a22b-instruct-2507");
// the registry strips the vendor prefix and the bare id is DashScope's own.
// DashScope has no session affinity and no model fallback, so those request
// fields are never sent, and it does not echo a provider — it is the provider.
//
// It uses only the standard library and the port's shared OpenAI-chat wire
// format; no vendor SDK.
package dashscope

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver/openaichat"
)

const (
	// vendor names this driver in every classified error it returns.
	vendor = "dashscope"
	// provider is what the audit trail records as the upstream: DashScope is
	// Alibaba's own inference service, not a router.
	provider = "alibaba"
	// defaultBaseURL is the international (Singapore) OpenAI-compatible endpoint.
	// Keys are region-scoped, so a deployment on another region overrides it.
	defaultBaseURL  = "https://dashscope-intl.aliyuncs.com/compatible-mode/v1"
	completionsPath = "/chat/completions"
	modelsPath      = "/models"
	// defaultQueueWait is how long DashScope may hold a request in its
	// server-side queue during a traffic burst before answering 429. Queuing
	// turns a burst into latency instead of a failure the loop has to back off
	// from; the vendor recommends 3–120s.
	defaultQueueWait   = 30 * time.Second
	queueWaitHeader    = "X-DashScope-Wait-Timeout"
	defaultHTTPTimeout = 2 * time.Minute
)

// Driver is the DashScope transport. It is safe for concurrent use; the durable
// loop plans many tasks at once.
type Driver struct {
	apiKey    string
	baseURL   string
	http      *http.Client
	maxTokens int
	queueWait time.Duration
	// features is the operator-declared feature table SupportsFeature answers
	// from. DashScope's catalog lists model ids but not capabilities, so the
	// operator allowlist is the only source and is authoritative.
	features map[string]map[modeldriver.Feature]bool
}

var (
	_ modeldriver.Driver          = (*Driver)(nil)
	_ modeldriver.FeatureReporter = (*Driver)(nil)
)

// Option configures a [Driver].
type Option func(*Driver)

// WithBaseURL selects the regional endpoint (keys are not interchangeable
// across regions) or points tests at an httptest server.
func WithBaseURL(u string) Option {
	return func(d *Driver) { d.baseURL = strings.TrimRight(u, "/") }
}

// WithHTTPClient supplies the HTTP client, so a caller controls timeouts,
// transport, and proxying. Its timeout must exceed the queue wait, or a
// queued request is abandoned client-side while the vendor still counts it.
func WithHTTPClient(c *http.Client) Option {
	return func(d *Driver) { d.http = c }
}

// WithMaxTokens sets the default response cap applied when a request leaves
// [modeldriver.Request.MaxTokens] zero.
func WithMaxTokens(n int) Option {
	return func(d *Driver) { d.maxTokens = n }
}

// WithQueueWait sets the server-side burst queue wait; zero asks for an
// immediate 429 instead of queuing.
func WithQueueWait(d time.Duration) Option {
	return func(drv *Driver) { drv.queueWait = d }
}

// WithModelFeatures declares which bare model ids this deployment may run and
// what each may be relied on for. It is the only feature source for this
// vendor and is authoritative: a model it does not list is refused at agent
// creation, not discovered broken at the first tool call.
func WithModelFeatures(features map[string][]modeldriver.Feature) Option {
	return func(d *Driver) {
		d.features = make(map[string]map[modeldriver.Feature]bool, len(features))
		for model, feats := range features {
			set := make(map[modeldriver.Feature]bool, len(feats))
			for _, f := range feats {
				set[f] = true
			}
			d.features[model] = set
		}
	}
}

// New builds a driver. The API key is required; everything else has a sane
// default. With no allowlist the driver supports no features for any model —
// fail closed.
func New(apiKey string, opts ...Option) (*Driver, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("dashscope: api key is required")
	}
	d := &Driver{
		apiKey:    apiKey,
		baseURL:   defaultBaseURL,
		http:      &http.Client{Timeout: defaultHTTPTimeout},
		maxTokens: openaichat.DefaultMaxTokens,
		queueWait: defaultQueueWait,
		features:  map[string]map[modeldriver.Feature]bool{},
	}
	for _, o := range opts {
		o(d)
	}
	return d, nil
}

// SupportsFeature answers from the operator allowlist. Unknown is unsupported.
func (d *Driver) SupportsFeature(model string, f modeldriver.Feature) bool {
	return d.features[model][f]
}

// Plan sends one chat-completions request and returns the model's raw completion.
func (d *Driver) Plan(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
	if len(req.Messages) == 0 {
		return modeldriver.Completion{}, fmt.Errorf("dashscope: request has no messages")
	}
	wireReq, aliases, err := openaichat.Encode(req, openaichat.EncodeOptions{Vendor: vendor, MaxTokens: d.maxTokens})
	if err != nil {
		return modeldriver.Completion{}, err
	}
	body, err := json.Marshal(wireReq)
	if err != nil {
		return modeldriver.Completion{}, fmt.Errorf("dashscope: encode request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, d.baseURL+completionsPath, bytes.NewReader(body))
	if err != nil {
		return modeldriver.Completion{}, fmt.Errorf("dashscope: build request: %w", err)
	}
	httpReq.Header.Set("content-type", "application/json")
	httpReq.Header.Set("authorization", "Bearer "+d.apiKey)
	httpReq.Header.Set(queueWaitHeader, strconv.Itoa(int(d.queueWait/time.Second)))

	resp, err := d.http.Do(httpReq)
	if err != nil {
		return modeldriver.Completion{}, openaichat.TransportError(ctx, vendor, err)
	}
	defer resp.Body.Close()

	payload, err := io.ReadAll(io.LimitReader(resp.Body, openaichat.ResponseLimit))
	if err != nil {
		return modeldriver.Completion{}, openaichat.TransportError(ctx, vendor, fmt.Errorf("read response: %w", err))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return modeldriver.Completion{}, decodeError(resp.StatusCode, resp.Header, payload)
	}
	comp, envelope, err := openaichat.Decode(vendor, payload, aliases)
	if err != nil {
		return modeldriver.Completion{}, err
	}
	if envelope != nil {
		return modeldriver.Completion{}, errorFrom(resp.StatusCode, resp.Header, envelope, payload)
	}
	comp.Provider = provider
	return comp, nil
}

// ListModels returns the bare model ids the endpoint currently serves. The
// list carries no capability information, so it cannot feed the feature
// table; the composition root uses it to warn about allowlisted models the
// vendor does not know, which is a misconfiguration worth a log line at boot.
func ListModels(ctx context.Context, client *http.Client, baseURL, apiKey string) ([]string, error) {
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+modelsPath, nil)
	if err != nil {
		return nil, fmt.Errorf("dashscope: build models request: %w", err)
	}
	req.Header.Set("authorization", "Bearer "+apiKey)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("dashscope: list models: %w", err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, openaichat.ResponseLimit))
	if err != nil {
		return nil, fmt.Errorf("dashscope: read models: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, decodeError(resp.StatusCode, resp.Header, payload)
	}
	var wire struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(payload, &wire); err != nil {
		return nil, fmt.Errorf("dashscope: decode models: %w", err)
	}
	out := make([]string, 0, len(wire.Data))
	for _, m := range wire.Data {
		if m.ID != "" {
			out = append(out, m.ID)
		}
	}
	return out, nil
}

// classify maps DashScope's error codes onto the port's classes. The vendor's
// code (a string such as "invalid_api_key" or "AllocationQuota.FreeTierOnly")
// is authoritative; the OpenAI-style type is next; the status is the fallback.
// The distinctions that matter to the loop: an exhausted free tier is billing
// (a person must act), a per-minute quota is a rate limit (it clears), and a
// content-inspection block is an invalid request (repeating it will not help).
func classify(status int, code, errType string) modeldriver.ErrorClass {
	switch code {
	case "invalid_api_key", "InvalidApiKey", "InvalidApiKey.NoApiKey":
		return modeldriver.ClassAuth
	case "AccessDenied", "Access.Denied":
		return modeldriver.ClassPermission
	case "model_not_found", "ModelNotFound", "Model.Unknown":
		return modeldriver.ClassModelUnavailable
	case "AllocationQuota.FreeTierOnly", "Arrearage", "Account.Arrearage", "insufficient_balance":
		return modeldriver.ClassBilling
	case "Throttling", "Throttling.RateQuota", "limit_requests", "Throttling.AllocationQuota",
		"insufficient_quota", "Throttling.BurstRate", "limit_burst_rate":
		return modeldriver.ClassRateLimited
	case "DataInspectionFailed", "data_inspection_failed", "InvalidParameter", "invalid_parameter_error",
		"context_length_exceeded", "RequestTooLarge":
		return modeldriver.ClassInvalidRequest
	case "InternalError", "ServiceUnavailable", "InternalError.Timeout", "RequestTimeOut":
		return modeldriver.ClassTransient
	}
	if errType == "invalid_request_error" && status < 500 {
		return modeldriver.ClassInvalidRequest
	}
	return openaichat.ClassifyStatus(status)
}

func decodeError(status int, header http.Header, payload []byte) error {
	if envelope := openaichat.ParseError(payload); envelope != nil {
		return errorFrom(status, header, envelope, payload)
	}
	e := modeldriver.NewError(vendor, classify(status, "", ""), status, "", strings.TrimSpace(string(payload)), nil)
	e.RetryAfter = openaichat.RetryAfter(header)
	return e
}

func errorFrom(status int, header http.Header, e *openaichat.ErrorEnvelope, payload []byte) error {
	message := e.Message
	if message == "" {
		message = strings.TrimSpace(string(payload))
	}
	code := e.CodeString()
	out := modeldriver.NewError(vendor, classify(status, code, e.Type), status, code, message, nil)
	out.RetryAfter = openaichat.RetryAfter(header)
	return out
}
