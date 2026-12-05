package worker

import (
	"testing"

	"github.com/shadwayhq/shadway-runtime/agent"
)

// splitScope must parse the trigger's "rule|kind|id" payload, including a global
// scope whose id is empty, and reject anything without both separators.
func TestSplitScope(t *testing.T) {
	cases := []struct {
		name           string
		payload        string
		rule, kind, id string
		ok             bool
	}{
		{name: "org scope", payload: "rule7|org|acme", rule: "rule7", kind: "org", id: "acme", ok: true},
		{name: "global empty id", payload: "rule7|global|", rule: "rule7", kind: "global", id: "", ok: true},
		{name: "provider account id with no extra split", payload: "r|provider_account|byok:acme", rule: "r", kind: "provider_account", id: "byok:acme", ok: true},
		{name: "missing second separator", payload: "rule7|org", ok: false},
		{name: "empty", payload: "", ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rule, kind, id, ok := splitScope(tc.payload)
			if ok != tc.ok {
				t.Fatalf("ok = %v, want %v", ok, tc.ok)
			}
			if !ok {
				return
			}
			if rule != tc.rule || kind != tc.kind || id != tc.id {
				t.Fatalf("got (%q,%q,%q), want (%q,%q,%q)", rule, kind, id, tc.rule, tc.kind, tc.id)
			}
		})
	}
}

// The wake topic the service computes from a wait's operation id must match the
// topic the agent parks on, or an early wake reaches no one. This locks that shared
// contract.
func TestEffectAdmitTopicContract(t *testing.T) {
	const op = "eff:task123:2:0"
	if got, want := agent.EffectAdmitTopic(op), "admit:effect:"+op; got != want {
		t.Fatalf("EffectAdmitTopic = %q, want %q", got, want)
	}
}
