package runtimeadapt

import (
	"reflect"
	"testing"
)

func TestSchemaViolations(t *testing.T) {
	t.Parallel()

	// Shapes mirror what service.jsonSchema emits for real tools: a read tool
	// with one required string, and a send tool with a recipient list, a bounded
	// body, and an enum.
	readThread := []byte(`{"type":"object","properties":{"thread_id":{"type":"string"}},"required":["thread_id"],"additionalProperties":false}`)
	send := []byte(`{"type":"object","properties":{` +
		`"to":{"type":"array","items":{"type":"string"},"maxItems":2},` +
		`"body":{"type":"string","maxLength":5},` +
		`"priority":{"type":"string","enum":["low","high"]},` +
		`"amount_minor":{"type":"integer","minimum":0,"maximum":100}` +
		`},"required":["to","body"],"additionalProperties":false}`)

	cases := []struct {
		name   string
		schema []byte
		params map[string]any
		want   []string
	}{
		{
			name:   "read thread conforms",
			schema: readThread,
			params: map[string]any{"thread_id": "t1"},
		},
		{
			name:   "the PHONE case: a send body on a read tool",
			schema: readThread,
			params: map[string]any{"thread_id": "t1", "to": []any{"a@b.com"}, "body": "hi"},
			want:   []string{"body", "to"},
		},
		{
			name:   "missing required field",
			schema: readThread,
			params: map[string]any{},
			want:   []string{"thread_id"},
		},
		{
			name:   "wrong type for a string param",
			schema: readThread,
			params: map[string]any{"thread_id": float64(5)},
			want:   []string{"thread_id"},
		},
		{
			name:   "send conforms",
			schema: send,
			params: map[string]any{"to": []any{"a@b.com"}, "body": "hi"},
		},
		{
			name:   "body over maxLength",
			schema: send,
			params: map[string]any{"to": []any{"a@b.com"}, "body": "way too long"},
			want:   []string{"body"},
		},
		{
			name:   "too many recipients",
			schema: send,
			params: map[string]any{"to": []any{"a@b.com", "c@d.com", "e@f.com"}, "body": "hi"},
			want:   []string{"to"},
		},
		{
			name:   "enum value not allowed",
			schema: send,
			params: map[string]any{"to": []any{"a@b.com"}, "body": "hi", "priority": "urgent"},
			want:   []string{"priority"},
		},
		{
			name:   "integer out of range",
			schema: send,
			params: map[string]any{"to": []any{"a@b.com"}, "body": "hi", "amount_minor": float64(500)},
			want:   []string{"amount_minor"},
		},
		{
			name:   "non-integral value for an integer param",
			schema: send,
			params: map[string]any{"to": []any{"a@b.com"}, "body": "hi", "amount_minor": float64(3.5)},
			want:   []string{"amount_minor"},
		},
		{
			name:   "go []string list is accepted",
			schema: send,
			params: map[string]any{"to": []string{"a@b.com"}, "body": "hi"},
		},
		{
			name:   "empty schema validates nothing",
			schema: nil,
			params: map[string]any{"anything": "goes"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := schemaViolations(tc.schema, tc.params)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("schemaViolations() = %v, want %v", got, tc.want)
			}
		})
	}
}
