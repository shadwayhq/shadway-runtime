package steel

import (
	"encoding/json"
	"testing"
)

func TestProtectedTypeActionEscapesBytesAsText(t *testing.T) {
	raw, err := json.Marshal(protectedTypeAction{text: []byte("p@ss\n\"word\\")})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Action string `json:"action"`
		Text   string `json:"text"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("invalid JSON %q: %v", raw, err)
	}
	if got.Action != ActionTypeText || got.Text != "p@ss\n\"word\\" {
		t.Fatalf("decoded = %+v", got)
	}
}
