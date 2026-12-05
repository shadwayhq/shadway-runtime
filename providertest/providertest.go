// Package providertest is the shared conformance harness every provider
// module must pass (providers/README.md makes it non-negotiable). It follows
// the httptest precedent: a non-test package importing testing, imported only
// from provider test files — never from production code.
//
// The harness is spec-driven: it derives its assertions from the provider's
// own [provider.Descriptor] — the declared vocabulary generates the rejection
// fuzz, the Idempotent flags select the replay proofs, the declared events
// bound the translator's output — so a provider cannot under-declare its way
// past conformance. What it proves, per provider, with zero network access:
//
//   - the descriptor validates and every declared action has a live fixture;
//   - an undeclared action and every class of malformed param are rejected by
//     the proxy with stable codes, zero backend dispatches, and zero
//     credential reads;
//   - every non-idempotent action, replayed under one idempotency key,
//     dispatches exactly once and returns an equivalent result;
//   - results stay inside the declared output contract and leak no credential
//     material;
//   - the translator's event IDs are redelivery-stable and its emissions stay
//     inside the declared event contract.
package providertest

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"
	"github.com/shadwayhq/shadway-runtime/ingress"
	"github.com/shadwayhq/shadway-runtime/provider"
)

// Delivery is one raw webhook delivery for the translator checks: header and
// body exactly as the vendor's HTTP POST would carry them (signed by the
// provider's fake backend).
type Delivery struct {
	Header http.Header
	Body   []byte
}

// Spec drives [RunProvider]: a fresh descriptor over the provider's fake
// backend, plus the fixtures the generic assertions need.
type Spec struct {
	// New returns a fresh descriptor whose channel/translator run against a
	// fake backend (the provider's internal httptest server). Called once per
	// RunProvider.
	New func(t *testing.T) provider.Descriptor

	// Executions maps every declared action name to one VALID execution the
	// fake backend will accept. The harness fails if the map and the declared
	// vocabulary don't cover each other exactly.
	Executions map[string]shadway.Execution

	// Dispatches reports how many real backend effects have happened so far —
	// the fake backend's mutation counter. It is how the harness distinguishes
	// "the channel deduped" from "the channel resent".
	Dispatches func() int

	// Deliveries returns raw webhook deliveries for the translator checks,
	// each authentic (signed) and translatable. Required exactly when the
	// descriptor has a translator. Each delivery is translated twice to prove
	// redelivery stability.
	Deliveries func(t *testing.T) []Delivery

	// Now is the clock value handed to the translator; pick one consistent
	// with the deliveries' signature timestamps.
	Now time.Time
}

// RunProvider runs the full conformance suite as subtests of t.
func RunProvider(t *testing.T, s Spec) {
	t.Helper()
	if s.New == nil || s.Dispatches == nil {
		t.Fatal("providertest: Spec.New and Spec.Dispatches are required")
	}
	d := s.New(t)
	if err := d.Validate(); err != nil {
		t.Fatalf("providertest: descriptor invalid: %v", err)
	}
	if err := checkFixtureCoverage(d, s.Executions); err != nil {
		t.Fatal(err)
	}

	t.Run("shape_rejection", func(t *testing.T) { runRejections(t, d, s) })
	t.Run("execution_contract", func(t *testing.T) { runExecutions(t, d, s) })
	if d.Translator != nil {
		t.Run("translator", func(t *testing.T) { runTranslator(t, d, s) })
	}
}

// --- shape rejection through the real proxy ----------------------------------

// forbiddenResolver fails the test on any touch: the proof that a rejected
// proposal never causes a credential read.
type forbiddenResolver struct{ t *testing.T }

func (r forbiddenResolver) Resolve(context.Context, string) (shadway.Credentials, error) {
	r.t.Error("providertest: credential resolver touched for a proposal that must be rejected before resolution")
	return shadway.Credentials{}, nil
}

