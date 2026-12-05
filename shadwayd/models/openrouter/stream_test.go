package openrouter

import (
	"errors"
	"strings"
	"testing"
)

const testStream = `data: {"id":"one","choices":[{"delta":{"tool_calls":[{"index":0,"id":"call","function":{"name":"sw_0","arguments":"{\"text\":\"Hi"}}]}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":" there\"}"}}]},"finish_reason":"tool_calls"}]}

data: [DONE]

`

func TestDecodeStream(t *testing.T) {
	var parts []string
	completion, err := decodeStream(strings.NewReader(testStream), map[string]string{"sw_0": "proposal"}, func(index int, arguments string) error { parts = append(parts, arguments); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 2 || parts[0] != `{"text":"Hi` {
		t.Fatalf("unexpected previews: %v", parts)
	}
	if len(completion.ToolCalls) != 1 || completion.ToolCalls[0].Name != "proposal" || string(completion.ToolCalls[0].Input) != `{"text":"Hi there"}` {
		t.Fatalf("unexpected completion: %+v", completion)
	}
}

func TestDecodeStreamRejectsTruncation(t *testing.T) {
	_, err := decodeStream(strings.NewReader(strings.ReplaceAll(testStream, "data: [DONE]", "")), nil, func(int, string) error { return nil })
	if err == nil {
		t.Fatal("accepted truncated stream")
	}
}

func TestDecodeStreamObserverFailure(t *testing.T) {
	want := errors.New("connection closed")
	_, err := decodeStream(strings.NewReader(testStream), nil, func(int, string) error { return want })
	if !errors.Is(err, want) {
		t.Fatalf("error=%v", err)
	}
}

func TestDecodeStreamPlainTextAndToolsStaySeparate(t *testing.T) {
	input := `data: {"choices":[{"delta":{"reasoning":"private","content":"Hel"}}]}

data: {"choices":[{"delta":{"content":"lo"},"finish_reason":"stop"}]}

data: [DONE]

`
	var text string
	completion, err := decodeStream(strings.NewReader(input), nil, nil, func(delta string) error { text += delta; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if text != "Hello" || completion.Text != "Hello" {
		t.Fatalf("text=%q completion=%q", text, completion.Text)
	}
	var leaked string
	_, err = decodeStream(strings.NewReader(testStream), map[string]string{"sw_0": "proposal"}, nil, func(delta string) error { leaked += delta; return nil })
	if err != nil || leaked != "" {
		t.Fatalf("tool arguments leaked: %q error=%v", leaked, err)
	}
}
func TestDecodeStreamTextObserverFailure(t *testing.T) {
	want := errors.New("stop")
	_, err := decodeStream(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"Hi\"}}]}\n\n"), nil, nil, func(string) error { return want })
	if !errors.Is(err, want) {
		t.Fatalf("error=%v", err)
	}
}
