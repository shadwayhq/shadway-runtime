// Package anthropic implements shadwayd's [modeldriver.Driver] against the
// Anthropic Messages API. It is a dumb transport: it renders a request, POSTs it,
// and returns the model's raw tool calls and text. No planning meaning lives here —
// the service's planner decides what a tool call means and whether the run is done.
//
// It uses only the standard library. Like the provider modules, it deliberately
// avoids a vendor SDK so there is nothing to unwind if the vendor's client
// changes; the wire contract is small and stable enough to own directly.
package anthropic

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

const (
	defaultBaseURL = "https://api.anthropic.com"
	// apiVersion is the Messages API version header. It is pinned so a server-side
	// default change cannot silently alter response shapes this driver parses.
	apiVersion = "2023-06-01"
	// defaultMaxTokens bounds a response when a request leaves MaxTokens zero.
	defaultMaxTokens   = 4096
	defaultHTTPTimeout = 2 * time.Minute
)

// Driver is the Anthropic transport. It is safe for concurrent use; the durable
// loop plans many tasks at once.
type Driver struct {
	apiKey    string
	baseURL   string
	version   string
	http      *http.Client
	maxTokens int
}

var (
	_ modeldriver.Driver          = (*Driver)(nil)
	_ modeldriver.FeatureReporter = (*Driver)(nil)
)

// Option configures a [Driver].
type Option func(*Driver)

// WithBaseURL overrides the API host. Its main use is pointing tests at an
// httptest server; production leaves it at the Anthropic default.
func WithBaseURL(u string) Option {
	return func(d *Driver) { d.baseURL = strings.TrimRight(u, "/") }
}

// WithHTTPClient supplies the HTTP client, so a caller controls timeouts,
// transport, and proxying. The client's own timeout still applies alongside the
// context passed to Plan.
func WithHTTPClient(c *http.Client) Option {
	return func(d *Driver) { d.http = c }
}

// WithMaxTokens sets the default response cap applied when a request leaves
// [modeldriver.Request.MaxTokens] zero.
func WithMaxTokens(n int) Option {
	return func(d *Driver) { d.maxTokens = n }
}

// New builds a driver. The API key is required; everything else has a sane
// default. A missing key is a wiring error surfaced at startup, never a failed
// first request.
func New(apiKey string, opts ...Option) (*Driver, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("anthropic: api key is required")
	}
	d := &Driver{
		apiKey:    apiKey,
		baseURL:   defaultBaseURL,
		version:   apiVersion,
		http:      &http.Client{Timeout: defaultHTTPTimeout},
		maxTokens: defaultMaxTokens,
	}
	for _, o := range opts {
		o(d)
	}
	return d, nil
}

// vendor names this driver in every classified error it returns.
const vendor = "anthropic"

// classify maps the Messages API's error types onto the port's classes; the
// vendor's type is authoritative, the status a fallback. The driver itself
// never retries — it says what kind of failure this is and the loop decides.
func classify(status int, errType string) modeldriver.ErrorClass {
	switch errType {
	case "authentication_error":
		return modeldriver.ClassAuth
	case "permission_error":
		return modeldriver.ClassPermission
	case "billing_error":
		return modeldriver.ClassBilling
	case "rate_limit_error":
		return modeldriver.ClassRateLimited
	case "overloaded_error", "api_error":
		return modeldriver.ClassTransient
	case "invalid_request_error", "request_too_large":
		return modeldriver.ClassInvalidRequest
	case "not_found_error":
		return modeldriver.ClassModelUnavailable
	}
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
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
		http.StatusServiceUnavailable, http.StatusGatewayTimeout, 529:
		return modeldriver.ClassTransient
	}
	return modeldriver.ClassUnknown
}

// transportError classifies a failure to complete the exchange. The caller's
// own cancellation passes through unclassified.
// transportError classifies a failed HTTP exchange. Only the caller's own
// cancellation passes through unclassified; a deadline the HTTP client imposed
// on a slow response is transient, so the loop retries it rather than failing
// the run.
func transportError(ctx context.Context, err error) error {
	if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return fmt.Errorf("anthropic: send request: %w", err)
	}
	return modeldriver.NewError(vendor, modeldriver.ClassTransient, 0, "", err.Error(), err)
}

// retryAfter reads the vendor's Retry-After hint (seconds) when it sends one.
func retryAfter(h http.Header) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(h.Get("retry-after")))
	if err != nil || secs <= 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

// SupportsFeature declares what the Messages API provides for any model this
// driver serves: every current Claude model accepts image content blocks and
// tool definitions, so vision and tools are declared unconditionally rather
// than from a model list that would go stale.
func (d *Driver) SupportsFeature(_ string, f modeldriver.Feature) bool {
	switch f {
	case modeldriver.FeatureVision, modeldriver.FeatureTools:
		return true
	default:
		return false
	}
}

