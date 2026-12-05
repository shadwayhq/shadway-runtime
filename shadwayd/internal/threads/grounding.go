package threads

import (
	"regexp"
	"strings"
)

// Values a narration could state that only its input can back: times of day,
// emails, and numbers of two or more digits (amounts, phone numbers, years,
// dates written as numbers). Single digits are left alone; "1 of 3" and
// "2 PM" without its input would still be caught as a time.
var (
	timeOfDay = regexp.MustCompile(`(?i)\b\d{1,2}(?::\d{2})?\s*(?:a\.?m\.?|p\.?m\.?)`)
	emailAddr = regexp.MustCompile(`(?i)[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}`)
	bigNumber = regexp.MustCompile(`\d[\d,.\-()]*\d`)
	nonDigit  = regexp.MustCompile(`\D`)
	spacing   = regexp.MustCompile(`[\s.]`)
)

// ungrounded returns the values text states that input does not contain. It
// compares normalized forms, so "5 PM" backs "5:00 p.m." and "+13125550147"
// backs "(312) 555-0147", but "10:00 AM" is never backed by "5 PM".
func ungrounded(text, input string) []string {
	var missing []string
	in := strings.ToLower(input)
	inTimes := normalizedSet(timeOfDay.FindAllString(in, -1), normalizeTime)
	for _, t := range timeOfDay.FindAllString(text, -1) {
		if !inTimes[normalizeTime(t)] {
			missing = append(missing, strings.TrimRight(t, "."))
		}
	}
	for _, e := range emailAddr.FindAllString(text, -1) {
		if !strings.Contains(in, strings.ToLower(e)) {
			missing = append(missing, e)
		}
	}
	inDigits := nonDigit.ReplaceAllString(in, " ")
	inRuns := nonDigit.ReplaceAllString(strings.Join(bigNumber.FindAllString(in, -1), " "), "")
	withoutTimes := timeOfDay.ReplaceAllString(text, " ")
	for _, n := range bigNumber.FindAllString(withoutTimes, -1) {
		d := nonDigit.ReplaceAllString(n, "")
		if len(d) < 2 {
			continue
		}
		if !strings.Contains(inDigits, d) && !strings.Contains(inRuns, d) {
			missing = append(missing, strings.TrimSpace(n))
		}
	}
	return missing
}

// normalizeTime reduces a time of day to hour, minutes when not :00, and
// am or pm: "5:00 p.m." and "5 PM" are both "5pm".
func normalizeTime(t string) string {
	t = spacing.ReplaceAllString(strings.ToLower(t), "")
	t = strings.Replace(t, ":00", "", 1)
	return strings.TrimLeft(t, "0")
}

func normalizedSet(values []string, norm func(string) string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, v := range values {
		out[norm(v)] = true
	}
	return out
}
