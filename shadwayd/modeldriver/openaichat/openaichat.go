// Package openaichat is the wire format shared by every vendor that speaks the
// OpenAI chat-completions dialect — a router like OpenRouter, a first-party API
// like Alibaba's DashScope in compatible mode. It encodes a [modeldriver.Request]
// into that JSON, decodes the response into a [modeldriver.Completion], and
// parses the error envelope. It deliberately stops there: which class a
// vendor's error code belongs to, which extra fields a vendor accepts, and
// which headers it wants are the vendor driver's knowledge, passed in.
//
// It is a subpackage of the port rather than a driver so that the drivers,
// which live in isolated modules and may import only the port and the standard
// library, can share it without sharing each other.
package openaichat

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

const (
	// ToolAliasPrefix names the opaque per-request tool aliases sent in place
	// of Shadway's own tool names (see Encode).
	ToolAliasPrefix = "sw_"
	// DefaultMaxTokens bounds a response when a request leaves MaxTokens zero.
	DefaultMaxTokens = 4096
	// ResponseLimit caps how much of a response body a driver should read.
	ResponseLimit = 8 << 20
	nanoPerUSD    = 1_000_000_000
)

// EncodeOptions is what a vendor driver knows about its dialect.
type EncodeOptions struct {
	// Vendor prefixes error messages.
	Vendor string
	// MaxTokens is the default budget when the request leaves it zero.
	MaxTokens int
	// SessionID enables the session_id field for vendors with sticky routing.
	SessionID bool
	// Fallbacks enables the models field for vendors with model fallback.
	Fallbacks bool
	// CacheControl turns [modeldriver.Message.Cache] into an Anthropic-style
	// cache_control breakpoint on the message's last content part. Only a
	// vendor that forwards explicit breakpoints should set it: a strict
	// OpenAI-dialect endpoint may reject the unknown field.
	CacheControl bool
}

// Request is the encoded request body. Vendor-specific fields are omitted
// unless the options enable them, so a vendor that would reject an unknown
// field never sees one.
type Request struct {
	Model       string    `json:"model"`
	Models      []string  `json:"models,omitempty"`
	SessionID   string    `json:"session_id,omitempty"`
	Messages    []Message `json:"messages"`
	Tools       []Tool    `json:"tools,omitempty"`
	ToolChoice  string    `json:"tool_choice,omitempty"`
	MaxTokens   int       `json:"max_tokens"`
	Temperature *float64  `json:"temperature,omitempty"`
}

// Message's Content is pre-marshaled: a bare JSON string for a text-only
// message or a content-part array for a multimodal one.
type Message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type contentPart struct {
	Type         string        `json:"type"`
	Text         string        `json:"text,omitempty"`
	ImageURL     *imageURL     `json:"image_url,omitempty"`
	CacheControl *cacheControl `json:"cache_control,omitempty"`
}

// cacheControl marks a prompt-cache breakpoint: everything up to and including
// the part that carries it (tools, system, earlier messages) is cached as one
// prefix.
type cacheControl struct {
	Type string `json:"type"`
}

type imageURL struct {
	URL string `json:"url"`
}

type Tool struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

type Function struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

// emptyObjectSchema is the minimal valid tool input schema, used when a tool
// declares no parameters — the API requires an object schema on every tool.
var emptyObjectSchema = json.RawMessage(`{"type":"object"}`)

