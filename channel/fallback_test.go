package channel_test

import (
	"context"
	"errors"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"
)

// TestFallbackRoutesOnlyUnboundNamespaces proves a fallback channel executes
// actions no static binding claims, never shadows a static binding, is set at
// most once, and stays invisible to Lookup (which answers whether a
// namespace's own provider is deployed).
func TestFallbackRoutesOnlyUnboundNamespaces(t *testing.T) {
	t.Parallel()
	reg := channel.NewRegistry()
	static := &spyChannel{result: shadway.Result{OK: true, Output: map[string]any{"from": "static"}}}
	fallback := &spyChannel{result: shadway.Result{OK: true, Output: map[string]any{"from": "fallback"}}}
	if err := reg.Bind("email", static); err != nil {
		t.Fatal(err)
	}
	p, err := channel.NewProxy(reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(capability, name string) (shadway.Result, error) {
		out, err := p.Execute(context.Background(), channel.ExecuteRequest{
			Capability: capability, Action: shadway.Action{Name: name}, Decision: allow(), IdempotencyKey: "k",
		})
		return out.Result, err
	}

	if _, err := exec("purchasing", "purchasing.file_orders"); !errors.Is(err, channel.ErrNotBound) {
		t.Fatalf("before a fallback, err = %v, want ErrNotBound", err)
	}
	if err := reg.BindFallback(fallback); err != nil {
		t.Fatalf("BindFallback: %v", err)
	}
	if err := reg.BindFallback(&spyChannel{}); !errors.Is(err, channel.ErrDuplicateBinding) {
		t.Fatalf("second fallback err = %v, want ErrDuplicateBinding", err)
	}
	if err := reg.BindFallback(nil); err == nil {
		t.Fatal("nil fallback accepted")
	}

	res, err := exec("purchasing", "purchasing.file_orders")
	if err != nil || res.Output["from"] != "fallback" || fallback.gotAction.Name != "purchasing.file_orders" {
		t.Fatalf("unbound namespace = %+v, %v, want the fallback", res, err)
	}
	res, err = exec("email", "email.send")
	if err != nil || res.Output["from"] != "static" {
		t.Fatalf("bound namespace = %+v, %v, want the static binding", res, err)
	}
	if _, ok := reg.Lookup("purchasing"); ok {
		t.Error("Lookup reported the fallback as a namespace binding")
	}
}

func TestFallbackRefusesAVocabulary(t *testing.T) {
	t.Parallel()
	vocab, err := shadway.NewVocabulary(shadway.ActionSpec{Name: "ops.run", Idempotent: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := channel.NewRegistry().BindFallback(&spyChannel{}, channel.WithActions(vocab)); err == nil {
		t.Fatal("a fallback accepted a single-capability vocabulary")
	}
}
