package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/shadwayhq/shadway-runtime"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

type nopDriver struct{}

func (nopDriver) Plan(context.Context, modeldriver.Request) (modeldriver.Completion, error) {
	return modeldriver.Completion{}, errors.New("unused")
}

// SupportsFeature allows tools on every model but "locked", standing in for
// a model the operator's allowlist doesn't list.
func (nopDriver) SupportsFeature(model string, _ modeldriver.Feature) bool { return model != "locked" }

// TestBuildJudgeDropInKeys proves the drop-in-keys rule: no key and no usable
// fallback leaves the judge not configured (callers use deterministic rules),
// and each key turns on exactly its part.
func TestBuildJudgeDropInKeys(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reg := modeldriver.NewRegistry()
	reg.Register("anthropic", nopDriver{})
	cases := []struct {
		name         string
		cfg          config.ClassifierConfig
		browserModel string
		registry     *modeldriver.Registry
		wantPrimary  bool
		wantFallback bool
	}{
		{"nothing configured", config.ClassifierConfig{FallbackEnabled: true}, "", nil, false, false},
		{"fallback model unsupported", config.ClassifierConfig{FallbackEnabled: true}, "other/model", reg, false, false},
		{"fallback from browser model", config.ClassifierConfig{FallbackEnabled: true}, "anthropic/m", reg, false, true},
		{"fallback disabled", config.ClassifierConfig{FallbackEnabled: false}, "anthropic/m", reg, false, false},
		{"decision key only", config.ClassifierConfig{TypesafeAPIKey: "k", TypesafeModel: "jev-latest"}, "", nil, true, false},
		{"both", config.ClassifierConfig{TypesafeAPIKey: "k", FallbackEnabled: true, FallbackModel: "anthropic/x"}, "", reg, true, true},
		{"unlisted model falls back to the browser model", config.ClassifierConfig{FallbackEnabled: true, FallbackModel: "anthropic/locked"}, "anthropic/m", reg, false, true},
		{"unlisted model and no browser model", config.ClassifierConfig{FallbackEnabled: true, FallbackModel: "anthropic/locked"}, "", reg, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, j := buildJudge(tc.cfg, tc.browserModel, tc.registry, nil, nil, logger)
			if (c.Primary != nil) != tc.wantPrimary || (c.Fallback != nil) != tc.wantFallback {
				t.Fatalf("primary=%v fallback=%v", c.Primary != nil, c.Fallback != nil)
			}
			if !tc.wantPrimary && !tc.wantFallback {
				if _, err := j.Judge(context.Background(), shadway.JudgeRequest{}); !errors.Is(err, shadway.ErrJudgeNotConfigured) {
					t.Fatalf("unconfigured judge err = %v", err)
				}
			}
		})
	}
}
