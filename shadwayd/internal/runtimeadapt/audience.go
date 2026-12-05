package runtimeadapt

import (
	"encoding/json"
	"sort"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/classify"
)

// Audience is who an action reaches outside the organization. It is what turns
// an action external: it raises the assessed consequence, applies the inference
// taint, and bounds where a protected value may be disclosed. It is therefore
// decided from what a parameter MEANS, never from what it is called.
//
// A parameter's meaning comes from its declared input role (the x-role keyword a
// vocabulary renders into the pinned tool schema). A recipient is audience; any
// other declared role is not. A parameter with no declared role — a legacy
// revision pinned before roles existed, or a customer-authored JSON-schema tool —
// is audience when its value, as a whole, parses as an email address, a phone
// number, or a web URL. That fallback is deliberately broad: a wrong guess makes
// an internal action look external (a question to a person), never the reverse.

// toolRoles reads the declared input role of each property of a tool schema. A
// role outside the closed set is dropped, so the parameter falls back to the
// conservative value test rather than trusting an unknown word.
func toolRoles(inputSchema []byte) map[string]shadway.ParamRole {
	if len(inputSchema) == 0 {
		return nil
	}
	var schema struct {
		Properties map[string]struct {
			Role string `json:"x-role"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(inputSchema, &schema); err != nil {
		return nil
	}
	var roles map[string]shadway.ParamRole
	for key, prop := range schema.Properties {
		role := shadway.ParamRole(prop.Role)
		if !role.Valid() {
			continue
		}
		if roles == nil {
			roles = make(map[string]shadway.ParamRole, len(schema.Properties))
		}
		roles[key] = role
	}
	return roles
}

// isAudienceParam reports whether a parameter names who the action reaches: a
// declared recipient, or an undeclared parameter with a destination-shaped value.
func isAudienceParam(value any, role shadway.ParamRole) bool {
	return len(audienceValues(value, role)) > 0
}

// audienceValues returns the audience a parameter contributes. A declared
// recipient contributes every string it holds, parsed or not: the vocabulary said
// so. An undeclared parameter contributes only its destination-shaped strings.
func audienceValues(value any, role shadway.ParamRole) []string {
	if role != "" && role != shadway.RoleRecipient {
		return nil
	}
	values := stringValues(value)
	if role == shadway.RoleRecipient {
		return values
	}
	var out []string
	for _, v := range values {
		if _, ok := classify.ParseDestination(v); ok {
			out = append(out, v)
		}
	}
	return out
}

// inferAudience is the sorted, de-duplicated audience of an action's params.
func inferAudience(params map[string]any, roles map[string]shadway.ParamRole) []string {
	var audience []string
	for key, value := range params {
		audience = append(audience, audienceValues(value, roles[key])...)
	}
	sort.Strings(audience)
	return compactStrings(audience)
}

// stringValues flattens a string or string-list param value.
func stringValues(value any) []string {
	switch value := value.(type) {
	case string:
		return []string{value}
	case []string:
		return value
	case []any:
		var out []string
		for _, item := range value {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}
