package modeldriver

import "errors"

// Validate checks native accounting without assigning prices or inventing absent
// cache categories. InputTokens remains provider-native and is deliberately not
// treated as the same total across API dialects.
func (u Usage) Validate() error {
	if u.InputTokens < 0 || u.OutputTokens < 0 {
		return errors.New("negative model token quantity")
	}
	quantities := []*int64{
		u.UncachedInputTokens, u.CachedTokens, u.CacheWriteTokens,
		u.CacheWrite5mTokens, u.CacheWrite1hTokens, u.ReasoningTokens,
	}
	for _, quantity := range quantities {
		if quantity != nil && *quantity < 0 {
			return errors.New("negative model token category")
		}
	}
	if u.ReasoningTokens != nil && *u.ReasoningTokens > u.OutputTokens {
		return errors.New("reasoning tokens exceed output tokens")
	}
	if u.CacheWriteTokens == nil {
		return nil
	}
	remaining := *u.CacheWriteTokens
	for _, quantity := range []*int64{u.CacheWrite5mTokens, u.CacheWrite1hTokens} {
		if quantity == nil {
			continue
		}
		if *quantity > remaining {
			return errors.New("cache lifetime quantities exceed cache writes")
		}
		remaining -= *quantity
	}
	if u.CacheWrite5mTokens != nil && u.CacheWrite1hTokens != nil && remaining != 0 {
		return errors.New("cache lifetime quantities do not sum to cache writes")
	}
	return nil
}
