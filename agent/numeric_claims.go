package agent

import (
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/shadwayhq/shadway-runtime"
)

// The numeric-claim check is narrow and deliberate: it catches an action that
// states a figure as fact in its outward text without any evidence behind that
// figure — telling a counterparty "you owe $7,401.49" when nothing the case
// holds supports that number. It is NOT general traceability; it validates only
// explicit money amounts, because a wrong figure sent to an outside party is the
// concrete, high-consequence failure the requirements layer exists to stop.
//
// A figure is backed when it appears in a cited basis assertion's statement or a
// cited evidence excerpt. Matching is on the digits alone (commas and the
// currency sign removed on both sides), so "$7,401.49" in the draft is backed by
// "7401.49" in an account-record excerpt.

// currencyPattern matches a money-like figure: an optional currency sign, then
// digits with optional thousands separators and an optional cents fraction.
var currencyPattern = regexp.MustCompile(`\$?\d[\d,]*(?:\.\d{1,2})?`)

// currencyWord matches a currency code or name written next to a figure:
// "USD 300", "300 dollars", "1,200 EUR".
var currencyWord = regexp.MustCompile(`(?i)^(usd|eur|gbp|cad|aud|dollars?|euros?|pounds?)\b`)

// ValidateNumericClaims returns the money figures an action states in its
// string params that no cited basis backs. An empty result means every stated
// figure is supported (or the action states none). It is pure.
func ValidateNumericClaims(a shadway.Action, basis []Assertion, evidence []shadway.EvidenceRef) []string {
	backing := backingCorpus(basis, evidence)

	var unbacked []string
	seen := make(map[string]bool)
	for _, key := range sortedParamKeys(a.Params) {
		text, ok := a.Params[key].(string)
		if !ok {
			continue
		}
		for _, loc := range currencyPattern.FindAllStringIndex(text, -1) {
			match := text[loc[0]:loc[1]]
			if !isMoneyFigure(text, loc[0], loc[1]) {
				continue
			}
			digits := normalizeFigure(match)
			if digits == "" || seen[digits] {
				continue
			}
			seen[digits] = true
			if !strings.Contains(backing, digits) {
				unbacked = append(unbacked, match)
			}
		}
	}
	return unbacked
}

// backingCorpus is the normalized text a stated figure may be backed by: every
// cited assertion's statement and every cited evidence excerpt, digits-only.
func backingCorpus(basis []Assertion, evidence []shadway.EvidenceRef) string {
	var b strings.Builder
	for _, a := range basis {
		b.WriteString(normalizeFigures(a.Statement))
		b.WriteByte(' ')
	}
	for _, e := range evidence {
		b.WriteString(normalizeFigures(e.Excerpt))
		b.WriteByte(' ')
	}
	return b.String()
}

// isMoneyFigure reports whether the figure at text[start:end] reads as a money
// amount: a currency sign or code beside it, or a cents fraction (exactly two
// decimals) standing on its own. Anything else with digits is not a financial
// claim: a bare integer ("2 attachments"), a size or measure ("16.9 MB",
// "4.5 stars"), a version ("v4.1") or an address ("192.168.1.10"). Treating
// every decimal as money refused a browser run whose objective named a post
// titled "Speech to Text in 16.9 MB".
func isMoneyFigure(text string, start, end int) bool {
	token := text[start:end]
	before := strings.TrimRight(text[:start], " ")
	after := strings.TrimLeft(text[end:], " ")
	switch {
	case strings.HasPrefix(token, "$"), strings.HasSuffix(before, "€"), strings.HasSuffix(before, "£"), strings.HasSuffix(before, "¥"):
		return true
	case currencyWord.MatchString(after), len(before) >= 3 && currencyWord.MatchString(before[len(before)-3:]):
		return true
	}
	dot := strings.IndexByte(token, '.')
	if dot < 0 || len(token)-dot-1 != 2 {
		return false
	}
	// Part of something longer than a number: a version, an address, a word.
	if end < len(text) {
		if c := text[end]; c == '.' || c == '%' || unicode.IsLetter(rune(c)) || unicode.IsDigit(rune(c)) {
			return false
		}
	}
	if start > 0 {
		if c := text[start-1]; c == '.' || unicode.IsLetter(rune(c)) {
			return false
		}
	}
	return !unitWord.MatchString(after)
}

// unitWord matches a unit written after a figure, which makes it a measure.
var unitWord = regexp.MustCompile(`(?i)^(kb|mb|gb|tb|ms|s|sec|min|h|hrs?|km|mi|kg|lbs?|%|x|stars?|points?|percent)\b`)

// normalizeFigure reduces one figure to its digits (and decimal point),
// dropping the currency sign and thousands separators so "$7,401.49" and
// "7401.49" compare equal.
func normalizeFigure(token string) string {
	return strings.NewReplacer("$", "", ",", "").Replace(token)
}

// normalizeFigures applies normalizeFigure across a whole text, so a substring
// search for a normalized figure finds it regardless of how the source
// punctuated the number.
func normalizeFigures(text string) string {
	return currencyPattern.ReplaceAllStringFunc(text, normalizeFigure)
}

// sortedParamKeys returns a map's keys in sorted order, so scanning params is
// deterministic under a durable workflow's replay.
func sortedParamKeys(params map[string]any) []string {
	keys := make([]string, 0, len(params))
	for k := range params {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
