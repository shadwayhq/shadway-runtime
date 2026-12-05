package admission

import (
	"encoding/json"
	"fmt"
	"time"
)

// This is the JSON wire form of a policy: what ops writes into a revision's
// document column and what the resolver parses back. It is deliberately explicit
// rather than a struct-tag dump of the internal types, for two reasons. A Limit is
// tri-state — inherit, unlimited, or a concrete value including zero — so it cannot
// ride as a bare number where zero would silently read as "no limit"; it encodes
// as null (inherit), the string "unlimited", or a number (concrete). And a period
// is a Go duration string ("1m", "30s"), which an operator authoring a revision by
// hand can read, rather than a nanosecond integer.

type wirePolicy struct {
	Layers []wireLayer `json:"layers"`
}

type wireLayer struct {
	Layer string     `json:"layer"`
	Rules []wireRule `json:"rules"`
}

type wireRule struct {
	ID        string        `json:"id"`
	Plane     string        `json:"plane"`
	Resource  string        `json:"resource"`
	ScopeKind string        `json:"scope_kind"`
	Rate      *wireRate     `json:"rate,omitempty"`
	Capacity  *wireCapacity `json:"capacity,omitempty"`
}

type wireRate struct {
	Limit  json.RawMessage `json:"limit"`
	Period string          `json:"period"`
	Burst  json.RawMessage `json:"burst,omitempty"`
}

type wireCapacity struct {
	Max json.RawMessage `json:"max"`
}

// MarshalPolicy renders policy documents to the wire form. It is the inverse of
// UnmarshalPolicy, used to author a revision and to prove the round trip in tests.
func MarshalPolicy(docs []PolicyDocument) ([]byte, error) {
	wp := wirePolicy{Layers: make([]wireLayer, 0, len(docs))}
	for _, d := range docs {
		wl := wireLayer{Layer: layerToWire(d.Layer), Rules: make([]wireRule, 0, len(d.Rules))}
		for _, r := range d.Rules {
			wr := wireRule{
				ID: r.ID, Plane: r.Plane.String(), Resource: r.Resource, ScopeKind: r.ScopeKind.String(),
			}
			if r.Rate != nil {
				wr.Rate = &wireRate{
					Limit:  limitToWire(r.Rate.Rate),
					Period: r.Rate.Period.String(),
					Burst:  limitToWire(r.Rate.Burst),
				}
			}
			if r.Capacity != nil {
				wr.Capacity = &wireCapacity{Max: limitToWire(r.Capacity.Max)}
			}
			wl.Rules = append(wl.Rules, wr)
		}
		wp.Layers = append(wp.Layers, wl)
	}
	return json.Marshal(wp)
}

// UnmarshalPolicy parses a revision's document into policy documents. It rejects an
// unknown plane, scope kind, or layer rather than silently dropping a rule, so a
// malformed revision fails loud at load rather than quietly under-enforcing.
func UnmarshalPolicy(data []byte) ([]PolicyDocument, error) {
	var wp wirePolicy
	if err := json.Unmarshal(data, &wp); err != nil {
		return nil, fmt.Errorf("admission: parse policy document: %w", err)
	}
	docs := make([]PolicyDocument, 0, len(wp.Layers))
	for _, wl := range wp.Layers {
		layer, err := layerFromWire(wl.Layer)
		if err != nil {
			return nil, err
		}
		doc := PolicyDocument{Layer: layer, Rules: make([]PolicyRule, 0, len(wl.Rules))}
		for _, wr := range wl.Rules {
			plane, err := planeFromWire(wr.Plane)
			if err != nil {
				return nil, err
			}
			kind := ParseScopeKind(wr.ScopeKind)
			if kind == 0 {
				return nil, fmt.Errorf("admission: rule %q has unknown scope kind %q", wr.ID, wr.ScopeKind)
			}
			rule := PolicyRule{ID: wr.ID, Plane: plane, Resource: wr.Resource, ScopeKind: kind}
			if wr.Rate != nil {
				period, err := time.ParseDuration(wr.Rate.Period)
				if err != nil {
					return nil, fmt.Errorf("admission: rule %q has invalid period %q: %w", wr.ID, wr.Rate.Period, err)
				}
				limit, err := limitFromWire(wr.Rate.Limit)
				if err != nil {
					return nil, fmt.Errorf("admission: rule %q rate limit: %w", wr.ID, err)
				}
				burst, err := limitFromWire(wr.Rate.Burst)
				if err != nil {
					return nil, fmt.Errorf("admission: rule %q rate burst: %w", wr.ID, err)
				}
				rule.Rate = &RateRule{Algorithm: AlgorithmGCRA, Rate: limit, Period: period, Burst: burst}
			}
			if wr.Capacity != nil {
				max, err := limitFromWire(wr.Capacity.Max)
				if err != nil {
					return nil, fmt.Errorf("admission: rule %q capacity max: %w", wr.ID, err)
				}
				rule.Capacity = &CapacityRule{Max: max}
			}
			doc.Rules = append(doc.Rules, rule)
		}
		docs = append(docs, doc)
	}
	return docs, nil
}

// limitToWire encodes a tri-state limit: inherit as JSON null, unlimited as the
// string "unlimited", a concrete value (including zero) as a number.
func limitToWire(l Limit) json.RawMessage {
	switch {
	case l.IsUnlimited():
		return json.RawMessage(`"unlimited"`)
	case l.IsInherit():
		return json.RawMessage(`null`)
	default:
		v, _ := l.Value()
		b, _ := json.Marshal(v)
		return b
	}
}

// limitFromWire decodes the tri-state limit. Absent or null is inherit, the string
// "unlimited" is unlimited, a number is a concrete cap; anything else is an error.
func limitFromWire(raw json.RawMessage) (Limit, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return InheritLimit(), nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if s == "unlimited" {
			return UnlimitedLimit(), nil
		}
		return Limit{}, fmt.Errorf("unknown limit %q (want a number, null, or \"unlimited\")", s)
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil {
		return Limit{}, fmt.Errorf("limit is not a number, null, or \"unlimited\": %s", raw)
	}
	return LimitOf(n), nil
}

func layerToWire(l Layer) string {
	switch l {
	case LayerPlatform:
		return "platform"
	case LayerAllocation:
		return "allocation"
	case LayerCustomer:
		return "customer"
	default:
		return "unknown"
	}
}

func layerFromWire(s string) (Layer, error) {
	switch s {
	case "platform":
		return LayerPlatform, nil
	case "allocation":
		return LayerAllocation, nil
	case "customer":
		return LayerCustomer, nil
	default:
		return 0, fmt.Errorf("admission: unknown policy layer %q", s)
	}
}

func planeFromWire(s string) (Plane, error) {
	switch s {
	case "edge":
		return PlaneEdge, nil
	case "compute":
		return PlaneCompute, nil
	case "effect":
		return PlaneEffect, nil
	case "provider":
		return PlaneProvider, nil
	default:
		return 0, fmt.Errorf("admission: unknown plane %q", s)
	}
}
