package providertest

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/provider"
)

// --- a minimal conforming provider the harness must pass ----------------------

var toyActions = shadway.MustVocabulary(
	shadway.ActionSpec{
		Name:   "toy.poke",
		Params: []shadway.ParamSpec{{Key: "id", Type: shadway.ParamString, Required: true, MaxLen: 8}},
		Output: []shadway.ParamSpec{{Key: "echo", Type: shadway.ParamString, Required: true}},
	},
	shadway.ActionSpec{
		Name:       "toy.peek",
		Idempotent: true,
	},
)

// toyChannel dedupes on the idempotency key like a real provider must.
type toyChannel struct {
	dispatches int
	seen       map[string]shadway.Result
	dedupe     bool // false simulates a broken provider that resends
	leak       string
}

func newToyChannel() *toyChannel {
	return &toyChannel{seen: make(map[string]shadway.Result), dedupe: true}
}

func (c *toyChannel) Execute(_ context.Context, ex shadway.Execution) (shadway.Result, error) {
	if ex.Action.Name == "toy.peek" {
		return shadway.Result{OK: true}, nil
	}
	if c.dedupe {
		if r, ok := c.seen[ex.IdempotencyKey]; ok {
			return r, nil
		}
	}
	c.dispatches++
	out := map[string]any{"echo": ex.Action.Params["id"]}
	if c.leak != "" {
		out["echo"] = c.leak
	}
	r := shadway.Result{OK: true, Output: out}
	c.seen[ex.IdempotencyKey] = r
	return r, nil
}

type toyTranslator struct{ unstable int }

func (tr *toyTranslator) Translate(_ context.Context, hdr http.Header, body []byte, _ time.Time) (ingress.RawEvent, bool, error) {
	id := hdr.Get("webhook-id")
	if tr.unstable > 0 { // simulates a translator that re-keys redeliveries
		id = strings.Repeat("x", tr.unstable)
		tr.unstable++
	}
	return ingress.RawEvent{
		Provider:        "toy",
		ProviderEventID: id,
		Capability:      "toy",
		Kind:            "toy.pinged",
		CorrelationKeys: []string{string(body)},
		Payload:         map[string]any{"ping_id": string(body)},
	}, true, nil
}

func toyDescriptor(ch *toyChannel, tr *toyTranslator) provider.Descriptor {
	return provider.Descriptor{
		Name:       "toy",
		Capability: "toy",
		Actions:    toyActions,
		Channel:    ch,
		Translator: tr,
		Events: []provider.EventSpec{{
			Kind:            "toy.pinged",
			Description:     "The toy was pinged.",
			CorrelationKeys: []string{"ping_id"},
			Payload:         []shadway.ParamSpec{{Key: "ping_id", Type: shadway.ParamString, Required: true}},
		}},
	}
}

func toyExecutions() map[string]shadway.Execution {
	return map[string]shadway.Execution{
		"toy.poke": {
			Action:         shadway.Action{Name: "toy.poke", Params: map[string]any{"id": "abc"}},
			IdempotencyKey: "exec:t-1:0:0",
			Credentials:    shadway.Credentials{Ref: "toy|user|conn"},
		},
		"toy.peek": {
			Action: shadway.Action{Name: "toy.peek"},
		},
	}
}

// TestRunProviderPassesConformingProvider is the harness's own happy path: a
// provider built to the standard sails through.
func TestRunProviderPassesConformingProvider(t *testing.T) {
	ch := newToyChannel()
	RunProvider(t, Spec{
		New:        func(*testing.T) provider.Descriptor { return toyDescriptor(ch, &toyTranslator{}) },
		Executions: toyExecutions(),
		Dispatches: func() int { return ch.dispatches },
		Deliveries: func(*testing.T) []Delivery {
			hdr := http.Header{}
			hdr.Set("webhook-id", "evt_1")
			return []Delivery{{Header: hdr, Body: []byte("ping-1")}}
		},
	})
}

// --- the harness must CATCH violations, proven against its internals ----------

func TestCheckReplayCatchesDoubleDispatch(t *testing.T) {
	ch := newToyChannel()
	ch.dedupe = false // broken: every replay is a fresh send
	ex := toyExecutions()["toy.poke"]

	before := ch.dispatches
	first, err := ch.Execute(context.Background(), ex)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkReplay(ch, ex, first, func() int { return ch.dispatches }, before); err == nil {
		t.Fatal("checkReplay accepted a channel that double-dispatched")
	}
}