// Encode renders the request and returns the alias table needed to read the
// model's tool calls back into Shadway's names.
//
// Tools are offered under opaque aliases ("sw_0", "sw_1", …) rather than their
// Shadway names. Shadway names carry dots ("email.send") and may carry any
// snake_case segment; OpenAI-style function names are validated by each vendor
// against its own grammar, and some reject dots outright. An alias is always
// valid, always short, never collides, and keeps every legal Shadway name —
// present and future — usable through this dialect. The real name is prepended
// to the description so the model still knows what it is calling. Tools
// arrive in deterministic order, so the alias table is reproducible.
func Encode(req modeldriver.Request, o EncodeOptions) (Request, map[string]string, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = o.MaxTokens
	}
	if maxTokens <= 0 {
		maxTokens = DefaultMaxTokens
	}
	out := Request{
		Model:       req.Model,
		MaxTokens:   maxTokens,
		Temperature: req.Temperature,
	}
	if o.SessionID {
		out.SessionID = req.SessionID
	}
	if o.Fallbacks {
		out.Models = req.FallbackModels
	}
	if req.System != "" {
		system, err := encodeContent(o.Vendor, modeldriver.Message{Content: req.System}, o.CacheControl && req.CacheSystem)
		if err != nil {
			return Request{}, nil, fmt.Errorf("%s: encode system prompt: %w", o.Vendor, err)
		}
		out.Messages = append(out.Messages, Message{Role: "system", Content: system})
	}
	for _, m := range req.Messages {
		content, err := encodeContent(o.Vendor, m, o.CacheControl && m.Cache)
		if err != nil {
			return Request{}, nil, err
		}
		out.Messages = append(out.Messages, Message{Role: string(m.Role), Content: content})
	}
	tools, aliases, err := encodeTools(o.Vendor, req.Tools)
	if err != nil {
		return Request{}, nil, err
	}
	out.Tools = tools
	if req.RequireTool && len(tools) > 0 {
		out.ToolChoice = "required"
	}
	return out, aliases, nil
}

func encodeTools(vendor string, tools []modeldriver.Tool) ([]Tool, map[string]string, error) {
	if len(tools) == 0 {
		return nil, nil, nil
	}
	out := make([]Tool, 0, len(tools))
	aliases := make(map[string]string, len(tools))
	for i, tool := range tools {
		if tool.Name == "" {
			return nil, nil, fmt.Errorf("%s: tool %d has no name", vendor, i)
		}
		alias := ToolAliasPrefix + strconv.Itoa(i)
		aliases[alias] = tool.Name
		schema := tool.InputSchema
		if len(schema) == 0 {
			schema = emptyObjectSchema
		}
		description := "[" + tool.Name + "]"
		if tool.Description != "" {
			description += " " + tool.Description
		}
		out = append(out, Tool{
			Type:     "function",
			Function: Function{Name: alias, Description: description, Parameters: schema},
		})
	}
	return out, aliases, nil
}

// encodeContent renders one message body. A message without Parts is a bare
// string; Parts become a content-part array with images as data URLs. An
// unknown part type is refused rather than dropped — silently losing a block
// would hand the model a different conversation than the caller composed.
// A breakpoint rides on a content part, so a cached text message takes the
// one-part array form.
func encodeContent(vendor string, m modeldriver.Message, cache bool) (json.RawMessage, error) {
	if m.Parts == nil && !cache {
		return json.Marshal(m.Content)
	}
	if m.Parts == nil {
		return json.Marshal([]contentPart{{Type: "text", Text: m.Content, CacheControl: &cacheControl{Type: "ephemeral"}}})
	}
	parts := make([]contentPart, 0, len(m.Parts))
	for _, p := range m.Parts {
		switch p.Type {
		case modeldriver.PartText:
			parts = append(parts, contentPart{Type: "text", Text: p.Text})
		case modeldriver.PartImage:
			parts = append(parts, contentPart{
				Type:     "image_url",
				ImageURL: &imageURL{URL: "data:" + p.MediaType + ";base64," + base64.StdEncoding.EncodeToString(p.ImageBytes())},
			})
		default:
			return nil, fmt.Errorf("%s: unsupported content part type %q", vendor, p.Type)
		}
	}
	if cache && len(parts) > 0 {
		parts[len(parts)-1].CacheControl = &cacheControl{Type: "ephemeral"}
	}
	return json.Marshal(parts)
}

// --- response -----------------------------------------------------------------

type response struct {
	ID       string   `json:"id"`
	Model    string   `json:"model"`
	Provider string   `json:"provider"`
	Choices  []choice `json:"choices"`
	Usage    *usage   `json:"usage"`
	// Error is the 2xx-with-error shape some vendors use for failures during
	// generation; a non-2xx status carries the same envelope at top level.
	Error *ErrorEnvelope `json:"error"`
}

type choice struct {
	Message      responseMessage `json:"message"`
	FinishReason string          `json:"finish_reason"`
}

type responseMessage struct {
	// Content is a string, null, or (from some vendors) a content-part array.
	Content   json.RawMessage `json:"content"`
	ToolCalls []toolCall      `json:"tool_calls"`
	// Thinking models expose their reasoning under one of two field names
	// depending on the vendor (DashScope: reasoning_content; OpenRouter and
	// others: reasoning). Either is carried through as Completion.Reasoning.
	ReasoningContent string `json:"reasoning_content"`
	Reasoning        string `json:"reasoning"`
}

type toolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function callFunction `json:"function"`
}

type callFunction struct {
	Name string `json:"name"`
	// Arguments is, per the OpenAI contract, the JSON object serialized as a
	// string; a few vendors send the object itself. Both are accepted.
	Arguments json.RawMessage `json:"arguments"`
}

type usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	// Cost is a router's charge in USD as a JSON number; kept as json.Number
	// so it converts to fixed-point exactly, never through a float64.
	Cost                    json.Number              `json:"cost"`
	PromptTokensDetails     *promptTokensDetails     `json:"prompt_tokens_details"`
	CompletionTokensDetails *completionTokensDetails `json:"completion_tokens_details"`
}

type promptTokensDetails struct {
	CachedTokens             *int64 `json:"cached_tokens"`
	CacheWriteTokens         *int64 `json:"cache_write_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
}

type completionTokensDetails struct {
	ReasoningTokens *int64 `json:"reasoning_tokens"`
}

// ErrorEnvelope is the dialect's error object. Code is a number on some
// vendors (OpenRouter: 402) and a string on others (DashScope:
// "invalid_api_key"); it is kept raw and read through [ErrorEnvelope.CodeString]
// and [ErrorEnvelope.StatusCode]. Type is the OpenAI-style error type
// ("invalid_request_error"); Metadata carries a router's canonical error_type.
type ErrorEnvelope struct {
	Code     json.RawMessage `json:"code"`
	Message  string          `json:"message"`
	Type     string          `json:"type"`
	Metadata struct {
		ErrorType    string `json:"error_type"`
		ProviderCode string `json:"provider_code"`
	} `json:"metadata"`
}

// CodeString renders the code as the vendor wrote it, without JSON quoting.
func (e *ErrorEnvelope) CodeString() string {
	raw := bytes.TrimSpace(e.Code)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
	}
	return string(raw)
}

// StatusCode returns the code as an HTTP status when it is one, else 0.
func (e *ErrorEnvelope) StatusCode() int {
	n, err := strconv.Atoi(e.CodeString())
	if err != nil || n < 100 || n > 599 {
		return 0
	}
	return n
}

type errorWrapper struct {
	Error *ErrorEnvelope `json:"error"`
}

// ParseError extracts the error envelope from a payload, or nil when the
// payload is not one.
func ParseError(payload []byte) *ErrorEnvelope {
	var w errorWrapper
	if json.Unmarshal(payload, &w) == nil && w.Error != nil {
		return w.Error
	}
	return nil
}

// Decode turns a 2xx payload into a completion. When the payload is instead
// an error envelope, it is returned as the second value for the vendor to
// classify, with a nil completion error.
func Decode(vendor string, payload []byte, aliases map[string]string) (modeldriver.Completion, *ErrorEnvelope, error) {
	var r response
	if err := json.Unmarshal(payload, &r); err != nil {
		return modeldriver.Completion{}, nil, malformed(vendor, payload, "decode response: "+err.Error(), err)
	}
	if r.Error != nil {
		return modeldriver.Completion{}, r.Error, nil
	}
	if len(r.Choices) == 0 {
		return modeldriver.Completion{}, nil, malformed(vendor, payload, "response has no choices", nil)
	}
	c := r.Choices[0]

	text, err := decodeText(vendor, c.Message.Content)
	if err != nil {
		return modeldriver.Completion{}, nil, malformed(vendor, payload, err.Error(), err)
	}
	out := modeldriver.Completion{Text: text, Model: r.Model, Provider: r.Provider, RequestID: r.ID}
	out.Reasoning = c.Message.ReasoningContent
	if out.Reasoning == "" {
		out.Reasoning = c.Message.Reasoning
	}
	for i, call := range c.Message.ToolCalls {
		name, ok := aliases[call.Function.Name]
		if !ok {
			// A name outside the alias table is a tool the model was never offered
			// — a hallucinated name, or (seen live from DashScope) an empty one on
			// a parallel call. Refusing the whole turn keeps a proposal the model
			// did not make from reaching the planner; classifying it as malformed
			// lets the loop ask again instead of dying.
			return modeldriver.Completion{}, nil, malformed(vendor, payload,
				fmt.Sprintf("tool call %d names %q, which was not offered", i, call.Function.Name), nil)
		}
		input, err := decodeArguments(call.Function.Arguments)
		if err != nil {
			return modeldriver.Completion{}, nil, malformed(vendor, payload, fmt.Sprintf("tool call %s: %v", name, err), err)
		}
		out.ToolCalls = append(out.ToolCalls, modeldriver.ToolCall{ID: call.ID, Name: name, Input: input})
	}
	out.StopReason = mapFinishReason(c.FinishReason, len(out.ToolCalls) > 0)
	if r.Usage != nil {
		u, err := decodeUsage(vendor, r.Usage)
		if err != nil {
			return modeldriver.Completion{}, nil, err
		}
		out.Usage = u
	}
	return out, nil, nil
}

// malformedSnippet bounds how much of an unusable payload rides in the error
// message: enough to see the shape in a log, never the whole body.
const malformedSnippet = 512

// malformed classifies an unusable 2xx body, keeping a bounded snippet of it
// so the next occurrence can be diagnosed from the log rather than guessed.
func malformed(vendor string, payload []byte, reason string, cause error) error {
	snippet := strings.TrimSpace(string(payload))
	if len(snippet) > malformedSnippet {
		snippet = snippet[:malformedSnippet] + "…"
	}
	msg := reason
	if snippet != "" {
		msg += " [payload: " + snippet + "]"
	}
	return modeldriver.NewError(vendor, modeldriver.ClassMalformedResponse, 0, "malformed_response", msg, cause)
}

// decodeText accepts the three content shapes seen in practice: a string, null,
// or an array of parts whose text is concatenated.
func decodeText(vendor string, raw json.RawMessage) (string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil
	}
	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return "", fmt.Errorf("%s: decode content: %w", vendor, err)
		}
		return s, nil
	case '[':
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return "", fmt.Errorf("%s: decode content parts: %w", vendor, err)
		}
		var text strings.Builder
		for _, p := range parts {
			if p.Type == "text" {
				text.WriteString(p.Text)
			}
		}
		return text.String(), nil
	default:
		return "", fmt.Errorf("%s: content is neither a string nor a part array", vendor)
	}
}

// decodeArguments yields the tool input as raw JSON. Empty means the model
// passed nothing, which is an empty object. A string is the OpenAI-standard
// form and is unquoted; an object is passed through. Either way the result must
// be valid JSON — the planner validates the schema, but a transport must not
// hand it bytes that are not even JSON.
func decodeArguments(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage(`{}`), nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, fmt.Errorf("arguments string is malformed: %w", err)
		}
		if strings.TrimSpace(s) == "" {
			return json.RawMessage(`{}`), nil
		}
		trimmed = []byte(s)
	}
	if !json.Valid(trimmed) {
		return nil, fmt.Errorf("arguments are not valid JSON")
	}
	return json.RawMessage(trimmed), nil
}

// mapFinishReason translates the dialect's finish reason. A "stop" that
// nonetheless carries tool calls is reported as tool use: some vendors finish
// that way, and the planner must see the calls as the turn's intent.
func mapFinishReason(reason string, hasToolCalls bool) modeldriver.StopReason {
	switch reason {
	case "tool_calls":
		return modeldriver.StopToolUse
	case "stop":
		if hasToolCalls {
			return modeldriver.StopToolUse
		}
		return modeldriver.StopEndTurn
	case "length":
		return modeldriver.StopMaxTokens
	default:
		return modeldriver.StopOther
	}
}

func decodeUsage(vendor string, u *usage) (*modeldriver.Usage, error) {
	out := &modeldriver.Usage{InputTokens: u.PromptTokens, OutputTokens: u.CompletionTokens}
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens != nil {
		cached := *u.PromptTokensDetails.CachedTokens
		out.CachedTokens = &cached
	}

	if details := u.PromptTokensDetails; details != nil {
		out.CacheWriteTokens = details.CacheWriteTokens
		if details.CacheCreationInputTokens != nil {
			if out.CacheWriteTokens != nil && *out.CacheWriteTokens != *details.CacheCreationInputTokens {
				return nil, fmt.Errorf("%s: conflicting cache creation quantities", vendor)
			}
			out.CacheWriteTokens = details.CacheCreationInputTokens
		}
		for _, quantity := range []*int64{out.CachedTokens, out.CacheWriteTokens} {
			if quantity != nil && (*quantity < 0 || *quantity > u.PromptTokens) {
				return nil, fmt.Errorf("%s: cache quantity outside prompt total", vendor)
			}
		}
	}
	// In this dialect prompt_tokens is the whole input, and a vendor that does
	// not report a cache category does not bill it separately: unreported reads
	// or writes are charged as ordinary input. So the uncached quantity is always
	// the total less whatever was reported. Leaving it unknown whenever a
	// category was absent left the priced input meter empty, and most of these
	// vendors never report cache writes, so their input went unbilled. The
	// absent categories themselves stay nil; they are never invented.
	var read, write int64
	if out.CachedTokens != nil {
		read = *out.CachedTokens
	}
	if out.CacheWriteTokens != nil {
		write = *out.CacheWriteTokens
	}
	if u.PromptTokens < 0 || read > u.PromptTokens || write > u.PromptTokens-read {
		return nil, fmt.Errorf("%s: cache quantities exceed prompt tokens", vendor)
	}
	uncached := u.PromptTokens - read - write
	out.UncachedInputTokens = &uncached
	if u.CompletionTokensDetails != nil && u.CompletionTokensDetails.ReasoningTokens != nil {
		reasoning := *u.CompletionTokensDetails.ReasoningTokens
		out.ReasoningTokens = &reasoning
	}
	if u.Cost != "" {
		nano, err := USDToNano(u.Cost.String())
		if err != nil {
			return nil, fmt.Errorf("%s: decode usage cost: %w", vendor, err)
		}
		out.CostNanoUSD = &nano
	}
	if err := out.Validate(); err != nil {
		return nil, fmt.Errorf("%s: decode usage: %w", vendor, err)
	}
	return out, nil
}

// USDToNano converts a decimal dollar amount to integer nano-dollars exactly,
// rounding half away from zero at the ninth decimal. It goes through big.Rat so
// an amount like "0.0000012345" or "1.5e-05" never touches a float64.
func USDToNano(amount string) (int64, error) {
	r, ok := new(big.Rat).SetString(amount)
	if !ok {
		return 0, fmt.Errorf("%q is not a decimal number", amount)
	}
	r.Mul(r, big.NewRat(nanoPerUSD, 1))
	// Round half away from zero: floor(|r| + 1/2) with the sign restored.
	num := new(big.Int).Abs(r.Num())
	den := r.Denom()
	num.Mul(num, big.NewInt(2)).Add(num, den)
	num.Quo(num, new(big.Int).Mul(den, big.NewInt(2)))
	if r.Sign() < 0 {
		num.Neg(num)
	}
	if !num.IsInt64() {
		return 0, fmt.Errorf("%q does not fit in nano-dollars", amount)
	}
	return num.Int64(), nil
}

// --- errors ---------------------------------------------------------------------

// ClassifyStatus is the dialect-wide fallback from an HTTP status to a class,
// for a vendor whose own code did not decide it. Unknown stays Unknown: a
// guessed "transient" would retry a permanent fault.
func ClassifyStatus(status int) modeldriver.ErrorClass {
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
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
		http.StatusServiceUnavailable, http.StatusGatewayTimeout, 524, 529:
		return modeldriver.ClassTransient
	}
	return modeldriver.ClassUnknown
}

// TransportError classifies a failure to complete the HTTP exchange at all. A
// cancelled or expired caller context is the caller's decision, not a vendor
// fault, and is passed through unclassified so the loop sees its own
// cancellation. Everything else is transient, including a deadline the HTTP
// client itself imposed: a model that reasons past the client timeout is a slow
// vendor to retry, not a reason to fail a durable run.
func TransportError(ctx context.Context, vendor string, err error) error {
	if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return fmt.Errorf("%s: send request: %w", vendor, err)
	}
	return modeldriver.NewError(vendor, modeldriver.ClassTransient, 0, "", err.Error(), err)
}

// RetryAfter reads the Retry-After hint (seconds) when the vendor sends one.
func RetryAfter(h http.Header) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After")))
	if err != nil || secs <= 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}
