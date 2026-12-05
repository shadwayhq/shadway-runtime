package protectedstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"testing"

	"github.com/shadwayhq/shadway-runtime/protecteddata"

	"github.com/shadwayhq/shadway-runtime/shadwayd/modeldriver"
)

// fakeDriver is a stand-in vendor driver. It records whether Plan was called and
// returns a canned completion, and it reports a fixed feature so the wrapper's
// forwarding can be checked.
type fakeDriver struct {
	called     bool
	completion modeldriver.Completion
}

func (d *fakeDriver) Plan(context.Context, modeldriver.Request) (modeldriver.Completion, error) {
	d.called = true
	return d.completion, nil
}

func (d *fakeDriver) SupportsFeature(string, modeldriver.Feature) bool { return true }

func req(system, content string) modeldriver.Request {
	return modeldriver.Request{System: system, Messages: []modeldriver.Message{{Content: content}}}
}

func TestFirewall_CleanRequestAndCompletionPass(t *testing.T) {
	inner := &fakeDriver{completion: modeldriver.Completion{Text: "filled the alias user_ssn"}}
	f := NewFirewallDriver(inner, NewGuard(nil))

	comp, err := f.Plan(context.Background(), req("you are a helpful agent", "fill the ssn field with user_ssn"))
	if err != nil {
		t.Fatalf("clean plan errored: %v", err)
	}
	if !inner.called {
		t.Fatal("inner driver was not called for a clean request")
	}
	if comp.Text == "" {
		t.Fatal("completion did not pass through")
	}
}

func TestFirewall_BlocksLeakInRequestBeforeSending(t *testing.T) {
	inner := &fakeDriver{}
	f := NewFirewallDriver(inner, NewGuard(nil))

	// A canary in the outbound prompt must be caught before the vendor is called.
	_, err := f.Plan(context.Background(), req("system", "the ssn is SHADWAY_CANARY_leak99"))
	if err == nil {
		t.Fatal("a leak in the request was not blocked")
	}
	if inner.called {
		t.Fatal("inner driver was called despite a blocked request")
	}
}

func TestFirewall_BlocksEchoedLeakInCompletion(t *testing.T) {
	// A compromised page induced the model to echo a materialized value into a
	// tool-call argument. The firewall must fail the completion so it cannot become
	// durable or drive an effect.
	g := NewGuard(nil)
	secret := "W83729104ZK"
	g.Register([]byte(secret))

	toolArgs, _ := json.Marshal(map[string]string{"field": secret})
	inner := &fakeDriver{completion: modeldriver.Completion{
		ToolCalls: []modeldriver.ToolCall{{Name: "portal.fill", Input: toolArgs}},
	}}
	f := NewFirewallDriver(inner, g)

	if _, err := f.Plan(context.Background(), req("system", "proceed")); err == nil {
		t.Fatal("an echoed secret in the completion was not blocked")
	}
}

func TestFirewall_ForwardsFeatureReporting(t *testing.T) {
	f := NewFirewallDriver(&fakeDriver{}, NewGuard(nil))
	if !f.SupportsFeature("claude-x", modeldriver.FeatureVision) {
		t.Fatal("SupportsFeature was not forwarded to the inner driver")
	}

	// A driver that does not report features declares none through the wrapper.
	bare := NewFirewallDriver(bareDriver{}, NewGuard(nil))
	if bare.SupportsFeature("m", modeldriver.FeatureTools) {
		t.Fatal("a non-reporting driver should declare no features")
	}
}

func imageReq(sensitive bool, part modeldriver.ContentPart) modeldriver.Request {
	return modeldriver.Request{
		SensitiveVision: sensitive,
		Messages:        []modeldriver.Message{{Parts: []modeldriver.ContentPart{part}}},
	}
}

