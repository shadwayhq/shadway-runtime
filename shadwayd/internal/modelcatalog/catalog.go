// Package modelcatalog lists the models a workspace can choose from and what
// Shadway charges for each. Prices come from the billing rate card, never from
// a copy beside it: a model is in the catalog because it has a managed price,
// so the page can never show a price the invoice would not charge.
package modelcatalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// Rate card meters the catalog reads. Their names are part of the billing
// export's contract, so they are stable.
const (
	meterInput      = "model_uncached_input_tokens"
	meterOutput     = "model_output_tokens"
	meterCacheRead  = "model_cache_read_tokens"
	meterCacheWrite = "model_cache_write_tokens"
)

// Developers the API names. Anything else reads as DeveloperOther.
const (
	DeveloperAnthropic = "anthropic"
	DeveloperAlibaba   = "alibaba"
	DeveloperOpenAI    = "openai"
	DeveloperDeepSeek  = "deepseek"
	DeveloperZhipu     = "zhipu"
	DeveloperOther     = "other"
)

// Pricing is USD per million tokens as exact decimal strings, so the wire
// never carries a float price. A nil cache price means the rate card has no
// rate for it.
type Pricing struct {
	Input        string
	Output       string
	CacheRead    *string
	CacheWrite5m *string
	CacheWrite1h *string
}

// Model is one catalog entry.
type Model struct {
	// ID is the provider-qualified id an agent's model field accepts.
	ID string
	// Vendor is the route that serves the model: the adapter and model
	// connection vendor.
	Vendor    string
	Name      string
	Developer string
	// Features are what the model supports, as the vendor documents it.
	Features []modeldriver.Feature
	// Legacy models stay billable and selectable for existing agents, but the
	// page hides them by default.
	Legacy  bool
	Pricing Pricing
}

// Catalog is an immutable, ordered model list.
type Catalog struct {
	models []Model
	index  map[string]int
}

// modelInfo is what the rate card cannot say about a model.
type modelInfo struct {
	id        string
	name      string
	developer string
	features  []modeldriver.Feature
	legacy    bool
}

var (
	visionTools = []modeldriver.Feature{modeldriver.FeatureVision, modeldriver.FeatureTools}
	toolsOnly   = []modeldriver.Feature{modeldriver.FeatureTools}
)

