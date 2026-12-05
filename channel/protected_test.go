package channel_test

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/protecteddata"
)

// fakeMaterializer scripts the broker side of a disclosure: it hands back one
// value and records which authorizations were marked delivered or unknown.
type fakeMaterializer struct {
	value          protecteddata.Plaintext
	materializeErr error
	delivered      []string
	unknown        []string
}

func (f *fakeMaterializer) Materialize(_ context.Context, _ string) (protecteddata.Plaintext, error) {
	return f.value, f.materializeErr
}

func (f *fakeMaterializer) MarkDelivered(_ context.Context, authorizationID string) error {
	f.delivered = append(f.delivered, authorizationID)
	return nil
}

func (f *fakeMaterializer) MarkUnknown(_ context.Context, authorizationID string) error {
	f.unknown = append(f.unknown, authorizationID)
	return nil
}

// protectedSpyChannel reads its protected field through the supported seam and
// records the bytes it would put at the sink, so a test can prove the value
// reached the channel — and only the channel.
type protectedSpyChannel struct {
	disclosed string
	gotAlias  any
	result    shadway.Result
	err       error
}

func (s *protectedSpyChannel) Execute(_ context.Context, ex shadway.Execution) (shadway.Result, error) {
	s.gotAlias = ex.Action.Params["ssn"]
	if bytes, ok := ex.ProtectedField("ssn"); ok {
		s.disclosed = string(bytes)
	}
	return s.result, s.err
}

func protectedAction() shadway.Action {
	return shadway.Action{
		Name:   "verify.identity",
		Params: map[string]any{"ssn": "identity_ssn"},
		ProtectedDisclosures: []shadway.ProtectedDisclosure{
			{ParamKey: "ssn", Alias: "identity_ssn", AuthorizationID: "auth_1"},
		},
	}
}

func TestProxyMaterializesProtectedDisclosureToTheSink(t *testing.T) {
	t.Parallel()
	reg := channel.NewRegistry()
	ch := &protectedSpyChannel{result: shadway.Result{OK: true}}
	if err := reg.Bind("verify", ch); err != nil {
		t.Fatal(err)
	}
	mat := &fakeMaterializer{value: protecteddata.NewPlaintext([]byte("123-45-6789"))}
	proxy, err := channel.NewProxy(reg, nil, channel.WithProtectedMaterializer(mat))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := proxy.Execute(context.Background(), channel.ExecuteRequest{
		Capability: "verify",
		Action:     protectedAction(),
		Decision:   allow(),
	}); err != nil {
		t.Fatalf("Execute: %v", err)
	}

	// The value reached the channel through the seam; the durable param still held
	// only the alias.
	if ch.disclosed != "123-45-6789" {
		t.Fatalf("channel disclosed %q, want the materialized value", ch.disclosed)
	}
	if ch.gotAlias != "identity_ssn" {
		t.Fatalf("param at the channel = %v, want the alias, never the value", ch.gotAlias)
	}
	// A clean return marks the disclosure delivered, once.
	if len(mat.delivered) != 1 || mat.delivered[0] != "auth_1" || len(mat.unknown) != 0 {
		t.Fatalf("delivered = %v, unknown = %v, want one delivered", mat.delivered, mat.unknown)
	}
}

func TestProxyRefusesDisclosureWithoutMaterializer(t *testing.T) {
	t.Parallel()
	reg := channel.NewRegistry()
	ch := &protectedSpyChannel{result: shadway.Result{OK: true}}
	if err := reg.Bind("verify", ch); err != nil {
		t.Fatal(err)
	}
	// No materializer configured: an action that discloses a protected value must
	// be refused, never sent with its bare alias.
	proxy, err := channel.NewProxy(reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proxy.Execute(context.Background(), channel.ExecuteRequest{
		Capability: "verify",
		Action:     protectedAction(),
		Decision:   allow(),
	}); err == nil {
		t.Fatal("Execute disclosed a protected value with no materializer configured")
	}
	if ch.disclosed != "" || ch.gotAlias != nil {
		t.Fatal("the channel was reached despite the missing materializer")
	}
}

func TestProxyMarksDisclosureUnknownOnTransportError(t *testing.T) {
	t.Parallel()
	reg := channel.NewRegistry()
	// The channel fails and no reconciler is bound, so the effect is indeterminate.
	ch := &protectedSpyChannel{err: errors.New("transport down")}
	if err := reg.Bind("verify", ch); err != nil {
		t.Fatal(err)
	}
	mat := &fakeMaterializer{value: protecteddata.NewPlaintext([]byte("123-45-6789"))}
	proxy, err := channel.NewProxy(reg, nil, channel.WithProtectedMaterializer(mat))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proxy.Execute(context.Background(), channel.ExecuteRequest{
		Capability: "verify",
		Action:     protectedAction(),
		Decision:   allow(),
	}); err == nil {
		t.Fatal("Execute hid a transport error")
	}
	if len(mat.unknown) != 1 || mat.unknown[0] != "auth_1" || len(mat.delivered) != 0 {
		t.Fatalf("unknown = %v, delivered = %v, want one unknown", mat.unknown, mat.delivered)
	}
}
