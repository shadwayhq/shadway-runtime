// Package openrouter implements shadwayd's [modeldriver.Driver] against the
// OpenRouter chat-completions API. It is a dumb transport: it renders a request,
// POSTs it, and returns the model's raw tool calls, text, and the router's own
// account of the call. No planning meaning lives here — the service's planner
// decides what a tool call means and whether the run is done.
//
// OpenRouter is a router in front of many vendors' models. The division of
// responsibility is deliberate and must hold: Shadway chooses the model (the
// qualified id an agent pins resolves here with the vendor prefix stripped, so
// "openrouter/anthropic/claude-sonnet-4.6" arrives as "anthropic/claude-sonnet-4.6"),
// OpenRouter chooses the upstream provider for that model, and Shadway owns
// execution. The driver reports which model and provider actually served each
// call so the audit trail records the truth, not the request.
//
// It uses only the standard library and the port's shared OpenAI-chat wire
// format. Like the provider modules it avoids a vendor SDK; the wire contract
// is small and stable enough to own directly.
package openrouter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver/openaichat"
)

const (
	defaultBaseURL  = "https://openrouter.ai/api"
	completionsPath = "/v1/chat/completions"
	// defaultMaxTokens bounds a response when a request leaves MaxTokens zero.
	defaultMaxTokens = openaichat.DefaultMaxTokens
	// responseLimit caps how much of a response body is read.
	responseLimit      = openaichat.ResponseLimit
	defaultHTTPTimeout = 2 * time.Minute
)

// providerPreferences asks OpenRouter to route only to providers that honor
// every request parameter; by default it may silently drop unsupported ones,
// such as tool constraints.
type providerPreferences struct {
	RequireParameters bool     `json:"require_parameters"`
	Order             []string `json:"order,omitempty"`
	// AllowFallbacks is sent only with an explicit order: false keeps a pinned
	// model on its pinned hosts instead of drifting to whichever host is free.
	AllowFallbacks *bool `json:"allow_fallbacks,omitempty"`
}

// Driver is the OpenRouter transport. It is safe for concurrent use; the durable
// loop plans many tasks at once.
type Driver struct {
	apiKey    string
	baseURL   string
	referer   string
	title     string
	http      *http.Client
	maxTokens int
	// features is the immutable per-model feature table SupportsFeature answers
	// from. It is computed once in New from the operator allowlist and the
	// catalog snapshot; nothing here ever does I/O at check time.
	features featureTable
	operator map[string][]modeldriver.Feature
	catalog  *Catalog
	// providers pins a model to specific upstream hosts, by bare model id.
	providers map[string][]string
}

var (
	_ modeldriver.Driver          = (*Driver)(nil)
	_ modeldriver.FeatureReporter = (*Driver)(nil)
)

// featureTable maps a bare model id to the features it is known to support.
type featureTable map[string]map[modeldriver.Feature]bool

// Option configures a [Driver].
type Option func(*Driver)

// WithBaseURL overrides the API host. Its main use is pointing tests at an
// httptest server; production leaves it at the OpenRouter default.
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

// WithAttribution sets the app attribution OpenRouter shows on its dashboards:
// referer is the deployment's URL (sent as HTTP-Referer), title its display
// name (X-Title). Either may be empty.
func WithAttribution(referer, title string) Option {
	return func(d *Driver) {
		d.referer = strings.TrimSpace(referer)
		d.title = strings.TrimSpace(title)
	}
}

// WithModelFeatures declares the operator-approved feature ceiling: which bare
// model ids this deployment may run and what each may be relied on for. When
// set, it is authoritative — a model it does not list is refused whatever a
// catalog says, and a feature it does not grant is withheld. Combined with a
// catalog (see [WithCatalog]) the effective support is the intersection, so an
// operator can only ever narrow what the router advertises, never widen it.
func WithModelFeatures(features map[string][]modeldriver.Feature) Option {
	return func(d *Driver) {
		d.operator = make(map[string][]modeldriver.Feature, len(features))
		for model, feats := range features {
			d.operator[model] = append([]modeldriver.Feature(nil), feats...)
		}
	}
}

// WithProviderOrder pins models to upstream hosts, keyed by bare model id
// ("deepseek/deepseek-v4.1-flash": {"deepseek"}). Hosts serving the same model
// differ in how faithfully they stream tool calls; pinning trades availability
// for one known-good implementation. Unlisted models route as OpenRouter chooses.
func WithProviderOrder(order map[string][]string) Option {
	return func(d *Driver) {
		d.providers = make(map[string][]string, len(order))
		for model, hosts := range order {
			d.providers[model] = append([]string(nil), hosts...)
		}
	}
}