// knownModels names and describes the rate card's models. Current models come
// first, in the order the page lists them: grouped by vendor (anthropic,
// openrouter, dashscope), best first. Features are declared here from the
// vendors' published model data rather than read from the registry, which only
// knows router models' features when a deployment configures them.
//
// A rate card model missing from this table still appears, under its raw id,
// with no declared features, after the current models.
var knownModels = []modelInfo{
	{id: "anthropic/claude-fable-5-1", name: "Claude Fable 5.1", developer: DeveloperAnthropic, features: visionTools},
	{id: "anthropic/claude-opus-5-5", name: "Claude Opus 5.5", developer: DeveloperAnthropic, features: visionTools},
	{id: "anthropic/claude-sonnet-5", name: "Claude Sonnet 5", developer: DeveloperAnthropic, features: visionTools},
	// Haiku 5.5 is billed at its list price for prompts up to 100K tokens; the
	// rate card has no prompt-size tiers, so the 5x rate above 100K is not
	// charged.
	{id: "anthropic/claude-haiku-5-5", name: "Claude Haiku 5.5", developer: DeveloperAnthropic, features: visionTools},
	{id: "openrouter/openai/gpt-6-astra", name: "GPT-6 Astra", developer: DeveloperOpenAI, features: visionTools},
	{id: "openrouter/openai/gpt-6-sol", name: "GPT-6 Sol", developer: DeveloperOpenAI, features: visionTools},
	{id: "openrouter/openai/gpt-6-luna", name: "GPT-6 Luna", developer: DeveloperOpenAI, features: visionTools},
	{id: "openrouter/anthropic/claude-haiku-5.5", name: "Claude Haiku 5.5", developer: DeveloperAnthropic, features: visionTools},
	{id: "openrouter/deepseek/deepseek-v4.1-flash", name: "DeepSeek V4.1 Flash", developer: DeveloperDeepSeek, features: visionTools},
	{id: "openrouter/z-ai/glm-5.3", name: "GLM-5.3", developer: DeveloperZhipu, features: toolsOnly},
	{id: "dashscope/qwen3.8-max", name: "Qwen3.8 Max", developer: DeveloperAlibaba, features: visionTools},
	{id: "dashscope/qwen3.8-flash", name: "Qwen3.8 Flash", developer: DeveloperAlibaba, features: visionTools},

	{id: "anthropic/claude-sonnet-4-5", name: "Claude Sonnet 4.5", developer: DeveloperAnthropic, features: visionTools, legacy: true},
	{id: "anthropic/claude-opus-4-5", name: "Claude Opus 4.5", developer: DeveloperAnthropic, features: visionTools, legacy: true},
	{id: "openrouter/anthropic/claude-sonnet-4.5", name: "Claude Sonnet 4.5", developer: DeveloperAnthropic, features: visionTools, legacy: true},
	{id: "anthropic/claude-haiku-4-5", name: "Claude Haiku 4.5", developer: DeveloperAnthropic, features: visionTools, legacy: true},
	{id: "openrouter/anthropic/claude-haiku-4.5", name: "Claude Haiku 4.5", developer: DeveloperAnthropic, features: visionTools, legacy: true},
	{id: "openrouter/anthropic/claude-opus-4.5", name: "Claude Opus 4.5", developer: DeveloperAnthropic, features: visionTools, legacy: true},
	{id: "dashscope/qwen3-235b-a22b-instruct-2507", name: "Qwen3 235B Instruct", developer: DeveloperAlibaba, features: toolsOnly, legacy: true},
	{id: "dashscope/qwen3-235b-a22b-thinking-2507", name: "Qwen3 235B Thinking", developer: DeveloperAlibaba, features: toolsOnly, legacy: true},
}

// rateCard is the slice of the Metronome catalog this package reads. Decoding
// is lenient on purpose: the billing package owns the document's full shape.
// Prices stay json.Number so fractional cents convert to dollars exactly.
type rateCard struct {
	Meters []struct {
		Meter string `json:"meter"`
		Rates []struct {
			Group      map[string]string `json:"group"`
			PriceCents json.Number       `json:"price_cents"`
		} `json:"rates"`
	} `json:"meters"`
}

// Parse builds the catalog from the rate card. Every model with an input rate
// is listed and must also have an output rate: a half-priced model is a rate
// card bug that should fail the boot.
func Parse(raw []byte) (*Catalog, error) {
	var card rateCard
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&card); err != nil {
		return nil, fmt.Errorf("modelcatalog: decode rate card: %w", err)
	}
	var ids []string
	vendors := make(map[string]string)
	prices := make(map[string]map[string]string) // price key -> model id -> dollars
	for _, m := range card.Meters {
		for _, r := range m.Rates {
			adapter, model := r.Group["adapter"], r.Group["model"]
			if adapter == "" || model == "" {
				continue
			}
			id := adapter + "/" + model
			key := m.Meter
			if m.Meter == meterCacheWrite {
				key += "/" + r.Group["cache_lifetime"]
			}
			dollars, err := centsToDollars(r.PriceCents.String())
			if err != nil {
				return nil, fmt.Errorf("modelcatalog: %s rate for %q: %w", key, id, err)
			}
			if prices[key] == nil {
				prices[key] = make(map[string]string)
			}
			if _, dup := prices[key][id]; dup {
				return nil, fmt.Errorf("modelcatalog: duplicate %s rate for %q", key, id)
			}
			prices[key][id] = dollars
			if m.Meter == meterInput {
				ids = append(ids, id)
				vendors[id] = adapter
			}
		}
	}
	if len(ids) == 0 {
		return nil, errors.New("modelcatalog: rate card prices no models")
	}
	models := make([]Model, 0, len(ids))
	for _, id := range ids {
		output, ok := prices[meterOutput][id]
		if !ok {
			return nil, fmt.Errorf("modelcatalog: %q has an input rate but no output rate", id)
		}
		m := describe(id, vendors[id])
		m.Pricing = Pricing{
			Input:        prices[meterInput][id],
			Output:       output,
			CacheRead:    optional(prices[meterCacheRead], id),
			CacheWrite5m: optional(prices[meterCacheWrite+"/5m"], id),
			CacheWrite1h: optional(prices[meterCacheWrite+"/1h"], id),
		}
		models = append(models, m)
	}
	// Current models first in table order, then everything else in rate card
	// order. The stable sort keeps rate card order among equal ranks.
	slices.SortStableFunc(models, func(a, b Model) int { return rank(a) - rank(b) })
	c := &Catalog{models: models, index: make(map[string]int, len(models))}
	for i, m := range models {
		c.index[m.ID] = i
	}
	return c, nil
}

