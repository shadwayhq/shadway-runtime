package openrouter

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

const modelsPath = "/v1/models"

// Catalog is an immutable snapshot of the router's model list reduced to what
// the driver needs to answer [modeldriver.FeatureReporter]: per model, which
// features the router advertises. It is loaded once (at startup, or by an
// operator refresh that builds a new driver) and never consulted over the
// network on the request path, so feature checks stay deterministic and cheap.
//
// The catalog is a discovered ceiling, not an approval: see [WithModelFeatures]
// for how an operator allowlist narrows it.
type Catalog struct {
	features map[string]map[modeldriver.Feature]bool
}

// Models returns the bare model ids the catalog knows.
func (c *Catalog) Models() []string {
	if c == nil {
		return nil
	}
	out := make([]string, 0, len(c.features))
	for model := range c.features {
		out = append(out, model)
	}
	return out
}

// Supports reports whether the catalog advertises feature f for the model.
func (c *Catalog) Supports(model string, f modeldriver.Feature) bool {
	if c == nil {
		return false
	}
	return c.features[model][f]
}

// LoadCatalog fetches the router's model list and reduces it to a [Catalog].
// The caller bounds the call with ctx (a deployment should not hang its boot on
// the router) and decides what to do on failure — typically fall back to the
// operator allowlist alone, which is still fail-closed.
func LoadCatalog(ctx context.Context, client *http.Client, baseURL string) (*Catalog, error) {
	if client == nil {
		client = &http.Client{Timeout: defaultHTTPTimeout}
	}
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+modelsPath, nil)
	if err != nil {
		return nil, fmt.Errorf("openrouter: build catalog request: %w", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("openrouter: fetch catalog: %w", err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, responseLimit))
	if err != nil {
		return nil, fmt.Errorf("openrouter: read catalog: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, decodeError(resp.StatusCode, resp.Header, payload)
	}
	return ParseCatalog(payload)
}

// ParseCatalog reduces a raw /v1/models response to a [Catalog]. Tool support is
// read from the model's supported parameters and vision from its declared input
// modalities — the two facts the router publishes that map onto the port's
// feature vocabulary. Anything it does not publish is unsupported.
func ParseCatalog(payload []byte) (*Catalog, error) {
	var wire struct {
		Data []struct {
			ID                  string   `json:"id"`
			SupportedParameters []string `json:"supported_parameters"`
			Architecture        struct {
				InputModalities []string `json:"input_modalities"`
			} `json:"architecture"`
		} `json:"data"`
	}
	if err := json.Unmarshal(payload, &wire); err != nil {
		return nil, fmt.Errorf("openrouter: decode catalog: %w", err)
	}
	c := &Catalog{features: make(map[string]map[modeldriver.Feature]bool, len(wire.Data))}
	for _, m := range wire.Data {
		if m.ID == "" {
			continue
		}
		set := make(map[modeldriver.Feature]bool, 2)
		if contains(m.SupportedParameters, "tools") {
			set[modeldriver.FeatureTools] = true
		}
		if contains(m.Architecture.InputModalities, "image") {
			set[modeldriver.FeatureVision] = true
		}
		c.features[m.ID] = set
	}
	return c, nil
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