// Plan sends one Messages request and returns the model's raw completion.
func (d *Driver) Plan(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
	if len(req.Messages) == 0 {
		return modeldriver.Completion{}, fmt.Errorf("anthropic: request has no messages")
	}
	wireReq, err := d.encode(req)
	if err != nil {
		return modeldriver.Completion{}, err
	}
	body, err := json.Marshal(wireReq)
	if err != nil {
		return modeldriver.Completion{}, fmt.Errorf("anthropic: encode request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, d.baseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return modeldriver.Completion{}, fmt.Errorf("anthropic: build request: %w", err)
	}
	httpReq.Header.Set("content-type", "application/json")
	httpReq.Header.Set("x-api-key", d.apiKey)
	httpReq.Header.Set("anthropic-version", d.version)

	resp, err := d.http.Do(httpReq)
	if err != nil {
		return modeldriver.Completion{}, transportError(ctx, err)
	}
	defer resp.Body.Close()

	payload, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return modeldriver.Completion{}, transportError(ctx, fmt.Errorf("read response: %w", err))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return modeldriver.Completion{}, decodeError(resp.StatusCode, resp.Header, payload)
	}
	return decodeCompletion(payload)
}

// --- wire types ---------------------------------------------------------------

type wireRequest struct {
	Model        string            `json:"model"`
	MaxTokens    int               `json:"max_tokens"`
	System       json.RawMessage   `json:"system,omitempty"`
	Messages     []wireMessage     `json:"messages"`
	Tools        []wireTool        `json:"tools,omitempty"`
	ToolChoice   *wireToolChoice   `json:"tool_choice,omitempty"`
	Temperature  *float64          `json:"temperature,omitempty"`
	Thinking     *wireThinking     `json:"thinking,omitempty"`
	OutputConfig *wireOutputConfig `json:"output_config,omitempty"`
}

// wireThinking is the thinking config. The driver only ever sends type
// "disabled"; it never sends budget_tokens, which current models reject.
type wireThinking struct {
	Type string `json:"type"`
}

// wireOutputConfig carries effort, the reasoning-depth control on models
// whose thinking is adaptive.
type wireOutputConfig struct {
	Effort string `json:"effort,omitempty"`
}

// modelTraits records where a model family's request surface departs from the
// one this driver was first written against. A model not listed keeps that
// original surface, so an older model's requests are byte-for-byte unchanged.
type modelTraits struct {
	// effort: the model takes output_config.effort.
	effort bool
	// canDisableThinking: thinking {type: "disabled"} is accepted (at effort
	// high or below). Without it, "no reasoning" can only mean the lowest effort.
	canDisableThinking bool
	// fixedSampling: any temperature other than the default is a 400.
	fixedSampling bool
	// noForcedTool: tool_choice "any" or "tool" is a 400.
	noForcedTool bool
	// noPrefill: a conversation ending on an assistant turn is a 400.
	noPrefill bool
}

// familyTraits is keyed by model id prefix, so a dated snapshot id matches
// its family.
var familyTraits = []struct {
	prefix string
	traits modelTraits
}{
	{prefix: "claude-haiku-5-5", traits: modelTraits{effort: true, canDisableThinking: true, fixedSampling: true, noPrefill: true}},
	{prefix: "claude-sonnet-5-5", traits: modelTraits{effort: true, fixedSampling: true, noForcedTool: true, noPrefill: true}},
	{prefix: "claude-opus-5-5", traits: modelTraits{effort: true, fixedSampling: true, noForcedTool: true, noPrefill: true}},
}

func traitsOf(model string) modelTraits {
	for _, f := range familyTraits {
		if strings.HasPrefix(model, f.prefix) {
			return f.traits
		}
	}
	return modelTraits{}
}

// applyEffort maps the port's reasoning effort onto a model that takes
// effort. Empty keeps the model's own default. "none" turns thinking off
// where the model allows it and otherwise asks for the least; "minimal" is
// the OpenAI dialect's lowest level. Anything else passes through for the
// API to accept or reject, so a misconfigured level fails loudly.
func applyEffort(out *wireRequest, t modelTraits, effort string) {
	switch effort {
	case "":
		return
	case "none":
		if t.canDisableThinking {
			out.Thinking = &wireThinking{Type: "disabled"}
			return
		}
		effort = "low"
	case "minimal":
		effort = "low"
	}
	out.OutputConfig = &wireOutputConfig{Effort: effort}
}

