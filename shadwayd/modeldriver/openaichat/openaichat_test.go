package openaichat_test

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver/openaichat"
)

// TestErrorEnvelopeCodeShapes pins that a numeric code (a router) and a string
// code (a first-party API) both read back as the vendor wrote them, and only a
// real HTTP status is reported as one.
func TestErrorEnvelopeCodeShapes(t *testing.T) {
	cases := map[string]struct {
		payload    string
		wantCode   string
		wantStatus int
		wantType   string
	}{
		"numeric code":        {payload: `{"error":{"code":402,"message":"no credits"}}`, wantCode: "402", wantStatus: 402},
		"string code":         {payload: `{"error":{"code":"invalid_api_key","message":"bad key","type":"invalid_request_error"}}`, wantCode: "invalid_api_key", wantType: "invalid_request_error"},
		"numeric-looking str": {payload: `{"error":{"code":"429","message":"slow"}}`, wantCode: "429", wantStatus: 429},
		"null code":           {payload: `{"error":{"code":null,"message":"x"}}`},
		"not an envelope":     {payload: `{"choices":[]}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := openaichat.ParseError([]byte(tc.payload))
			if tc.wantCode == "" && tc.wantType == "" && name == "not an envelope" {
				if e != nil {
					t.Fatalf("want nil envelope, got %+v", e)
				}
				return
			}
			if e == nil {
				t.Fatal("want an envelope")
			}
			if e.CodeString() != tc.wantCode || e.StatusCode() != tc.wantStatus || e.Type != tc.wantType {
				t.Errorf("code %q status %d type %q; want %q %d %q", e.CodeString(), e.StatusCode(), e.Type, tc.wantCode, tc.wantStatus, tc.wantType)
			}
		})
	}
}

func TestEncodeOmitsVendorFieldsUnlessEnabled(t *testing.T) {
	req := modeldriver.Request{
		Model: "m", SessionID: "tsk_1", FallbackModels: []string{"f"},
		Messages: []modeldriver.Message{{Role: modeldriver.RoleUser, Content: "x"}},
	}
	plain, _, err := openaichat.Encode(req, openaichat.EncodeOptions{Vendor: "v"})
	if err != nil {
		t.Fatal(err)
	}
	if plain.SessionID != "" || plain.Models != nil {
		t.Errorf("vendor fields must be omitted unless enabled: %+v", plain)
	}
	rich, _, err := openaichat.Encode(req, openaichat.EncodeOptions{Vendor: "v", SessionID: true, Fallbacks: true})
	if err != nil {
		t.Fatal(err)
	}
	if rich.SessionID != "tsk_1" || len(rich.Models) != 1 {
		t.Errorf("enabled vendor fields must be carried: %+v", rich)
	}
	if plain.MaxTokens != openaichat.DefaultMaxTokens {
		t.Errorf("max_tokens should default, got %d", plain.MaxTokens)
	}
}

func TestDecodeCarriesReasoningUnderEitherFieldName(t *testing.T) {
	cases := map[string]string{
		"dashscope reasoning_content": `{"choices":[{"message":{"content":"ok","reasoning_content":"think A"},"finish_reason":"stop"}]}`,
		"openrouter reasoning":        `{"choices":[{"message":{"content":"ok","reasoning":"think A"},"finish_reason":"stop"}]}`,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			comp, envelope, err := openaichat.Decode("v", []byte(payload), nil)
			if err != nil || envelope != nil {
				t.Fatalf("decode: %v %v", err, envelope)
			}
			if comp.Reasoning != "think A" || comp.Text != "ok" {
				t.Errorf("reasoning %q text %q", comp.Reasoning, comp.Text)
			}
		})
	}
}

func TestClassifyStatusFailsClosed(t *testing.T) {
	if openaichat.ClassifyStatus(418) != modeldriver.ClassUnknown {
		t.Error("an unmapped status must be Unknown, never a guessed transient")
	}
	if openaichat.ClassifyStatus(402) != modeldriver.ClassBilling || openaichat.ClassifyStatus(503) != modeldriver.ClassTransient {
		t.Error("known statuses must map")
	}
}

func TestEncodeRequireToolSetsToolChoice(t *testing.T) {
	req := modeldriver.Request{
		Model:       "m",
		RequireTool: true,
		Messages:    []modeldriver.Message{{Role: modeldriver.RoleUser, Content: "x"}},
		Tools:       []modeldriver.Tool{{Name: "click"}},
	}
	out, _, err := openaichat.Encode(req, openaichat.EncodeOptions{Vendor: "v"})
	if err != nil {
		t.Fatal(err)
	}
	if out.ToolChoice != "required" {
		t.Errorf("tool_choice = %q, want required", out.ToolChoice)
	}
	// Without tools the constraint is meaningless and must be omitted — some
	// vendors reject tool_choice on a toolless request.
	req.Tools = nil
	out, _, err = openaichat.Encode(req, openaichat.EncodeOptions{Vendor: "v"})
	if err != nil {
		t.Fatal(err)
	}
	if out.ToolChoice != "" {
		t.Errorf("toolless tool_choice = %q, want empty", out.ToolChoice)
	}
}