// Models returns every model in display order. The slice is a copy.
func (c *Catalog) Models() []Model {
	out := make([]Model, len(c.models))
	copy(out, c.models)
	return out
}

// Lookup returns one model by its catalog id.
func (c *Catalog) Lookup(id string) (Model, bool) {
	i, ok := c.index[id]
	if !ok {
		return Model{}, false
	}
	return c.models[i], true
}

// Contains reports whether id is a catalog model.
func (c *Catalog) Contains(id string) bool {
	_, ok := c.index[id]
	return ok
}

// describe fills in what the rate card cannot say. An unlisted model keeps its
// raw vendor model id as its name, and its developer comes from the route: a
// first-party route only serves its own vendor's models, and a router
// namespaces each model under its developer ("openai/gpt-6-sol").
func describe(id, vendor string) Model {
	m := Model{ID: id, Vendor: vendor}
	if i := slices.IndexFunc(knownModels, func(k modelInfo) bool { return k.id == id }); i >= 0 {
		k := knownModels[i]
		m.Name, m.Developer, m.Features, m.Legacy = k.name, k.developer, slices.Clone(k.features), k.legacy
		return m
	}
	_, model, _ := strings.Cut(id, "/")
	m.Name, m.Developer = model, DeveloperOther
	switch vendor {
	case "anthropic":
		m.Developer = DeveloperAnthropic
	case "dashscope":
		m.Developer = DeveloperAlibaba
	default:
		owner, _, _ := strings.Cut(model, "/")
		switch owner {
		case "anthropic", "openai", "deepseek":
			m.Developer = owner
		case "qwen":
			m.Developer = DeveloperAlibaba
		case "z-ai", "thudm":
			m.Developer = DeveloperZhipu
		}
	}
	return m
}

// rank orders current table models by their table position, then unlisted
// models, then legacy models.
func rank(m Model) int {
	if m.Legacy {
		return 2 * len(knownModels)
	}
	if i := slices.IndexFunc(knownModels, func(k modelInfo) bool { return k.id == m.ID }); i >= 0 {
		return i
	}
	return len(knownModels)
}

func optional(prices map[string]string, id string) *string {
	dollars, ok := prices[id]
	if !ok {
		return nil
	}
	return &dollars
}

// centsToDollars divides a decimal cents amount by 100 by moving the decimal
// point, so fractional cents ("15.6") stay exact ("0.156"). It keeps at least
// two decimals, the way vendors publish prices, and no trailing zeros beyond
// them.
func centsToDollars(cents string) (string, error) {
	whole, frac, _ := strings.Cut(cents, ".")
	digits := whole + frac
	if whole == "" || digits == "" || strings.Trim(digits, "0123456789") != "" {
		return "", fmt.Errorf("price %q is not a non-negative decimal", cents)
	}
	point := len(whole) - 2
	if point < 1 {
		digits = strings.Repeat("0", 1-point) + digits
		point = 1
	}
	intPart := strings.TrimLeft(digits[:point], "0")
	if intPart == "" {
		intPart = "0"
	}
	fracPart := strings.TrimRight(digits[point:], "0")
	for len(fracPart) < 2 {
		fracPart += "0"
	}
	return intPart + "." + fracPart, nil
}
