package app

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

func TestTheAuthorUsesTheStrongestAllowlistedModel(t *testing.T) {
	registry := func(models ...string) *modeldriver.Registry {
		r := modeldriver.NewRegistry()
		features := map[string][]string{}
		for _, m := range models {
			features[m] = []string{"tools"}
		}
		if err := enableCustomerModelVendors(config.Config{OpenRouterModelFeatures: features}, r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	cases := []struct {
		name     string
		cfg      config.Config
		registry *modeldriver.Registry
		want     string
	}{
		{name: "set explicitly", cfg: config.Config{ThreadModel: "openrouter/chat", AuthorModel: "openrouter/mine"},
			registry: registry("deepseek/deepseek-v4-pro-0813"), want: "openrouter/mine"},
		{name: "DeepSeek V4 Pro allowlisted", cfg: config.Config{ThreadModel: "openrouter/chat"},
			registry: registry("deepseek/deepseek-v4-pro-0813"), want: defaultAuthorModel},
		{name: "not allowlisted", cfg: config.Config{ThreadModel: "openrouter/chat"},
			registry: registry("deepseek/deepseek-v4.1-flash"), want: "openrouter/chat"},
		{name: "chat off", cfg: config.Config{}, registry: registry("deepseek/deepseek-v4-pro-0813"), want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := authorModel(tc.cfg, tc.registry); got != tc.want {
				t.Errorf("author model = %q, want %q", got, tc.want)
			}
		})
	}
}
