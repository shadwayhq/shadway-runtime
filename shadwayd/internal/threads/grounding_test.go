package threads

import (
	"reflect"
	"testing"
)

func TestUngrounded(t *testing.T) {
	input := `{"objective":"Call Alex at +1 312-555-0147. Ask what time works for a follow-up tomorrow.",` +
		`"changes":["A phone call ended. The call record's summary of what was said: Alex prefers 5 PM. Fee is $1,250."]}`
	cases := []struct {
		name string
		text string
		want []string
	}{
		{name: "made-up time", text: "He said he's free tomorrow at 10:00 AM.", want: []string{"10:00 AM"}},
		{name: "time in another form", text: "He prefers 5:00 p.m. tomorrow.", want: nil},
		{name: "number as people write it", text: "I called (312) 555-0147.", want: nil},
		{name: "amount with a comma", text: "The fee is $1,250.", want: nil},
		{name: "made-up amount", text: "The fee is $900.", want: []string{"900"}},
		{name: "made-up email", text: "I emailed sam@example.com.", want: []string{"sam@example.com"}},
		{name: "small counts are fine", text: "I finished 2 of 3 steps.", want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ungrounded(tc.text, input); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ungrounded(%q) = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

// TestPlacedCallIsNotAnOutcome proves narration reads a placed call as still
// in progress and gets the call's real summary only when it ends.
func TestPlacedCallIsNotAnOutcome(t *testing.T) {
	var placed, analyzed runtimeEvent
	placed.Type = "capability.execution_completed"
	placed.Data.Execution = &struct {
		Capability string `json:"capability"`
		Error      *struct {
			Message string `json:"message"`
		} `json:"error"`
	}{Capability: "phone.call"}
	analyzed.Type = "external_event.received"
	analyzed.Data.ExternalEvent = &struct {
		Type    string         `json:"type"`
		Payload map[string]any `json:"payload"`
	}{Type: "phone.call_analyzed", Payload: map[string]any{"summary": "Alex prefers 5 PM."}}

	changes, _ := meaningfulChanges([]runtimeEvent{placed, analyzed})
	want := []string{
		"Started a phone call. It is still in progress: there is no outcome yet.",
		"A phone call ended. The call record's summary of what was said: Alex prefers 5 PM.",
	}
	if !reflect.DeepEqual(changes, want) {
		t.Fatalf("changes = %q, want %q", changes, want)
	}
}