// wireToolChoice is the Messages API tool_choice object; type "any" is the
// dialect's spelling of "the completion must be a tool call".
type wireToolChoice struct {
	Type string `json:"type"`
}

// wireMessage's Content is pre-marshaled: a bare JSON string for a text-only
// message (the historical wire shape, preserved byte for byte) or a content-
// block array for a multimodal one.
type wireMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// wireContentPart is one request-side content block. Only the fields for the
// block's type are set; Source carries a base64 image payload.
type wireContentPart struct {
	Type         string            `json:"type"`
	Text         string            `json:"text,omitempty"`
	Source       *wireImageSource  `json:"source,omitempty"`
	CacheControl *wireCacheControl `json:"cache_control,omitempty"`
}

// wireCacheControl marks a prompt-cache breakpoint: everything up to and
// including the block that carries it (tools, system, earlier messages) is
// cached as one prefix.
type wireCacheControl struct {
	Type string `json:"type"`
}

type wireImageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type wireTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// emptyObjectSchema is the minimal valid tool input schema, used when a tool
// declares no parameters — the API requires an object schema on every tool.
var emptyObjectSchema = json.RawMessage(`{"type":"object"}`)

func (d *Driver) encode(req modeldriver.Request) (wireRequest, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = d.maxTokens
	}
	// SessionID and FallbackModels have no Messages API counterpart: a first-
	// party endpoint is its own provider and does not substitute models.
	traits := traitsOf(req.Model)
	if traits.noPrefill && req.Messages[len(req.Messages)-1].Role == modeldriver.RoleAssistant {
		// Refused here rather than by the API: the caller's conversation is
		// wrong for this model, and a round trip would only bill the same 400.
		return wireRequest{}, modeldriver.NewError(vendor, modeldriver.ClassInvalidRequest, 0, "",
			fmt.Sprintf("%s does not accept a conversation ending on an assistant turn", req.Model), nil)
	}
	out := wireRequest{
		Model:       req.Model,
		MaxTokens:   maxTokens,
		Temperature: req.Temperature,
	}
	if traits.fixedSampling {
		// These models reject any temperature but the default, so there is
		// nothing to override; sending one would fail every call.
		out.Temperature = nil
	}
	if traits.effort {
		applyEffort(&out, traits, req.ReasoningEffort)
	}
	if req.System != "" {
		system, err := encodeSystem(req.System, req.CacheSystem)
		if err != nil {
			return wireRequest{}, err
		}
		out.System = system
	}
	for _, m := range req.Messages {
		content, err := encodeContent(m)
		if err != nil {
			return wireRequest{}, err
		}
		out.Messages = append(out.Messages, wireMessage{Role: string(m.Role), Content: content})
	}
	for _, tool := range req.Tools {
		schema := tool.InputSchema
		if len(schema) == 0 {
			schema = emptyObjectSchema
		}
		out.Tools = append(out.Tools, wireTool{
			Name:        tool.Name,
			Description: tool.Description,
			InputSchema: schema,
		})
	}
	// A model that rejects forced tool use is left on auto: the port lets a
	// vendor ignore RequireTool, and the caller's completion check enforces it.
	if req.RequireTool && len(out.Tools) > 0 && !traits.noForcedTool {
		out.ToolChoice = &wireToolChoice{Type: "any"}
	}
	return out, nil
}

// encodeSystem keeps the bare-string system prompt unless it ends a cached
// prefix: a breakpoint rides on a content block, and one on the last system
// block caches the tools (which render first) and the system together.
func encodeSystem(system string, cache bool) (json.RawMessage, error) {
	if !cache {
		return json.Marshal(system)
	}
	return json.Marshal([]wireContentPart{{Type: "text", Text: system, CacheControl: &wireCacheControl{Type: "ephemeral"}}})
}

// encodeContent renders one message body. A message without Parts keeps the
// historical bare-string encoding; Parts become a content-block array. An
// unknown part type is refused rather than dropped — silently losing a block
// would hand the model a different conversation than the caller composed.
func encodeContent(m modeldriver.Message) (json.RawMessage, error) {
	if m.Parts == nil && !m.Cache {
		return json.Marshal(m.Content)
	}
	if m.Parts == nil {
		// A cache breakpoint rides on a content block, so a cached text message
		// takes the one-block array form. The breakpoint caches tools, system,
		// and every message through this one: the part of the prompt the caller
		// promised stays identical across the task's calls.
		return json.Marshal([]wireContentPart{{Type: "text", Text: m.Content, CacheControl: &wireCacheControl{Type: "ephemeral"}}})
	}
	blocks := make([]wireContentPart, 0, len(m.Parts))
	for _, p := range m.Parts {
		switch p.Type {
		case modeldriver.PartText:
			blocks = append(blocks, wireContentPart{Type: "text", Text: p.Text})
		case modeldriver.PartImage:
			blocks = append(blocks, wireContentPart{
				Type: "image",
				Source: &wireImageSource{
					Type:      "base64",
					MediaType: p.MediaType,
					Data:      base64.StdEncoding.EncodeToString(p.ImageBytes()),
				},
			})
		default:
			return nil, fmt.Errorf("anthropic: unsupported content part type %q", p.Type)
		}
	}
	if m.Cache && len(blocks) > 0 {
		blocks[len(blocks)-1].CacheControl = &wireCacheControl{Type: "ephemeral"}
	}
	return json.Marshal(blocks)
}

