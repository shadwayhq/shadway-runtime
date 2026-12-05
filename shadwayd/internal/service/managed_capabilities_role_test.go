package service

import (
	"encoding/json"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
)

// TestJSONSchemaCarriesRoles proves a declared input role survives into the
// stored tool schema as x-role, the only channel by which it reaches the
// resolver that decides an action's audience, and that an undeclared param
// carries none (so the resolver treats it conservatively).
func TestJSONSchemaCarriesRoles(t *testing.T) {
	raw, err := jsonSchema([]shadway.ParamSpec{
		{Key: "to", Type: shadway.ParamStringList, Role: shadway.RoleRecipient},
		{Key: "body", Type: shadway.ParamString, Role: shadway.RoleFreeText},
		{Key: "extra", Type: shadway.ParamString},
	})
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties map[string]map[string]any `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		key, want string
	}{
		{"to", "recipient"}, {"body", "free_text"}, {"extra", ""},
	}
	for _, tc := range cases {
		got, _ := schema.Properties[tc.key]["x-role"].(string)
		if got != tc.want {
			t.Errorf("%s x-role = %q, want %q", tc.key, got, tc.want)
		}
	}
}
