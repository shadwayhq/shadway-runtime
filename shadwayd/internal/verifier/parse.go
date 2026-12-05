package verifier

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// maxReasonRunes bounds the verifier's reason on the ledger. The reason is a
// short account of the ruling, not an argument; a model that writes a paragraph
// gets clipped rather than bloating every execution entry that carries it.
const maxReasonRunes = 240

// parseRule extracts the verdict from the first well-formed "rule" tool call in
// the completion. It reports ok=false when the model returned no rule call or an
// unrecognized verdict, which the caller turns into a fail-closed block: a
// verifier that did not rule cleanly has not cleared the action.
//
// Only the first rule call is read. A model that calls the tool twice has already
// contradicted itself; taking the first is deterministic and no worse than any
// other choice, and the loop never offered a reason to call it twice.
func parseRule(comp modeldriver.Completion) (shadway.VerifyVerdict, string, bool) {
	for _, call := range comp.ToolCalls {
		if call.Name != ruleTool.Name {
			continue
		}
		var out struct {
			Verdict string `json:"verdict"`
			Reason  string `json:"reason"`
		}
		if err := json.Unmarshal(call.Input, &out); err != nil {
			return "", "", false
		}
		verdict, ok := verdictOf(out.Verdict)
		if !ok {
			return "", "", false
		}
		return verdict, clipReason(out.Reason), true
	}
	return "", "", false
}

// verdictOf maps the model's verdict string onto the typed verdict, rejecting
// anything outside the enum so a hallucinated ruling ("approve", "") cannot be
// read as a pass.
func verdictOf(s string) (shadway.VerifyVerdict, bool) {
	switch shadway.VerifyVerdict(s) {
	case shadway.VerifyPass:
		return shadway.VerifyPass, true
	case shadway.VerifyBlock:
		return shadway.VerifyBlock, true
	case shadway.VerifyEscalate:
		return shadway.VerifyEscalate, true
	default:
		return "", false
	}
}

// clipReason trims the model's reason to maxReasonRunes on a rune boundary.
func clipReason(s string) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= maxReasonRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxReasonRunes])
}
