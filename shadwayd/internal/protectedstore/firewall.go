package protectedstore

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// FirewallDriver wraps a vendor model driver with the leak boundary. Every
// planning call passes the outbound request through Guard.CheckModelRequest
// before it leaves the process and the completion through
// Guard.CheckModelCompletion before any of it becomes durable or a proposed
// action. Wrapping at the driver means all five Plan call sites (planner,
// synthesis, research, verifier, browser reasoner) are covered by decorating the
// three registered vendors once, at the composition root.
//
// A blocked request or completion fails the planning call, so the step errors and
// nothing is sent or persisted. That is the point for a completion: a value a
// compromised page induced the model to echo must not round-trip into a ledger
// entry, a saved state, or a tool call.
type FirewallDriver struct {
	inner modeldriver.Driver
	guard protecteddata.Guard
}

var (
	_ modeldriver.Driver          = (*FirewallDriver)(nil)
	_ modeldriver.FeatureReporter = (*FirewallDriver)(nil)
)

// NewFirewallDriver wraps inner so its requests and completions are scanned by
// guard. A nil guard is a wiring bug; pass protecteddata.NopGuard() to disable
// scanning explicitly.
func NewFirewallDriver(inner modeldriver.Driver, guard protecteddata.Guard) *FirewallDriver {
	return &FirewallDriver{inner: inner, guard: guard}
}

// Plan scans the request, delegates, then scans the completion.
func (f *FirewallDriver) Plan(ctx context.Context, req modeldriver.Request) (modeldriver.Completion, error) {
	if err := checkImageParts(req); err != nil {
		return modeldriver.Completion{}, err
	}
	if err := f.guard.CheckModelRequest(ctx, requestTexts(req)); err != nil {
		return modeldriver.Completion{}, err
	}
	comp, err := f.inner.Plan(ctx, req)
	if err != nil {
		return comp, err
	}
	if err := f.guard.CheckModelCompletion(ctx, completionTexts(comp)); err != nil {
		return modeldriver.Completion{}, err
	}
	return comp, nil
}

// SupportsFeature forwards feature reporting so the vision/tools gate the browser
// reasoner depends on still resolves through the wrapper. A driver that does not
// report features declares none, which the wrapper preserves.
func (f *FirewallDriver) SupportsFeature(model string, feat modeldriver.Feature) bool {
	if r, ok := f.inner.(modeldriver.FeatureReporter); ok {
		return r.SupportsFeature(model, feat)
	}
	return false
}

// checkImageParts enforces the sanitized-image invariant. A request whose
// originating browser run is sensitive (a protected value was materialized
// into the page) may carry image parts only as SanitizedImage proofs: a raw
// screenshot cannot show its protected regions were masked, so it is refused
// before it leaves the process. A part that carries both raw bytes and a
// sanitized proof is refused in every request — the ambiguity would let raw
// bytes ride under a proof they did not pass through.
func checkImageParts(req modeldriver.Request) error {
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			if p.Type != modeldriver.PartImage {
				continue
			}
			if p.Sanitized != nil && len(p.Data) > 0 {
				return errors.New("protectedstore: image part carries both raw bytes and a sanitized proof")
			}
			if req.SensitiveVision && p.Sanitized == nil {
				return errors.New("protectedstore: firewall blocked a raw image from a sensitive browser run's model request")
			}
		}
	}
	return nil
}

// requestTexts collects the scannable text of a request: the system prompt, each
// message's content, each text content part, and tool definitions. Image parts carry raw screenshot
// bytes, not protected plaintext, and their masking is enforced separately (the
// firewall admits only a SanitizedImage once a browser run is sensitive, P9), so
// they are not scanned here.
func requestTexts(req modeldriver.Request) []string {
	texts := make([]string, 0, 1+len(req.Messages))
	if req.System != "" {
		texts = append(texts, req.System)
	}
	for _, m := range req.Messages {
		if m.Content != "" {
			texts = append(texts, m.Content)
		}
		for _, p := range m.Parts {
			if p.Type == modeldriver.PartText && p.Text != "" {
				texts = append(texts, p.Text)
			}
		}
	}
	for _, tool := range req.Tools {
		texts = append(texts, tool.Name, tool.Description)
		if len(tool.InputSchema) == 0 {
			continue
		}
		texts = append(texts, string(tool.InputSchema))
		// The provider interprets JSON escapes. Scan decoded strings and keys too,
		// so a schema example cannot hide protected plaintext behind Unicode escapes.
		var schema any
		if json.Unmarshal(tool.InputSchema, &schema) == nil {
			texts = appendSchemaTexts(texts, schema)
		}
	}

	return texts
}

// completionTexts collects the scannable text of a completion: the message text,
// the reasoning, and each tool call's raw arguments. A protected value echoed into
// any of these must not survive into a durable surface or drive an effect.
func completionTexts(comp modeldriver.Completion) []string {
	texts := make([]string, 0, 2+len(comp.ToolCalls))
	if comp.Text != "" {
		texts = append(texts, comp.Text)
	}
	if comp.Reasoning != "" {
		texts = append(texts, comp.Reasoning)
	}
	for _, tc := range comp.ToolCalls {
		if len(tc.Input) > 0 {
			texts = append(texts, string(tc.Input))
		}
	}
	return texts
}

func appendSchemaTexts(texts []string, value any) []string {
	switch v := value.(type) {
	case string:
		return append(texts, v)
	case []any:
		for _, item := range v {
			texts = appendSchemaTexts(texts, item)
		}
	case map[string]any:
		for key, item := range v {
			texts = append(texts, key)
			texts = appendSchemaTexts(texts, item)
		}
	}
	return texts
}
