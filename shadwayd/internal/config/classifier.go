package config

import "time"

// ClassifierConfig configures the judges that classify browser steps and
// messages. Every field comes from the environment; docs/config/classifier.md
// lists them. With no key set nothing is judged by a model and the
// deterministic rules decide, which is never less safe than before judges
// existed.
type ClassifierConfig struct {
	// TypesafeAPIKey enables the decision-model judge. Secret.
	TypesafeAPIKey string
	// TypesafeBaseURL and TypesafeModel address the decision API.
	TypesafeBaseURL string
	TypesafeModel   string
	// TypesafeTimeout bounds one decision call; a slower answer is worth less
	// than asking a person.
	TypesafeTimeout time.Duration
	// FallbackModel is the qualified "vendor/model" id of the general model asked
	// when the decision model is unsure, unavailable, or the text is not English.
	// It defaults to DefaultJudgeModel; one the registry can't serve uses the
	// browser model. FallbackEnabled false turns the fallback off.
	FallbackModel   string
	FallbackEnabled bool
	// MinConfidence is the confidence below which the decision model's answer is
	// re-asked of the fallback.
	MinConfidence float64
	// MinYesNoConfidence is the same for a yes/no answer's derived confidence
	// (|p-0.5|*2); only a near coin flip is re-asked.
	MinYesNoConfidence float64
	// Decision-table thresholds. They can only tighten the shipped defaults.
	MinConfidenceLowRisk  float64
	MinConfidenceModerate float64
	MinOnTask             float64
	// CacheSize bounds the in-process verdict cache (0 disables it); CacheTTL
	// expires entries so an improved model is picked up.
	CacheSize int
	CacheTTL  time.Duration
}

// DefaultJudgeModel answers the message check: whether a sentence Shadway is
// about to send states a fact, makes a promise or discloses something. The
// small planner model got it wrong on every production test call (an unbacked
// date, an unsure read, a malformed answer), and each miss asked the person;
// the judgment is one short call per outgoing message, so a stronger model
// costs little. Haiku 5.5 is a tenth of Haiku 4.5's price.
const DefaultJudgeModel = "openrouter/anthropic/claude-haiku-5.5"

func loadClassifier() ClassifierConfig {
	return ClassifierConfig{
		TypesafeAPIKey:        envOr("SHADWAYD_TYPESAFE_API_KEY", ""),
		TypesafeBaseURL:       envOr("SHADWAYD_TYPESAFE_BASE_URL", "https://api.typesafe.ai"),
		TypesafeModel:         envOr("SHADWAYD_TYPESAFE_MODEL", "jev-latest"),
		TypesafeTimeout:       envDurationOr("SHADWAYD_TYPESAFE_TIMEOUT", 1500*time.Millisecond),
		FallbackModel:         envOr("SHADWAYD_CLASSIFIER_FALLBACK_MODEL", DefaultJudgeModel),
		FallbackEnabled:       envBoolOr("SHADWAYD_CLASSIFIER_FALLBACK", true),
		MinConfidence:         envFloatOr("SHADWAYD_CLASSIFIER_MIN_CONFIDENCE", 0.6),
		MinYesNoConfidence:    envFloatOr("SHADWAYD_CLASSIFIER_MIN_YES_NO_CONFIDENCE", 0.3),
		MinConfidenceLowRisk:  envFloatOr("SHADWAYD_CLASSIFIER_MIN_CONFIDENCE_LOW_RISK", 0.6),
		MinConfidenceModerate: envFloatOr("SHADWAYD_CLASSIFIER_MIN_CONFIDENCE_MODERATE", 0.75),
		MinOnTask:             envFloatOr("SHADWAYD_CLASSIFIER_MIN_ON_TASK", 0.5),
		CacheSize:             envIntOr("SHADWAYD_CLASSIFIER_CACHE_SIZE", 10000),
		CacheTTL:              envDurationOr("SHADWAYD_CLASSIFIER_CACHE_TTL", 24*time.Hour),
	}
}
