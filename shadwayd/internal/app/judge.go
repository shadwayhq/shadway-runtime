package app

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/classify"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/config"
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/judge"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/models/typesafe"
)

// classifierVendor is the breaker and admission key the decision-model judge is
// presented under, so it trips and is metered apart from chat models.
const classifierVendor = "typesafe"

// classifier is what the composition root hands every classifying caller: the
// judge (possibly not configured) and the decision-table policy.
type classifier struct {
	judge  shadway.Judge
	policy classify.Policy
}

func newClassifier(cfg config.Config, registry *modeldriver.Registry, admit modeldriver.AdmitFunc, observe modeldriver.ObserveFunc, logger *slog.Logger) classifier {
	_, j := buildJudge(cfg.Classifier, cfg.BrowserModel, registry, admit, observe, logger)
	return classifier{judge: j, policy: classifierPolicy(cfg.Classifier)}
}

// buildJudge assembles the classification judge: the decision model when its
// key is set, the general-model fallback when a registered model can serve it,
// each behind admission and the breaker, the whole behind a verdict cache. With
// neither configured it returns a composite that reports not configured, and
// callers use the deterministic rules. It never fails startup: a missing key is
// a disabled feature, not an error.
func buildJudge(cfg config.ClassifierConfig, browserModel string, registry *modeldriver.Registry, admit modeldriver.AdmitFunc, observe modeldriver.ObserveFunc, logger *slog.Logger) (*judge.Composite, shadway.Judge) {
	c := &judge.Composite{MinConfidence: cfg.MinConfidence, MinYesNoConfidence: cfg.MinYesNoConfidence, Logger: logger}
	cacheKey, fallbackModel := "rules", ""
	if cfg.TypesafeAPIKey != "" {
		primary, err := typesafe.New(cfg.TypesafeAPIKey,
			typesafe.WithBaseURL(cfg.TypesafeBaseURL), typesafe.WithModel(cfg.TypesafeModel),
			typesafe.WithHTTPClient(&http.Client{Timeout: cfg.TypesafeTimeout}))
		if err == nil {
			c.Primary = judge.Admitted(primary, classifierVendor+"/"+primary.Model(), admit, observe)
			cacheKey = primary.Model()
		}
	}
	if cfg.FallbackEnabled {
		// The judge answers through a tool call, so its model must be allowed
		// tools, not merely resolve: an unlisted model would fail every call,
		// and every failure asks a person. A deployment that hasn't allowed
		// the default still gets a judge on the browser model.
		usable := func(m string) bool {
			return m != "" && registry != nil && registry.SupportsFeatures(m, modeldriver.FeatureTools)
		}
		model := cfg.FallbackModel
		if !usable(model) {
			if model != "" {
				logger.Warn("classifier: fallback model not allowed tools; using the browser model", "model", model, "browser_model", browserModel)
			}
			model = browserModel
		}
		if usable(model) {
			// The registry is already admission- and breaker-wrapped.
			c.Fallback = &judge.ModelJudge{Registry: registry, Model: model}
			fallbackModel = model
			cacheKey += "+" + model
		}
	}
	switch {
	case c.Primary != nil:
		logger.Info("classifier: decision model configured", "model", cfg.TypesafeModel, "fallback", c.Fallback != nil)
	case c.Fallback != nil:
		logger.Info("classifier: decision model not_configured (SHADWAYD_TYPESAFE_API_KEY unset); using the general-model fallback", "model", fallbackModel)
	default:
		logger.Info("classifier: not_configured; browser steps are classified by deterministic rules")
	}
	if !c.Configured() {
		return c, c
	}
	return c, judge.NewCached(c, cacheKey, cfg.CacheSize, cfg.CacheTTL, time.Now)
}

// classifierPolicy is the decision-table policy from configuration. The table
// itself refuses to loosen below its shipped defaults.
func classifierPolicy(cfg config.ClassifierConfig) classify.Policy {
	return classify.Policy{
		MinConfidenceLowRisk:  cfg.MinConfidenceLowRisk,
		MinConfidenceModerate: cfg.MinConfidenceModerate,
		MinOnTask:             cfg.MinOnTask,
	}
}