// WithCatalog supplies a snapshot of the router's model catalog as the
// discovered feature ceiling. Alone it is the whole feature table; with an
// operator allowlist the two intersect. The snapshot is immutable: refreshing
// it means building a new driver, never mutating one in service.
func WithCatalog(c *Catalog) Option {
	return func(d *Driver) { d.catalog = c }
}

// New builds a driver. The API key is required; everything else has a sane
// default. A missing key is a wiring error surfaced at startup, never a failed
// first request. With neither an allowlist nor a catalog the driver supports no
// features for any model — fail closed — and will refuse every agent that
// needs one, which is the correct answer for a deployment that has declared
// nothing.
func New(apiKey string, opts ...Option) (*Driver, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("openrouter: api key is required")
	}
	d := &Driver{
		apiKey:    apiKey,
		baseURL:   defaultBaseURL,
		http:      &http.Client{Timeout: defaultHTTPTimeout},
		maxTokens: defaultMaxTokens,
	}
	for _, o := range opts {
		o(d)
	}
	d.features = buildFeatureTable(d.operator, d.catalog)
	return d, nil
}

// buildFeatureTable computes the effective feature support once. Precedence is
// explicit: the catalog is the discovered ceiling, the operator list the
// approved ceiling, and where both exist a model supports a feature only if
// both agree. A model missing from whichever source is present is unknown, and
// unknown is unsupported.
func buildFeatureTable(operator map[string][]modeldriver.Feature, catalog *Catalog) featureTable {
	table := make(featureTable)
	switch {
	case operator == nil && catalog == nil:
		return table
	case operator == nil:
		for model, feats := range catalog.features {
			table[model] = copyFeatureSet(feats)
		}
		return table
	}
	for model, feats := range operator {
		set := make(map[modeldriver.Feature]bool, len(feats))
		for _, f := range feats {
			if catalog != nil && !catalog.features[model][f] {
				continue
			}
			set[f] = true
		}
		table[model] = set
	}
	return table
}

func copyFeatureSet(in map[modeldriver.Feature]bool) map[modeldriver.Feature]bool {
	out := make(map[modeldriver.Feature]bool, len(in))
	for f, ok := range in {
		if ok {
			out[f] = true
		}
	}
	return out
}

// SupportsFeature answers from the immutable feature table built at
// construction. An unknown model, or a known model with no declared support
// for the feature, is false: resolving the "openrouter" vendor prefix says
// nothing about what a particular routed model can do, and the registry's
// contract is that an incapable model is refused at configuration time rather
// than discovered at the first screenshot or tool call.
func (d *Driver) SupportsFeature(model string, f modeldriver.Feature) bool {
	return d.features[model][f]
}

func (d *Driver) preferences(model string) providerPreferences {
	prefs := providerPreferences{RequireParameters: true}
	if hosts := d.providers[model]; len(hosts) > 0 {
		noFallbacks := false
		prefs.Order, prefs.AllowFallbacks = hosts, &noFallbacks
	}
	return prefs
}

// Plan sends one chat-completions request and returns the model's raw completion.
func (d *Driver) Plan(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
	if len(req.Messages) == 0 {
		return modeldriver.Completion{}, fmt.Errorf("openrouter: request has no messages")
	}
	wireReq, aliases, err := openaichat.Encode(req, openaichat.EncodeOptions{
		Vendor: vendor, MaxTokens: d.maxTokens, SessionID: true, Fallbacks: true,
		// Anthropic caches only up to an explicit breakpoint, so without one
		// every call re-bills the whole stable prefix at the full input rate.
		// Other routed vendors (DeepSeek, OpenAI) cache prefixes on their own.
		CacheControl: isAnthropic(req.Model),
	})
	if err != nil {
		return modeldriver.Completion{}, err
	}
	if fixedSurface(req.Model) {
		// OpenRouter lists no temperature and no tool_choice "required" for
		// these models, and require_parameters turns either into "no
		// endpoint". The model only accepts its default temperature anyway,
		// and the port lets a vendor ignore RequireTool: the caller's
		// completion check enforces it.
		wireReq.Temperature, wireReq.ToolChoice = nil, ""
	}
	body, err := json.Marshal(struct {
		openaichat.Request
		Provider providerPreferences `json:"provider"`
	}{Request: wireReq, Provider: d.preferences(req.Model)})
	if err != nil {
		return modeldriver.Completion{}, fmt.Errorf("openrouter: encode request: %w", err)
	}
	if (req.OnToolArguments != nil || req.OnText != nil) || req.ReasoningEffort != "" {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			return modeldriver.Completion{}, fmt.Errorf("openrouter: prepare stream: %w", err)
		}
		if req.OnToolArguments != nil || req.OnText != nil {
			fields["stream"] = json.RawMessage(`true`)
			fields["stream_options"] = json.RawMessage(`{"include_usage":true}`)
		}
		if req.ReasoningEffort != "" {
			reasoning, err := json.Marshal(struct {
				Effort string `json:"effort"`
			}{Effort: req.ReasoningEffort})
			if err != nil {
				return modeldriver.Completion{}, fmt.Errorf("openrouter: encode reasoning: %w", err)
			}
			fields["reasoning"] = reasoning
		}
		body, err = json.Marshal(fields)
		if err != nil {
			return modeldriver.Completion{}, fmt.Errorf("openrouter: encode stream: %w", err)
		}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, d.baseURL+completionsPath, bytes.NewReader(body))
	if err != nil {
		return modeldriver.Completion{}, fmt.Errorf("openrouter: build request: %w", err)
	}
	httpReq.Header.Set("content-type", "application/json")
	httpReq.Header.Set("authorization", "Bearer "+d.apiKey)
	if d.referer != "" {
		httpReq.Header.Set("http-referer", d.referer)
	}
	if d.title != "" {
		httpReq.Header.Set("x-title", d.title)
	}

	resp, err := d.http.Do(httpReq)
	if err != nil {
		return modeldriver.Completion{}, openaichat.TransportError(ctx, vendor, err)
	}
	defer resp.Body.Close()
	if (req.OnToolArguments != nil || req.OnText != nil) && resp.StatusCode >= 200 && resp.StatusCode < 300 && strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return decodeStream(resp.Body, aliases, req.OnToolArguments, req.OnText)
	}

	payload, err := io.ReadAll(io.LimitReader(resp.Body, responseLimit))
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
	return comp, nil
}

