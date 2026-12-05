package openrouter

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver/openaichat"
)

type streamTool struct {
	Index    int            `json:"index"`
	ID       string         `json:"id"`
	Type     string         `json:"type"`
	Function streamFunction `json:"function"`
}

type streamFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type streamMessage struct {
	Content string       `json:"content"`
	Tools   []streamTool `json:"tool_calls"`
}

type streamChoice struct {
	Index   int           `json:"index"`
	Finish  string        `json:"finish_reason"`
	Delta   streamMessage `json:"delta"`
	Message streamMessage `json:"message"`
}

type streamEnvelope struct {
	ID       string          `json:"id"`
	Model    string          `json:"model"`
	Provider string          `json:"provider"`
	Usage    json.RawMessage `json:"usage"`
	Error    json.RawMessage `json:"error,omitempty"`
	Choices  []streamChoice  `json:"choices"`
}

type streamAccumulator struct {
	content   string
	finish    string
	model     string
	provider  string
	requestID string
	usage     json.RawMessage
	calls     []streamTool
}

func (s *streamAccumulator) append(chunk streamEnvelope, emit func(int, string) error, textObservers ...func(string) error) error {
	if len(chunk.Error) > 0 && string(chunk.Error) != "null" {
		return errors.New("openrouter: provider stream error")
	}
	if chunk.ID != "" {
		s.requestID = chunk.ID
	}
	if chunk.Model != "" {
		s.model = chunk.Model
	}
	if chunk.Provider != "" {
		s.provider = chunk.Provider
	}
	if len(chunk.Usage) > 0 && string(chunk.Usage) != "null" {
		s.usage = chunk.Usage
	}
	for _, choice := range chunk.Choices {
		if choice.Index != 0 {
			return errors.New("openrouter: unexpected stream choice")
		}
		s.content += choice.Delta.Content
		if choice.Delta.Content != "" && len(textObservers) > 0 && textObservers[0] != nil {
			if err := textObservers[0](choice.Delta.Content); err != nil {
				return fmt.Errorf("openrouter: deliver text: %w", err)
			}
		}
		if choice.Finish != "" {
			s.finish = choice.Finish
		}
		for _, delta := range choice.Delta.Tools {
			if err := s.appendTool(delta, emit); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *streamAccumulator) appendTool(delta streamTool, emit func(int, string) error) error {
	if delta.Index < 0 || delta.Index > 127 {
		return errors.New("openrouter: invalid tool index")
	}
	for len(s.calls) <= delta.Index {
		s.calls = append(s.calls, streamTool{})
	}
	call := &s.calls[delta.Index]
	call.ID += delta.ID
	call.Function.Name += delta.Function.Name
	call.Type = "function"
	call.Function.Arguments += delta.Function.Arguments
	if emit == nil {
		return nil
	}
	if err := emit(delta.Index, call.Function.Arguments); err != nil {
		return fmt.Errorf("openrouter: deliver stream: %w", err)
	}
	return nil
}

func (s *streamAccumulator) completion(aliases map[string]string) (modeldriver.Completion, error) {
	if s.finish == "" {
		return modeldriver.Completion{}, errors.New("openrouter: stream has no finish reason")
	}
	payload, err := json.Marshal(streamEnvelope{
		ID: s.requestID, Model: s.model, Provider: s.provider, Usage: s.usage,
		Choices: []streamChoice{{Finish: s.finish, Message: streamMessage{Content: s.content, Tools: s.calls}}},
	})
	if err != nil {
		return modeldriver.Completion{}, fmt.Errorf("openrouter: assemble stream: %w", err)
	}
	completion, envelope, err := openaichat.Decode(vendor, payload, aliases)
	if envelope != nil {
		return modeldriver.Completion{}, errors.New("openrouter: invalid stream completion")
	}
	return completion, err
}

// decodeStream reassembles the ordinary completion and reuses its decoder.
// Only tool arguments reach the observer, never hidden reasoning tokens.
func decodeStream(reader io.Reader, aliases map[string]string, emit func(int, string) error, textObservers ...func(string) error) (modeldriver.Completion, error) {
	scanner := bufio.NewScanner(io.LimitReader(reader, responseLimit+1))
	scanner.Buffer(make([]byte, 4096), 256<<10)
	var accumulated streamAccumulator
	var size int
	for scanner.Scan() {
		line := scanner.Text()
		size += len(line) + 1
		if size > responseLimit {
			return modeldriver.Completion{}, errors.New("openrouter: stream exceeds size limit")
		}
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			return accumulated.completion(aliases)
		}
		if data == "" {
			continue
		}
		var chunk streamEnvelope
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return modeldriver.Completion{}, fmt.Errorf("openrouter: decode stream: %w", err)
		}
		if err := accumulated.append(chunk, emit, textObservers...); err != nil {
			return modeldriver.Completion{}, err
		}
	}
	if err := scanner.Err(); err != nil {
		return modeldriver.Completion{}, fmt.Errorf("openrouter: read stream: %w", err)
	}
	return modeldriver.Completion{}, errors.New("openrouter: stream ended before completion")
}
