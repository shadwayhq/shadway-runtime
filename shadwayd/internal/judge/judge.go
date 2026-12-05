// Package judge composes the service's classification judges: the decision-model
// client, a general-model fallback asked through the model registry, the
// admission and circuit-breaker wrappers every vendor call goes through, and a
// verdict cache. What it returns is always advisory — a caller feeds it into the
// classify decision table, which can only move toward asking a person.
//
// Failure is safe by construction. No judge configured returns
// [shadway.ErrJudgeNotConfigured], and callers fall back to the deterministic
// rules that ran before any judge existed. A configured judge that errs, times
// out, is shed by admission, or has its breaker open returns an error or a
// low-confidence answer, and the decision table asks.
package judge

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"unicode"

	"github.com/shadwayhq/shadway-runtime"
)

// Failure codes recorded on a judgment no model answered.
const (
	FailureNotConfigured = "not_configured"
	FailureUnavailable   = "unavailable"
)

// Composite asks the primary decision model first and the fallback when the
// primary cannot help: it is not configured, the state is not English (the
// primary is English-first), it errs or is shed, or any of its answers is below
// its threshold. A fallback answer is marked [shadway.JudgmentFallback]. When
// the fallback also fails, a low-confidence primary answer is still returned
// (the table asks on low confidence); otherwise the error is.
type Composite struct {
	Primary  shadway.Judge
	Fallback shadway.Judge
	// MinConfidence is the threshold for choice and score answers.
	MinConfidence float64
	// MinYesNoConfidence is the threshold for a yes/no answer's derived
	// confidence (|p-0.5|*2). It is lower than MinConfidence on purpose: a
	// yes/no probability of 0.75 is a usable signal the table thresholds on
	// directly, and only a near coin flip is worth a slower second opinion.
	MinYesNoConfidence float64
	Logger             *slog.Logger
}

var _ shadway.Judge = (*Composite)(nil)

// Configured reports whether any model backs the composite.
func (c *Composite) Configured() bool {
	return c != nil && (c.Primary != nil || c.Fallback != nil)
}

// Judge implements [shadway.Judge].
func (c *Composite) Judge(ctx context.Context, req shadway.JudgeRequest) (shadway.Judgment, error) {
	if !c.Configured() {
		return shadway.Judgment{}, shadway.ErrJudgeNotConfigured
	}
	var (
		unsure  *shadway.Judgment
		lastErr error
	)
	if c.Primary != nil && English(req.State) {
		j, err := c.Primary.Judge(ctx, req)
		switch {
		case err != nil:
			lastErr = err
			c.log(ctx, "judge: primary failed; trying fallback", err)
		case Confident(j, c.MinConfidence, c.MinYesNoConfidence):
			return j, nil
		default:
			unsure = &j
		}
	}
	if c.Fallback != nil {
		j, err := c.Fallback.Judge(ctx, req)
		if err == nil {
			j.Source = shadway.JudgmentFallback
			return j, nil
		}
		lastErr = err
		c.log(ctx, "judge: fallback failed", err)
	}
	if unsure != nil {
		return *unsure, nil
	}
	if lastErr == nil {
		// The primary was skipped (non-English state) and no fallback exists.
		lastErr = errors.New("judge: no configured judge accepts this state")
	}
	return shadway.Judgment{}, lastErr
}

func (c *Composite) log(ctx context.Context, msg string, err error) {
	if c.Logger != nil {
		c.Logger.WarnContext(ctx, msg, "error", err)
	}
}

// Confident reports whether every choice and score answer in j meets
// minConfidence and every yes/no answer's derived confidence meets minYesNo.
func Confident(j shadway.Judgment, minConfidence, minYesNo float64) bool {
	for _, a := range j.Normalize().Answers {
		limit := minConfidence
		if a.Kind == shadway.QuestionYesNo {
			limit = minYesNo
		}
		if a.Confidence < limit {
			return false
		}
	}
	return true
}

// Ask runs one judgment and always returns a recordable value: a failure is a
// judgment with a Failure code, never an error, so the caller records exactly
// what the table decided from. A nil judge is not configured.
func Ask(ctx context.Context, j shadway.Judge, req shadway.JudgeRequest) shadway.Judgment {
	if j == nil {
		return shadway.Judgment{Source: shadway.JudgmentRules, Failure: FailureNotConfigured}
	}
	out, err := j.Judge(ctx, req)
	if errors.Is(err, shadway.ErrJudgeNotConfigured) {
		return shadway.Judgment{Source: shadway.JudgmentRules, Failure: FailureNotConfigured}
	}
	if err != nil {
		return shadway.Judgment{Source: shadway.JudgmentModel, Failure: FailureUnavailable}
	}
	return out
}

// English reports whether the text in a state is predominantly Latin-script
// ASCII letters. It is a cheap, deterministic gate for the English-first primary
// model: a state in another script goes to the fallback. It cannot tell Spanish
// from English; a Latin-script non-English label is left to the primary's own
// confidence and the eval set.
func English(state json.RawMessage) bool {
	var v any
	if err := json.Unmarshal(state, &v); err != nil {
		return false
	}
	var ascii, other int
	walkStrings(v, func(s string) {
		for _, r := range s {
			switch {
			case r < unicode.MaxASCII && unicode.IsLetter(r):
				ascii++
			case unicode.IsLetter(r):
				other++
			}
		}
	})
	if ascii+other == 0 {
		return true
	}
	return float64(other)/float64(ascii+other) < 0.2
}

func walkStrings(v any, visit func(string)) {
	switch v := v.(type) {
	case string:
		visit(v)
	case []any:
		for _, item := range v {
			walkStrings(item, visit)
		}
	case map[string]any:
		for _, item := range v {
			walkStrings(item, visit)
		}
	}
}