func runRejections(t *testing.T, d provider.Descriptor, s Spec) {
	t.Helper()
	reg := channel.NewRegistry()
	if err := provider.Bind(reg, d); err != nil {
		t.Fatalf("provider.Bind: %v", err)
	}
	proxy, err := channel.NewProxy(reg, forbiddenResolver{t})
	if err != nil {
		t.Fatal(err)
	}

	reject := func(t *testing.T, action shadway.Action, wantErr string) {
		t.Helper()
		before := s.Dispatches()
		out, err := proxy.Execute(context.Background(), channel.ExecuteRequest{
			Capability:    d.Capability,
			Action:        action,
			Decision:      shadway.Decision{Verdict: shadway.Allow},
			CredentialRef: "providertest-must-not-resolve",
		})
		if err != nil {
			t.Fatalf("rejection surfaced as a Go error (%v); must be a recorded result", err)
		}
		if out.Result.OK || out.Result.Err != wantErr {
			t.Errorf("Result = {OK:%v Err:%q}, want {OK:false Err:%q}", out.Result.OK, out.Result.Err, wantErr)
		}
		if delta := s.Dispatches() - before; delta != 0 {
			t.Errorf("rejected proposal caused %d backend dispatch(es)", delta)
		}
	}

	t.Run("undeclared_action", func(t *testing.T) {
		reject(t, shadway.Action{Name: d.Capability + ".providertest_undeclared"}, channel.ErrCodeUnknownAction)
	})

	for _, spec := range d.Actions.Specs() {
		base := s.Executions[spec.Name].Action.Params
		for _, fc := range fuzzCases(spec, base) {
			t.Run(spec.Name+"/"+fc.name, func(t *testing.T) {
				reject(t, shadway.Action{Name: spec.Name, Params: fc.params}, channel.ErrCodeInvalidParams)
			})
		}
	}
}

// fuzzCase is one deliberately malformed variant of a valid action.
type fuzzCase struct {
	name   string
	params map[string]any
}

// fuzzCases derives every rejection class the spec admits, mutating a clone
// of the valid base params one defect at a time.
func fuzzCases(spec shadway.ActionSpec, base map[string]any) []fuzzCase {
	var cases []fuzzCase
	add := func(name string, mutate func(map[string]any)) {
		p := cloneParams(base)
		mutate(p)
		cases = append(cases, fuzzCase{name: name, params: p})
	}

	add("unexpected_param", func(p map[string]any) { p["providertest_junk"] = true })
	for _, ps := range spec.Params {
		ps := ps
		if ps.Required {
			add("missing_"+ps.Key, func(p map[string]any) { delete(p, ps.Key) })
		}
		add("retyped_"+ps.Key, func(p map[string]any) { p[ps.Key] = wrongTyped(ps.Type) })
		if len(ps.Enum) > 0 {
			add("enum_miss_"+ps.Key, func(p map[string]any) { p[ps.Key] = "providertest_not_a_member" })
		}
		if ps.Min != nil {
			add("under_min_"+ps.Key, func(p map[string]any) { p[ps.Key] = *ps.Min - 1 })
		}
		if ps.Max != nil {
			add("over_max_"+ps.Key, func(p map[string]any) { p[ps.Key] = *ps.Max + 1 })
		}
		if ps.MaxLen > 0 {
			switch ps.Type {
			case shadway.ParamString:
				add("over_max_len_"+ps.Key, func(p map[string]any) {
					p[ps.Key] = strings.Repeat("x", ps.MaxLen+1)
				})
			case shadway.ParamStringList:
				add("over_max_len_"+ps.Key, func(p map[string]any) {
					items := make([]string, ps.MaxLen+1)
					for i := range items {
						items[i] = "x"
					}
					p[ps.Key] = items
				})
			}
		}
	}
	return cases
}

// wrongTyped returns a value guaranteed to violate the given type.
func wrongTyped(t shadway.ParamType) any {
	if t == shadway.ParamString {
		return float64(1)
	}
	return "providertest_wrong_type"
}

func cloneParams(base map[string]any) map[string]any {
	p := make(map[string]any, len(base)+1)
	maps.Copy(p, base)
	return p
}

// --- execution contract, direct against the channel ---------------------------

