package modeldriver_test

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// fakeDriver records the request it last saw so tests can assert the registry
// passes the bare vendor model id through, not the qualified one.
type fakeDriver struct {
	lastModel string
}

func (f *fakeDriver) Plan(_ context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
	f.lastModel = req.Model
	return modeldriver.Completion{StopReason: modeldriver.StopEndTurn}, nil
}

func TestResolveStripsVendorPrefix(t *testing.T) {
	r := modeldriver.NewRegistry()
	fake := &fakeDriver{}
	r.Register("anthropic", fake)

	d, id, err := r.Resolve("anthropic/claude-sonnet-4-5")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if id != "claude-sonnet-4-5" {
		t.Errorf("vendor model id = %q, want claude-sonnet-4-5", id)
	}
	if _, err := d.Plan(context.Background(), modeldriver.Request{Model: id}); err != nil {
		t.Fatal(err)
	}
	if fake.lastModel != "claude-sonnet-4-5" {
		t.Errorf("driver saw model %q, want the bare id", fake.lastModel)
	}
}

// TestResolveKeepsNestedSlug pins that only the FIRST separator selects the
// vendor: a router's own "vendor/model" slug survives intact as the bare id.
func TestResolveKeepsNestedSlug(t *testing.T) {
	r := modeldriver.NewRegistry()
	fake := &fakeDriver{}
	r.Register("openrouter", fake)

	cases := map[string]string{
		"openrouter/anthropic/claude-sonnet-4.6": "anthropic/claude-sonnet-4.6",
		"openrouter/qwen/qwen3-235b-a22b-2507":   "qwen/qwen3-235b-a22b-2507",
		"openrouter/openrouter/auto":             "openrouter/auto",
	}
	for qualified, want := range cases {
		_, id, err := r.Resolve(qualified)
		if err != nil {
			t.Fatalf("Resolve(%q): %v", qualified, err)
		}
		if id != want {
			t.Errorf("Resolve(%q) id = %q, want %q", qualified, id, want)
		}
	}
}

func TestResolveUnsupported(t *testing.T) {
	r := modeldriver.NewRegistry()
	r.Register("anthropic", &fakeDriver{})

	for _, model := range []string{
		"openai/gpt-4",      // vendor not registered
		"claude-sonnet-4-5", // no vendor prefix
		"anthropic/",        // empty model id
		"/claude",           // empty vendor
		"",                  // empty
	} {
		if _, _, err := r.Resolve(model); !errors.Is(err, modeldriver.ErrUnsupportedModel) {
			t.Errorf("Resolve(%q) error = %v, want ErrUnsupportedModel", model, err)
		}
		if r.Supports(model) {
			t.Errorf("Supports(%q) = true, want false", model)
		}
	}
}

func TestSupports(t *testing.T) {
	r := modeldriver.NewRegistry()
	r.Register("anthropic", &fakeDriver{})
	if !r.Supports("anthropic/claude-sonnet-4-5") {
		t.Error("Supports should accept a registered vendor")
	}
}

// featureDriver is a fakeDriver that also declares feature support per model id.
type featureDriver struct {
	fakeDriver
	features map[modeldriver.Feature]bool
}

func (f *featureDriver) SupportsFeature(_ string, feat modeldriver.Feature) bool {
	return f.features[feat]
}

func TestSupportsFeatures(t *testing.T) {
	r := modeldriver.NewRegistry()
	r.Register("plain", &fakeDriver{})
	r.Register("visual", &featureDriver{features: map[modeldriver.Feature]bool{
		modeldriver.FeatureVision: true,
		modeldriver.FeatureTools:  true,
	}})
	r.Register("textual", &featureDriver{features: map[modeldriver.Feature]bool{
		modeldriver.FeatureTools: true,
	}})

	cases := map[string]struct {
		model string
		feats []modeldriver.Feature
		want  bool
	}{
		"no features is plain Supports":   {"plain/m", nil, true},
		"non-reporter declares nothing":   {"plain/m", []modeldriver.Feature{modeldriver.FeatureTools}, false},
		"reporter with all features":      {"visual/m", []modeldriver.Feature{modeldriver.FeatureVision, modeldriver.FeatureTools}, true},
		"reporter missing one feature":    {"textual/m", []modeldriver.Feature{modeldriver.FeatureVision, modeldriver.FeatureTools}, false},
		"unresolvable model is refused":   {"openai/m", nil, false},
		"unqualified model id is refused": {"visual", []modeldriver.Feature{modeldriver.FeatureVision}, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := r.SupportsFeatures(tc.model, tc.feats...); got != tc.want {
				t.Errorf("SupportsFeatures(%q, %v) = %v, want %v", tc.model, tc.feats, got, tc.want)
			}
		})
	}
}

func TestRegisterPanics(t *testing.T) {
	cases := map[string]func(){
		"empty vendor": func() { modeldriver.NewRegistry().Register("", &fakeDriver{}) },
		"nil driver":   func() { modeldriver.NewRegistry().Register("anthropic", nil) },
		"duplicate": func() {
			r := modeldriver.NewRegistry()
			r.Register("anthropic", &fakeDriver{})
			r.Register("anthropic", &fakeDriver{})
		},
	}
	for name, fn := range cases {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Errorf("%s should panic", name)
				}
			}()
			fn()
		})
	}
}
