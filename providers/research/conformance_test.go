package research_test

// The provider standard's acceptance test: providertest.RunProvider derives
// its assertions from the Descriptor itself — rejection fuzz from the declared
// vocabulary, output-contract checks from the declared outputs — over the fake
// Exa backend.

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/provider"
	"github.com/shadwayhq/shadway-runtime/providers/research"
	"github.com/shadwayhq/shadway-runtime/providers/research/internal/exa/exatest"
	"github.com/shadwayhq/shadway-runtime/providertest"
)

func TestConformance(t *testing.T) {
	srv := exatest.New()
	t.Cleanup(srv.Close)
	srv.Respond("/search", map[string]any{
		"requestId": "req_search",
		"results": []any{map[string]any{
			"url": "https://example.edu/withdrawal-policy", "title": "Withdrawal Policy",
			"author": "Example University Registrar", "publishedDate": "2024-01-15", "text": "A student who withdraws...",
		}},
		"costDollars": map[string]any{"total": 0.005},
	})
	srv.Respond("/findSimilar", map[string]any{
		"results": []any{map[string]any{
			"url": "https://example.gov/s-stem", "title": "NSF S-STEM", "publishedDate": "2023-06-01",
			"text": "The S-STEM program...",
		}},
		"costDollars": map[string]any{"total": 0.0025},
	})
	srv.Respond("/contents", map[string]any{
		"results": []any{map[string]any{
			"url": "https://example.edu/withdrawal-policy", "title": "Withdrawal Policy",
			"text": "A student who withdraws after the tenth day remains liable for...",
		}},
		"statuses":    []any{map[string]any{"id": "https://example.edu/withdrawal-policy", "status": "success"}},
		"costDollars": map[string]any{"total": 0.01},
	})

	newDescriptor := func(t *testing.T) provider.Descriptor {
		p, err := research.New(research.Config{APIKey: exatest.APIKey, BaseURL: srv.URL()})
		if err != nil {
			t.Fatal(err)
		}
		return p.Descriptor()
	}

	const ref = "public_web|org_1"
	providertest.RunProvider(t, providertest.Spec{
		New:        newDescriptor,
		Dispatches: srv.Count,
		Executions: map[string]shadway.Execution{
			research.ActionDeepSearch: {
				Action: shadway.Action{Name: research.ActionDeepSearch, Params: map[string]any{
					"query": "Example University scholarship withdrawal repayment policy",
				}},
				Credentials: shadway.Credentials{Ref: ref},
			},
			research.ActionSearch: {
				Action: shadway.Action{Name: research.ActionSearch, Params: map[string]any{
					"query": "Example University scholarship withdrawal repayment policy",
				}},
				Credentials: shadway.Credentials{Ref: ref},
			},
			research.ActionRead: {
				Action: shadway.Action{Name: research.ActionRead, Params: map[string]any{
					"urls": []string{"https://example.edu/withdrawal-policy"},
				}},
				Credentials: shadway.Credentials{Ref: ref},
			},
			research.ActionFind: {
				Action: shadway.Action{Name: research.ActionFind, Params: map[string]any{
					"url": "https://example.gov/s-stem",
				}},
				Credentials: shadway.Credentials{Ref: ref},
			},
		},
	})
}