func sanitizedFrame(t *testing.T) *protecteddata.SanitizedImage {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	img, err := protecteddata.Sanitize(buf.Bytes(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return &img
}

func TestFirewall_SensitiveVisionRefusesRawImage(t *testing.T) {
	inner := &fakeDriver{}
	f := NewFirewallDriver(inner, NewGuard(nil))

	_, err := f.Plan(context.Background(), imageReq(true, modeldriver.ContentPart{
		Type: modeldriver.PartImage, MediaType: "image/png", Data: []byte("raw-frame"),
	}))
	if err == nil {
		t.Fatal("a raw image on a sensitive request was not blocked")
	}
	if inner.called {
		t.Fatal("inner driver was called despite a blocked image")
	}
}

func TestFirewall_SensitiveVisionAdmitsSanitizedProof(t *testing.T) {
	inner := &fakeDriver{}
	f := NewFirewallDriver(inner, NewGuard(nil))

	_, err := f.Plan(context.Background(), imageReq(true, modeldriver.ContentPart{
		Type: modeldriver.PartImage, MediaType: "image/png", Sanitized: sanitizedFrame(t),
	}))
	if err != nil {
		t.Fatalf("a sanitized image was blocked: %v", err)
	}
	if !inner.called {
		t.Fatal("inner driver was not called for a sanitized image")
	}
}

func TestFirewall_RefusesAmbiguousImagePartEvenWhenNotSensitive(t *testing.T) {
	inner := &fakeDriver{}
	f := NewFirewallDriver(inner, NewGuard(nil))

	// Raw bytes riding beside a sanitized proof would let them travel under a
	// proof they never passed through; refused regardless of sensitivity.
	_, err := f.Plan(context.Background(), imageReq(false, modeldriver.ContentPart{
		Type: modeldriver.PartImage, MediaType: "image/png",
		Data: []byte("raw"), Sanitized: sanitizedFrame(t),
	}))
	if err == nil {
		t.Fatal("an image part with both raw bytes and a proof was not refused")
	}
	if inner.called {
		t.Fatal("inner driver was called despite the ambiguous part")
	}
}

func TestFirewall_RawImagePassesWhenNotSensitive(t *testing.T) {
	inner := &fakeDriver{}
	f := NewFirewallDriver(inner, NewGuard(nil))

	if _, err := f.Plan(context.Background(), imageReq(false, modeldriver.ContentPart{
		Type: modeldriver.PartImage, MediaType: "image/png", Data: []byte("raw-frame"),
	})); err != nil {
		t.Fatalf("a raw image on a non-sensitive request was blocked: %v", err)
	}
}

// bareDriver implements Driver but not FeatureReporter.
type bareDriver struct{}

func (bareDriver) Plan(context.Context, modeldriver.Request) (modeldriver.Completion, error) {
	return modeldriver.Completion{}, errors.New("unused")
}

func TestFirewallBlocksProtectedToolDefinitions(t *testing.T) {
	cases := []struct {
		name string
		tool modeldriver.Tool
	}{
		{name: "name", tool: modeldriver.Tool{Name: "SHADWAY_CANARY_leak99"}},
		{name: "description", tool: modeldriver.Tool{Name: "tool", Description: "SHADWAY_CANARY_leak99"}},
		{name: "schema example", tool: modeldriver.Tool{Name: "tool", InputSchema: json.RawMessage(`{"examples":["SHADWAY_CANARY_leak99"]}`)}},
		{name: "escaped schema example", tool: modeldriver.Tool{Name: "tool", InputSchema: json.RawMessage(`{"examples":["\u0053HADWAY_CANARY_leak99"]}`)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := req("system", "hello")
			request.Tools = []modeldriver.Tool{tc.tool}
			plan := &fakeDriver{}
			firewall := NewFirewallDriver(plan, NewGuard(nil))
			if _, err := firewall.Plan(context.Background(), request); err == nil || plan.called {
				t.Fatal("tool definition leaked during inference")
			}
		})
	}
}