func runExecutions(t *testing.T, d provider.Descriptor, s Spec) {
	t.Helper()
	for _, spec := range d.Actions.Specs() {
		spec := spec
		t.Run(spec.Name, func(t *testing.T) {
			ex := s.Executions[spec.Name]
			before := s.Dispatches()

			result, err := d.Channel.Execute(context.Background(), ex)
			if err != nil || !result.OK {
				t.Fatalf("valid execution failed: %+v, %v", result, err)
			}
			if err := checkOutputContract(spec, result.Output); err != nil {
				t.Error(err)
			}
			if err := checkNoCredentialLeak(result.Output, ex.Credentials); err != nil {
				t.Error(err)
			}

			if !spec.Idempotent {
				if err := checkReplay(d.Channel, ex, result, s.Dispatches, before); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

// checkReplay re-executes ex under the same idempotency key and requires: one
// total backend dispatch since before, and an equivalent result — the SDK's
// crash-replay contract (see [shadway.Execution].IdempotencyKey).
func checkReplay(ch shadway.Channel, ex shadway.Execution, first shadway.Result, dispatches func() int, before int) error {
	if ex.IdempotencyKey == "" {
		return fmt.Errorf("providertest: non-idempotent action %q fixture has no IdempotencyKey", ex.Action.Name)
	}
	replayed, err := ch.Execute(context.Background(), ex)
	if err != nil {
		return fmt.Errorf("providertest: replay of %q errored: %w", ex.Action.Name, err)
	}
	if delta := dispatches() - before; delta != 1 {
		return fmt.Errorf("providertest: %q executed twice under one idempotency key caused %d backend dispatches, want exactly 1",
			ex.Action.Name, delta)
	}
	if replayed.OK != first.OK || !reflect.DeepEqual(replayed.Output, first.Output) {
		return fmt.Errorf("providertest: replay of %q returned a different result: first %+v, replay %+v",
			ex.Action.Name, first, replayed)
	}
	return nil
}

// checkOutputContract requires every emitted output key to be declared, every
// required field to be present, and every present value to satisfy its shape.
// Provider output is trusted runtime code, but conformance is where a drifted
// implementation must fail before its schema reaches an SDK or OpenAPI client.
func checkOutputContract(spec shadway.ActionSpec, output map[string]any) error {
	return checkFields("output for "+spec.Name, spec.Output, output)
}

func checkFields(subject string, specs []shadway.ParamSpec, values map[string]any) error {
	declared := make(map[string]bool, len(specs))
	for _, field := range specs {
		declared[field.Key] = true
		value, present := values[field.Key]
		if !present {
			if field.Required {
				return fmt.Errorf("providertest: %s is missing required field %q", subject, field.Key)
			}
			continue
		}
		if violations := field.ValidateValue(value); len(violations) > 0 {
			return fmt.Errorf("providertest: %s field %q violates its declared shape: %+v",
				subject, field.Key, violations)
		}
	}

	var undeclared []string
	for key := range values {
		if !declared[key] {
			undeclared = append(undeclared, key)
		}
	}
	sort.Strings(undeclared)
	if len(undeclared) > 0 {
		return fmt.Errorf("providertest: %s carries undeclared fields %v", subject, undeclared)
	}
	return nil
}

// checkNoCredentialLeak deep-walks output for the execution's credential
// material.
func checkNoCredentialLeak(output map[string]any, creds shadway.Credentials) error {
	for _, secret := range []string{creds.Ref, creds.Secret} {
		if secret == "" {
			continue
		}
		if path := findString(output, secret, "output"); path != "" {
			return fmt.Errorf("providertest: credential material leaked into result at %s", path)
		}
	}
	return nil
}

// findString walks nested maps/slices/strings looking for needle; returns the
// path of the first hit or "".
func findString(v any, needle, path string) string {
	switch val := v.(type) {
	case string:
		if strings.Contains(val, needle) {
			return path
		}
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if hit := findString(val[k], needle, path+"."+k); hit != "" {
				return hit
			}
		}
	case []any:
		for i, item := range val {
			if hit := findString(item, needle, fmt.Sprintf("%s[%d]", path, i)); hit != "" {
				return hit
			}
		}
	case []string:
		for i, item := range val {
			if strings.Contains(item, needle) {
				return fmt.Sprintf("%s[%d]", path, i)
			}
		}
	}
	return ""
}

// --- translator ---------------------------------------------------------------

func runTranslator(t *testing.T, d provider.Descriptor, s Spec) {
	t.Helper()
	if s.Deliveries == nil {
		t.Fatal("providertest: descriptor has a translator but Spec.Deliveries is nil")
	}
	deliveries := s.Deliveries(t)
	if len(deliveries) == 0 {
		t.Fatal("providertest: Spec.Deliveries returned none")
	}
	for i, delivery := range deliveries {
		t.Run(fmt.Sprintf("delivery_%d", i), func(t *testing.T) {
			first, ok, err := d.Translator.Translate(context.Background(), delivery.Header, delivery.Body, s.Now)
			if err != nil || !ok {
				t.Fatalf("Translate = ok:%v err:%v; want a routed event", ok, err)
			}
			redelivered, ok, err := d.Translator.Translate(context.Background(), delivery.Header, delivery.Body, s.Now)
			if err != nil || !ok {
				t.Fatalf("redelivery Translate = ok:%v err:%v", ok, err)
			}
			if err := checkTranslation(d, first, redelivered); err != nil {
				t.Error(err)
			}
		})
	}
}

// checkTranslation holds one translated event (and its redelivery) to the
// descriptor's declared contract.
func checkTranslation(d provider.Descriptor, first, redelivered ingress.RawEvent) error {
	if first.Provider != d.Name {
		return fmt.Errorf("providertest: event Provider = %q, want descriptor name %q", first.Provider, d.Name)
	}
	if first.ProviderEventID == "" {
		return fmt.Errorf("providertest: empty ProviderEventID — the router cannot dedupe it")
	}
	if redelivered.ProviderEventID != first.ProviderEventID {
		return fmt.Errorf("providertest: ProviderEventID changed across redelivery (%q vs %q) — at-least-once delivery becomes duplicate wakes",
			first.ProviderEventID, redelivered.ProviderEventID)
	}
	if first.Capability != d.Capability {
		return fmt.Errorf("providertest: event Capability = %q, want %q", first.Capability, d.Capability)
	}
	spec, ok := eventSpec(d, first.Kind)
	if !ok {
		return fmt.Errorf("providertest: emitted kind %q is not declared in the descriptor's events", first.Kind)
	}
	if len(spec.CorrelationKeys) > 0 && len(first.CorrelationKeys) == 0 {
		return fmt.Errorf("providertest: kind %q declares correlation keys but the event carries none", first.Kind)
	}
	if err := checkFields("event "+first.Kind+" payload", spec.Payload, first.Payload); err != nil {
		return err
	}
	return nil
}

func eventSpec(d provider.Descriptor, kind string) (provider.EventSpec, bool) {
	for _, e := range d.Events {
		if e.Kind == kind {
			return e, true
		}
	}
	return provider.EventSpec{}, false
}

// checkFixtureCoverage requires Executions and the declared vocabulary to
// cover each other exactly: an unfixtured action would silently escape the
// replay and contract checks, and a fixture for an undeclared action is a
// stale test.
func checkFixtureCoverage(d provider.Descriptor, executions map[string]shadway.Execution) error {
	for _, spec := range d.Actions.Specs() {
		ex, ok := executions[spec.Name]
		if !ok {
			return fmt.Errorf("providertest: declared action %q has no execution fixture", spec.Name)
		}
		if ex.Action.Name != spec.Name {
			return fmt.Errorf("providertest: fixture for %q carries action %q", spec.Name, ex.Action.Name)
		}
		if violations := d.Actions.Validate(ex.Action); violations != nil {
			return fmt.Errorf("providertest: fixture for %q is not spec-valid itself: %+v", spec.Name, violations)
		}
	}
	var stale []string
	for name := range executions {
		if _, ok := d.Actions.Spec(name); !ok {
			stale = append(stale, name)
		}
	}
	sort.Strings(stale)
	if len(stale) > 0 {
		return fmt.Errorf("providertest: fixtures for undeclared actions %v", stale)
	}
	return nil
}