func TestCheckReplayRequiresIdempotencyKey(t *testing.T) {
	ch := newToyChannel()
	ex := toyExecutions()["toy.poke"]
	ex.IdempotencyKey = ""
	if err := checkReplay(ch, ex, shadway.Result{}, func() int { return 0 }, 0); err == nil {
		t.Fatal("checkReplay accepted a keyless non-idempotent fixture")
	}
}

func TestCheckNoCredentialLeakCatchesNestedLeak(t *testing.T) {
	creds := shadway.Credentials{Ref: "toy|user|conn", Secret: "s3cret"}
	cases := []map[string]any{
		{"echo": "prefix s3cret suffix"},
		{"nested": map[string]any{"deep": []any{"toy|user|conn"}}},
		{"list": []string{"ok", "s3cret"}},
	}
	for _, output := range cases {
		if err := checkNoCredentialLeak(output, creds); err == nil {
			t.Fatalf("leak not caught in %+v", output)
		}
	}
	if err := checkNoCredentialLeak(map[string]any{"echo": "clean"}, creds); err != nil {
		t.Fatalf("false positive: %v", err)
	}
}

func TestCheckOutputContractCatchesUndeclaredKey(t *testing.T) {
	spec, _ := toyActions.Spec("toy.poke")
	if err := checkOutputContract(spec, map[string]any{"echo": "x", "sneaky": 1}); err == nil {
		t.Fatal("undeclared output key not caught")
	}
	if err := checkOutputContract(spec, map[string]any{"echo": "x"}); err != nil {
		t.Fatalf("false positive: %v", err)
	}
	if err := checkOutputContract(spec, nil); err == nil {
		t.Fatal("missing required output not caught")
	}
	if err := checkOutputContract(spec, map[string]any{"echo": 42}); err == nil {
		t.Fatal("wrongly typed output not caught")
	}
}

func TestCheckTranslationCatchesContractBreaks(t *testing.T) {
	d := toyDescriptor(newToyChannel(), &toyTranslator{})
	good := ingress.RawEvent{
		Provider: "toy", ProviderEventID: "evt_1", Capability: "toy",
		Kind: "toy.pinged", CorrelationKeys: []string{"p"}, Payload: map[string]any{"ping_id": "p"},
	}
	if err := checkTranslation(d, good, good); err != nil {
		t.Fatalf("false positive: %v", err)
	}

	cases := []struct {
		name               string
		first, redelivered ingress.RawEvent
	}{
		{"unstable event id", good, func() ingress.RawEvent { e := good; e.ProviderEventID = "evt_2"; return e }()},
		{"empty event id", func() ingress.RawEvent { e := good; e.ProviderEventID = ""; return e }(), good},
		{"vendor-keyed provider", func() ingress.RawEvent { e := good; e.Provider = "composio"; return e }(), good},
		{"undeclared kind", func() ingress.RawEvent { e := good; e.Kind = "toy.vanished"; return e }(), good},
		{"missing correlation keys", func() ingress.RawEvent { e := good; e.CorrelationKeys = nil; return e }(), good},
		{"undeclared payload key", func() ingress.RawEvent {
			e := good
			e.Payload = map[string]any{"ping_id": "p", "raw_vendor_blob": "x"}
			return e
		}(), good},
		{"missing required payload", func() ingress.RawEvent {
			e := good
			e.Payload = nil
			return e
		}(), good},
		{"wrong payload type", func() ingress.RawEvent {
			e := good
			e.Payload = map[string]any{"ping_id": 42}
			return e
		}(), good},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			re := tc.redelivered
			if re.ProviderEventID == tc.first.ProviderEventID && tc.name != "unstable event id" {
				re = tc.first
			}
			if err := checkTranslation(d, tc.first, re); err == nil {
				t.Fatal("contract break not caught")
			}
		})
	}
}

func TestCheckFixtureCoverage(t *testing.T) {
	d := toyDescriptor(newToyChannel(), &toyTranslator{})

	missing := toyExecutions()
	delete(missing, "toy.peek")
	if err := checkFixtureCoverage(d, missing); err == nil {
		t.Fatal("missing fixture not caught")
	}

	stale := toyExecutions()
	stale["toy.gone"] = shadway.Execution{Action: shadway.Action{Name: "toy.gone"}}
	if err := checkFixtureCoverage(d, stale); err == nil {
		t.Fatal("stale fixture not caught")
	}

	invalid := toyExecutions()
	invalid["toy.poke"] = shadway.Execution{Action: shadway.Action{Name: "toy.poke"}} // missing required id
	if err := checkFixtureCoverage(d, invalid); err == nil {
		t.Fatal("spec-invalid fixture not caught")
	}

	if err := checkFixtureCoverage(d, toyExecutions()); err != nil {
		t.Fatalf("false positive: %v", err)
	}
}