// fixedSurface reports whether a routed model takes neither a temperature
// nor forced tool use. Checked against OpenRouter's endpoint listings
// (supported_parameters and supports_tool_choice) on 2026-10-09.
func fixedSurface(model string) bool {
	switch model {
	case "anthropic/claude-haiku-5.5", "anthropic/claude-sonnet-5.5", "anthropic/claude-opus-5.5":
		return true
	}
	return false
}

// isAnthropic reports whether a bare routed model id is one of Anthropic's.
func isAnthropic(model string) bool {
	return strings.HasPrefix(model, "anthropic/")
}

func decodeError(status int, header http.Header, payload []byte) error {
	if envelope := openaichat.ParseError(payload); envelope != nil {
		return errorFrom(status, header, envelope, payload)
	}
	e := modeldriver.NewError(vendor, classify(status, ""), status, "", strings.TrimSpace(string(payload)), nil)
	e.RetryAfter = openaichat.RetryAfter(header)
	return e
}

// errorFrom builds the classified error for a decoded envelope. A 2xx
// response carrying an error is reported under the router's own code, since
// the HTTP status says nothing useful in that shape.
func errorFrom(status int, header http.Header, e *openaichat.ErrorEnvelope, payload []byte) error {
	if code := e.StatusCode(); code > 0 && (status < 200 || status >= 300 || code >= 400) {
		status = code
	}
	message := e.Message
	if message == "" {
		message = strings.TrimSpace(string(payload))
	}
	code := e.Metadata.ErrorType
	if code == "" {
		code = e.CodeString()
	}
	out := modeldriver.NewError(vendor, classify(status, e.Metadata.ErrorType), status, code, message, nil)
	out.RetryAfter = openaichat.RetryAfter(header)
	return out
}

// DefaultProviderOrder pins DeepSeek to hosts that stream its tool calls
// faithfully and do not train on prompts. Some hosts of the same weights have
// returned malformed or empty tool-call arguments. DeepSeek's first-party
// endpoint is absent on purpose: it may train on prompts, which accounts that
// forbid training on paid traffic refuse, and customer data must never go there.
const DefaultProviderOrder = "deepseek/deepseek-v4.1-flash=fireworks,together,novita;deepseek/deepseek-v4-pro-0813=together,novita"

// ParseProviderOrder reads "model=host,host;model=host" into a pin table for
// [WithProviderOrder]. Blank entries are skipped; a malformed entry is an error.
func ParseProviderOrder(raw string) (map[string][]string, error) {
	out := map[string][]string{}
	for _, entry := range strings.Split(raw, ";") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		model, hosts, ok := strings.Cut(entry, "=")
		model = strings.TrimSpace(model)
		if !ok || model == "" {
			return nil, fmt.Errorf("openrouter: provider order entry %q is not model=host[,host]", entry)
		}
		for _, host := range strings.Split(hosts, ",") {
			if host = strings.TrimSpace(host); host != "" {
				out[model] = append(out[model], host)
			}
		}
		if len(out[model]) == 0 {
			return nil, fmt.Errorf("openrouter: provider order for %q names no hosts", model)
		}
	}
	return out, nil
}
