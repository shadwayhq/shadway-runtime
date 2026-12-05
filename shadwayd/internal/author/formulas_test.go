package author

import (
	"encoding/json"
	"testing"
)

func TestPlainValuesBecomeFormulas(t *testing.T) {
	cases := []struct {
		name         string
		graph        string
		want         map[string]string
		wantProblems int
	}{
		{
			name:  "a bool and a number",
			graph: `{"nodes":[{"id":"find","type":"look_up","values":{"with_content":true,"limit":1,"query":"inputs.q"}}]}`,
			want:  map[string]string{"with_content": "true", "limit": "1", "query": "inputs.q"},
		},
		{
			name:         "a list written inline",
			graph:        `{"nodes":[{"id":"send","type":"create","values":{"to":["a@example.com"]}}]}`,
			wantProblems: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, problems := formulas(json.RawMessage(tc.graph))
			if len(problems) != tc.wantProblems {
				t.Fatalf("problems = %v, want %d", problems, tc.wantProblems)
			}
			if tc.want == nil {
				return
			}
			var g struct {
				Nodes []struct {
					Values map[string]string `json:"values"`
				} `json:"nodes"`
			}
			if err := json.Unmarshal(out, &g); err != nil {
				t.Fatal(err)
			}
			for k, v := range tc.want {
				if g.Nodes[0].Values[k] != v {
					t.Errorf("%s = %q, want %q", k, g.Nodes[0].Values[k], v)
				}
			}
		})
	}
}
