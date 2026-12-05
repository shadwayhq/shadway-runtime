package provider_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/provider"
)

type nopChannel struct{}

func (nopChannel) Execute(context.Context, shadway.Execution) (shadway.Result, error) {
	return shadway.Result{OK: true}, nil
}

type nopReconciler struct{}

func (nopReconciler) Reconcile(context.Context, shadway.Execution, shadway.Result, error) (shadway.Observation, error) {
	return shadway.Observation{Status: shadway.ObservationConfirmed}, nil
}

type nopTranslator struct{}

func (nopTranslator) Translate(context.Context, http.Header, []byte, time.Time) (ingress.RawEvent, bool, error) {
	return ingress.RawEvent{}, false, nil
}

func emailVocab(t *testing.T) shadway.Vocabulary {
	t.Helper()
	v, err := shadway.NewVocabulary(shadway.ActionSpec{
		Name:   "email.send",
		Params: []shadway.ParamSpec{{Key: "to", Type: shadway.ParamStringList, Required: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// valid returns a fully-formed descriptor tests then break one field at a time.
func valid(t *testing.T) provider.Descriptor {
	t.Helper()
	return provider.Descriptor{
		Name:         "email",
		Capability:   "email",
		Actions:      emailVocab(t),
		Channel:      nopChannel{},
		Reconciler:   nopReconciler{},
		Verification: shadway.VerifyReadAfterWrite,
		Translator:   nopTranslator{},
		Events: []provider.EventSpec{{
			Kind:            "email.received",
			Description:     "An inbound email arrived on a watched account.",
			CorrelationKeys: []string{"thread_id", "message_id"},
		}},
	}
}

func TestDescriptorValidate(t *testing.T) {
	t.Parallel()
	if err := valid(t).Validate(); err != nil {
		t.Fatalf("valid descriptor rejected: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*provider.Descriptor)
	}{
		{"empty name", func(d *provider.Descriptor) { d.Name = "" }},
		{"empty capability", func(d *provider.Descriptor) { d.Capability = "" }},
		{"vendor-encoding name", func(d *provider.Descriptor) { d.Name = "composio" }},
		{"nil channel", func(d *provider.Descriptor) { d.Channel = nil }},
		{"no vocabulary", func(d *provider.Descriptor) { d.Actions = shadway.Vocabulary{} }},
		{"foreign vocabulary", func(d *provider.Descriptor) { d.Name, d.Capability = "phone", "phone" }},
		{"verification without reconciler", func(d *provider.Descriptor) { d.Reconciler = nil }},
		{"translator without events", func(d *provider.Descriptor) { d.Events = nil }},
		{"events without translator", func(d *provider.Descriptor) { d.Translator = nil }},
		{"event with empty kind", func(d *provider.Descriptor) { d.Events[0].Kind = "" }},
		{"event kind outside capability", func(d *provider.Descriptor) { d.Events[0].Kind = "sms.received" }},
		{"duplicate event kind", func(d *provider.Descriptor) { d.Events = append(d.Events, d.Events[0]) }},
		{"malformed event payload", func(d *provider.Descriptor) {
			d.Events[0].Payload = []shadway.ParamSpec{{Key: "threadID", Type: shadway.ParamString}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := valid(t)
			tc.mutate(&d)
			if err := d.Validate(); err == nil {
				t.Fatal("Validate accepted a defective descriptor")
			}
		})
	}
}

// TestBindWiresTheFullContract proves Bind carries the vocabulary, reconciler,
// and verification policy into the binding — observed through proxy behavior,
// which is the only surface that matters.
func TestBindWiresTheFullContract(t *testing.T) {
	t.Parallel()
	reg := channel.NewRegistry()
	d := valid(t)
	if err := provider.Bind(reg, d); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	p, err := channel.NewProxy(reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	allow := shadway.Decision{Verdict: shadway.Allow}

	// The vocabulary is enforced: an undeclared action is rejected as data.
	out, err := p.Execute(context.Background(), channel.ExecuteRequest{
		Capability: "email",
		Action:     shadway.Action{Name: "email.forward"},
		Decision:   allow,
	})
	if err != nil || out.Result.Err != channel.ErrCodeUnknownAction {
		t.Fatalf("undeclared action: Result.Err = %q, err = %v; want %q",
			out.Result.Err, err, channel.ErrCodeUnknownAction)
	}

	// The verification policy rides along: a clean success is reconciled.
	out, err = p.Execute(context.Background(), channel.ExecuteRequest{
		Capability: "email",
		Action:     shadway.Action{Name: "email.send", Params: map[string]any{"to": []string{"a@x.com"}}},
		Decision:   allow,
	})
	if err != nil || !out.Result.OK {
		t.Fatalf("conforming action failed: %+v, %v", out.Result, err)
	}
	if out.Observation == nil || out.Observation.Status != shadway.ObservationConfirmed {
		t.Fatalf("read-after-write reconciliation did not run: %+v", out.Observation)
	}

	// Duplicate binding of the same capability still refuses.
	if err := provider.Bind(reg, valid(t)); err == nil {
		t.Fatal("Bind accepted a duplicate capability")
	}
}

func TestBindRejectsDefectiveDescriptor(t *testing.T) {
	t.Parallel()
	d := valid(t)
	d.Channel = nil
	if err := provider.Bind(channel.NewRegistry(), d); err == nil {
		t.Fatal("Bind accepted a defective descriptor")
	}
	if err := provider.Bind(nil, valid(t)); err == nil {
		t.Fatal("Bind accepted a nil registry")
	}
}