type wireResponse struct {
	ID         string             `json:"id"`
	Model      string             `json:"model"`
	Content    []wireContentBlock `json:"content"`
	StopReason string             `json:"stop_reason"`
	Usage      *wireUsage         `json:"usage"`
}

// wireUsage is the Messages API's accounting. Anthropic reports tokens but not
// a price, so the decoded [modeldriver.Usage] leaves cost nil — unknown, not
// zero.
type wireUsage struct {
	InputTokens              int64              `json:"input_tokens"`
	OutputTokens             int64              `json:"output_tokens"`
	CacheReadInputTokens     *int64             `json:"cache_read_input_tokens"`
	CacheCreationInputTokens *int64             `json:"cache_creation_input_tokens"`
	CacheCreation            *wireCacheCreation `json:"cache_creation"`
}

type wireCacheCreation struct {
	FiveMinuteInputTokens *int64 `json:"ephemeral_5m_input_tokens"`
	OneHourInputTokens    *int64 `json:"ephemeral_1h_input_tokens"`
}

type wireContentBlock struct {
	Type  string          `json:"type"`
	Text  string          `json:"text,omitempty"`
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`
	// Thinking is an extended-thinking block's content, carried through as
	// Completion.Reasoning for the audit record.
	Thinking string `json:"thinking,omitempty"`
}

func decodeCompletion(payload []byte) (modeldriver.Completion, error) {
	var wr wireResponse
	if err := json.Unmarshal(payload, &wr); err != nil {
		return modeldriver.Completion{}, fmt.Errorf("anthropic: decode response: %w", err)
	}
	var out modeldriver.Completion
	var text, thinking strings.Builder
	for _, block := range wr.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
		case "thinking":
			thinking.WriteString(block.Thinking)
		case "tool_use":
			out.ToolCalls = append(out.ToolCalls, modeldriver.ToolCall{
				ID:    block.ID,
				Name:  block.Name,
				Input: block.Input,
			})
		}
	}
	out.Text = text.String()
	out.Reasoning = thinking.String()
	out.StopReason = mapStopReason(wr.StopReason)
	out.Model = wr.Model
	out.RequestID = wr.ID
	if wr.Usage != nil {
		usage := &modeldriver.Usage{
			InputTokens:  wr.Usage.InputTokens,
			OutputTokens: wr.Usage.OutputTokens,
		}
		if wr.Usage.CacheReadInputTokens != nil {
			cached := *wr.Usage.CacheReadInputTokens
			usage.CachedTokens = &cached
		}

		uncached := wr.Usage.InputTokens
		usage.UncachedInputTokens = &uncached
		usage.CacheWriteTokens = wr.Usage.CacheCreationInputTokens
		if wr.Usage.CacheCreation != nil {
			usage.CacheWrite5mTokens = wr.Usage.CacheCreation.FiveMinuteInputTokens
			usage.CacheWrite1hTokens = wr.Usage.CacheCreation.OneHourInputTokens
		}
		if err := usage.Validate(); err != nil {
			return modeldriver.Completion{}, fmt.Errorf("anthropic: decode usage: %w", err)
		}
		out.Usage = usage
	}
	return out, nil
}

func mapStopReason(s string) modeldriver.StopReason {
	switch s {
	case "end_turn", "stop_sequence":
		return modeldriver.StopEndTurn
	case "tool_use":
		return modeldriver.StopToolUse
	case "max_tokens":
		return modeldriver.StopMaxTokens
	default:
		return modeldriver.StopOther
	}
}

type wireErrorEnvelope struct {
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func decodeError(status int, header http.Header, payload []byte) error {
	var env wireErrorEnvelope
	_ = json.Unmarshal(payload, &env)
	message := env.Error.Message
	if message == "" {
		message = strings.TrimSpace(string(payload))
	}
	e := modeldriver.NewError(vendor, classify(status, env.Error.Type), status, env.Error.Type, message, nil)
	e.RetryAfter = retryAfter(header)
	return e
}
