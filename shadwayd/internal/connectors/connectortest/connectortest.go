// Package connectortest is the conformance suite every connector passes,
// modeled on providertest. It is a non-test package importing testing,
// imported only from connector test files, never from production code.
//
// The suite is driven by the connector's own manifest, so a connector cannot
// under-declare its way past it. Against the connector's fake backend (an
// httptest server replaying recorded vendor responses, so it runs offline) it
// proves:
//
//   - the manifest validates and every declared operation has a fixture;
//   - every write, replayed under one idempotency key, dispatches exactly once
//     and returns the same result; an interrupted attempt is adopted by its
//     probe or reported unknown_outcome, never dispatched again;
//   - a write without an idempotency key is refused with no dispatch;
//   - Verify reads each write back as found and matching;
//   - outputs stay inside the declared fields and no credential material
//     appears in any output, error, or log line;
//   - vendor failures map to the declared closed-set codes, with
//     unknown_outcome always indeterminate;
//   - metadata answers have the declared shape;
//   - trigger polls establish a baseline, report each change once, and give
//     the same event keys when the same range is polled again (redelivery).
package connectortest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
)

// Case is one valid request for an operation, plus optional setup on the
// fake backend.
type Case struct {
	Request connectors.Request
	Arrange func(t *testing.T)
}

// ErrorCase injects a vendor failure and names the code it must map to.
type ErrorCase struct {
	Name     string
	Request  connectors.Request
	Arrange  func(t *testing.T)
	WantCode connectors.Code
}

// TriggerCase drives one trigger: Params say what is watched, and Change
// makes the backend report one new change after the baseline.
type TriggerCase struct {
	Params map[string]string
	Change func(t *testing.T)
}

// Spec drives Run.
type Spec struct {
	// New builds the connector over the fake backend, writing through effects
	// and logging to log.
	New func(t *testing.T, effects connectors.Effects, log *slog.Logger) connectors.Connector
	// Connection is an authenticated connection to the fake backend.
	Connection func(t *testing.T) connectors.Connection
	// Secrets is the credential material the connection carries (tokens the
	// fake accepts). None may appear in outputs, errors or logs.
	Secrets []string
	// Dispatches counts mutating requests the backend has received.
	Dispatches func() int
	// Cases maps "object.operation" to a valid request for every declared
	// object operation.
	Cases map[string]Case
	// Errors are injected failures.
	Errors []ErrorCase
	// Metadata lists scopes to browse.
	Metadata []connectors.Scope
	// Triggers maps every declared trigger key to its driver.
	Triggers map[string]TriggerCase
}

// Run runs the suite as subtests of t.
func Run(t *testing.T, s Spec) {
	t.Helper()
	if s.New == nil || s.Connection == nil || s.Dispatches == nil {
		t.Fatal("connectortest: Spec.New, Spec.Connection and Spec.Dispatches are required")
	}
	var logs syncBuffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	effects := NewMemoryEffects()
	c := s.New(t, effects, log)
	m := c.Manifest()
	if err := m.Validate(); err != nil {
		t.Fatalf("connectortest: manifest invalid: %v", err)
	}
	if m.Status == connectors.StatusComingSoon {
		t.Fatal("connectortest: a coming_soon manifest has no adapter to test")
	}
	if err := checkCoverage(m, s); err != nil {
		t.Fatal(err)
	}
	conn := s.Connection(t)

	t.Run("operations", func(t *testing.T) { runOperations(t, c, conn, s, effects) })
	t.Run("missing_key", func(t *testing.T) { runMissingKey(t, c, conn, s) })
	t.Run("errors", func(t *testing.T) { runErrors(t, c, conn, s) })
	t.Run("metadata", func(t *testing.T) { runMetadata(t, c, conn, s) })
	if len(m.Triggers) > 0 {
		t.Run("triggers", func(t *testing.T) { runTriggers(t, c, conn, s) })
	}
	t.Run("logs", func(t *testing.T) {
		if hit := findSecret(logs.String(), s.Secrets); hit != "" {
			t.Errorf("connectortest: credential material leaked into logs")
		}
	})
}

func checkCoverage(m connectors.Manifest, s Spec) error {
	want := map[string]bool{}
	for _, o := range m.Objects {
		for _, op := range o.Operations {
			want[o.Name+"."+op] = true
		}
	}
	var missing, extra []string
	for k := range want {
		if _, ok := s.Cases[k]; !ok {
			missing = append(missing, k)
		}
	}
	for k := range s.Cases {
		if !want[k] {
			extra = append(extra, k)
		}
	}
	for _, trig := range m.Triggers {
		if _, ok := s.Triggers[trig.Key]; !ok {
			missing = append(missing, "trigger "+trig.Key)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		return fmt.Errorf("connectortest: fixtures missing %v, undeclared %v", missing, extra)
	}
	return nil
}

func runOperations(t *testing.T, c connectors.Connector, conn connectors.Connection, s Spec, effects *MemoryEffects) {
	m := c.Manifest()
	keys := make([]string, 0, len(s.Cases))
	for k := range s.Cases {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		tc := s.Cases[k]
		t.Run(k, func(t *testing.T) {
			if tc.Arrange != nil {
				tc.Arrange(t)
			}
			obj, _ := m.Object(tc.Request.Object)
			before := s.Dispatches()
			resp, err := c.Do(context.Background(), conn, tc.Request)
			if err != nil {
				t.Fatalf("valid %s failed: %v", k, err)
			}
			if resp.Indeterminate {
				t.Errorf("a successful %s must not be indeterminate", k)
			}
			if err := checkOutput(obj, resp.Output); err != nil {
				t.Error(err)
			}
			if hit := findSecretIn(resp.Output, s.Secrets); hit != "" {
				t.Errorf("connectortest: credential material leaked into output at %s", hit)
			}
			if !tc.Request.Write() {
				if d := s.Dispatches() - before; d != 0 {
					t.Errorf("lookup %s dispatched %d mutations", k, d)
				}
				return
			}
			if tc.Request.IdempotencyKey == "" {
				t.Fatalf("write fixture %s has no idempotency key", k)
			}
			if d := s.Dispatches() - before; d != 1 {
				t.Errorf("%s dispatched %d mutations, want 1", k, d)
			}
			replay, err := c.Do(context.Background(), conn, tc.Request)
			if err != nil {
				t.Fatalf("replay of %s errored: %v", k, err)
			}
			if d := s.Dispatches() - before; d != 1 {
				t.Errorf("%s under one idempotency key dispatched %d times, want exactly 1", k, d)
			}
			if !reflect.DeepEqual(replay.Output, resp.Output) {
				t.Errorf("replay of %s returned a different result:\nfirst  %v\nreplay %v", k, resp.Output, replay.Output)
			}

			obs, err := c.Verify(context.Background(), conn, tc.Request, resp)
			if err != nil {
				t.Fatalf("verify of %s errored: %v", k, err)
			}
			if tc.Request.Operation == connectors.OpDelete {
				if obs.Found {
					t.Errorf("verify of %s found the deleted record", k)
				}
			} else if !obs.Found || !obs.Matches {
				t.Errorf("verify of %s = found %v matches %v mismatches %v", k, obs.Found, obs.Matches, obs.Mismatches)
			}
			if hit := findSecretIn(obs.Output, s.Secrets); hit != "" {
				t.Errorf("connectortest: credential material leaked into verify output at %s", hit)
			}

			// An interrupted attempt: the claim is pending, the effect landed.
			effects.Interrupt(connectors.EffectKey{ConnectionID: conn.ID, IdempotencyKey: tc.Request.IdempotencyKey})
			recovered, err := c.Do(context.Background(), conn, tc.Request)
			if d := s.Dispatches() - before; d != 1 {
				t.Errorf("recovery of an interrupted %s dispatched again (%d total)", k, d)
			}
			switch {
			case err == nil:
				if !sameIdentity(recovered.Output, resp.Output) {
					t.Errorf("recovery of %s adopted a different record: %v vs %v", k, recovered.Output, resp.Output)
				}
			case connectors.CodeOf(err) == connectors.CodeUnknownOutcome:
				if !recovered.Indeterminate {
					t.Errorf("unknown_outcome for %s must be indeterminate", k)
				}
			default:
				t.Errorf("recovery of an interrupted %s = %v, want the adopted result or unknown_outcome", k, err)
			}
		})
	}
}

func runMissingKey(t *testing.T, c connectors.Connector, conn connectors.Connection, s Spec) {
	for k, tc := range s.Cases {
		if !tc.Request.Write() {
			continue
		}
		req := tc.Request
		req.IdempotencyKey = ""
		before := s.Dispatches()
		_, err := c.Do(context.Background(), conn, req)
		if connectors.CodeOf(err) != connectors.CodeBadInput {
			t.Errorf("%s without an idempotency key = %v, want bad_input", k, err)
		}
		if d := s.Dispatches() - before; d != 0 {
			t.Errorf("%s without an idempotency key dispatched %d times", k, d)
		}
	}
}

func runErrors(t *testing.T, c connectors.Connector, conn connectors.Connection, s Spec) {
	seen := map[connectors.Code]bool{}
	for _, ec := range s.Errors {
		t.Run(ec.Name, func(t *testing.T) {
			if ec.Arrange != nil {
				ec.Arrange(t)
			}
			resp, err := c.Do(context.Background(), conn, ec.Request)
			if got := connectors.CodeOf(err); got != ec.WantCode {
				t.Fatalf("code = %q, want %q (%v)", got, ec.WantCode, err)
			}
			seen[ec.WantCode] = true
			if ec.WantCode == connectors.CodeUnknownOutcome && !resp.Indeterminate {
				t.Error("unknown_outcome must come with an indeterminate response")
			}
			if ec.WantCode != connectors.CodeUnknownOutcome && resp.Indeterminate {
				t.Error("a definitive failure must not be indeterminate")
			}
			if hit := findSecret(errorText(err), s.Secrets); hit != "" {
				t.Error("connectortest: credential material leaked into an error")
			}
			if connectors.MessageOf(err) == "" {
				t.Error("a failure must carry a plain-language message")
			}
		})
	}
	for _, want := range []connectors.Code{connectors.CodeNotFound, connectors.CodeRejected, connectors.CodeUnavailable} {
		if !seen[want] {
			t.Errorf("connectortest: no error fixture proves the mapping to %s", want)
		}
	}
}

func runMetadata(t *testing.T, c connectors.Connector, conn connectors.Connection, s Spec) {
	if len(s.Metadata) == 0 {
		t.Fatal("connectortest: at least one metadata scope is required")
	}
	for i, scope := range s.Metadata {
		cat, err := c.Metadata(context.Background(), conn, scope)
		if err != nil {
			t.Fatalf("metadata %d (%+v): %v", i, scope, err)
		}
		if len(cat.Options) == 0 && len(cat.Objects) == 0 {
			t.Errorf("metadata %d (%+v) returned nothing", i, scope)
		}
		for _, o := range cat.Options {
			if o.ID == "" || o.Label == "" {
				t.Errorf("metadata option %+v needs an id and a label", o)
			}
		}
		for _, o := range cat.Objects {
			if o.Name == "" || o.Label == "" {
				t.Errorf("metadata object %+v needs a name and a label", o)
			}
			for _, f := range o.Fields {
				if f.Key == "" || f.Type == "" || !slices.Contains(connectors.Roles, f.Role) {
					t.Errorf("metadata field %+v needs a key, a type and a known role", f)
				}
			}
		}
		if hit := findSecretIn(cat, s.Secrets); hit != "" {
			t.Errorf("connectortest: credential material leaked into metadata")
		}
	}
}

func runTriggers(t *testing.T, c connectors.Connector, conn connectors.Connection, s Spec) {
	poller, ok := c.(connectors.Poller)
	if !ok {
		t.Fatal("connectortest: a connector with triggers must poll (the backstop)")
	}
	for _, trig := range c.Manifest().Triggers {
		t.Run(trig.Key, func(t *testing.T) {
			ctx := context.Background()
			w := connectors.Watch{Trigger: trig.Key, Params: s.Triggers[trig.Key].Params}
			base, err := poller.Poll(ctx, conn, w, "")
			if err != nil {
				t.Fatalf("baseline poll: %v", err)
			}
			if len(base.Events) != 0 {
				t.Errorf("a baseline poll must not fire for history, got %d events", len(base.Events))
			}
			if base.Cursor == "" {
				t.Fatal("a baseline poll must return a cursor")
			}
			s.Triggers[trig.Key].Change(t)
			first, err := drain(ctx, poller, conn, w, base.Cursor)
			if err != nil {
				t.Fatalf("poll after change: %v", err)
			}
			if len(first.Events) == 0 {
				t.Fatal("a change after the baseline must produce an event")
			}
			for _, ev := range first.Events {
				if ev.Key == "" || ev.ItemID == "" || ev.Trigger != trig.Key {
					t.Errorf("event %+v needs a key, an item id and its trigger", ev)
				}
				if hit := findSecretIn(ev.Data, s.Secrets); hit != "" {
					t.Errorf("connectortest: credential material leaked into an event")
				}
			}
			again, err := drain(ctx, poller, conn, w, base.Cursor)
			if err != nil {
				t.Fatalf("redelivered poll: %v", err)
			}
			if !slices.Equal(eventKeys(first.Events), eventKeys(again.Events)) {
				t.Errorf("event keys are not redelivery-stable: %v then %v", eventKeys(first.Events), eventKeys(again.Events))
			}
			after, err := drain(ctx, poller, conn, w, first.Cursor)
			if err != nil {
				t.Fatalf("poll from the new cursor: %v", err)
			}
			if len(after.Events) != 0 {
				t.Errorf("polling from the advanced cursor repeated %d events", len(after.Events))
			}
		})
	}
}

// drain polls until the cursor has caught up.
func drain(ctx context.Context, p connectors.Poller, conn connectors.Connection, w connectors.Watch, cursor string) (connectors.PollResult, error) {
	var all connectors.PollResult
	for range 20 {
		res, err := p.Poll(ctx, conn, w, cursor)
		if err != nil {
			return connectors.PollResult{}, err
		}
		all.Events = append(all.Events, res.Events...)
		all.Cursor = res.Cursor
		cursor = res.Cursor
		if !res.More {
			return all, nil
		}
	}
	return all, errors.New("connectortest: poll never caught up")
}

func eventKeys(events []connectors.TriggerEvent) []string {
	keys := make([]string, 0, len(events))
	for _, e := range events {
		keys = append(keys, e.Key)
	}
	sort.Strings(keys)
	return keys
}

// checkOutput requires every output key to be a declared field of a static
// object. A dynamic object's fields come from the account, so only the leak
// walk applies.
func checkOutput(obj connectors.Object, output map[string]any) error {
	if obj.Dynamic {
		return nil
	}
	declared := make(map[string]bool, len(obj.Fields))
	for _, f := range obj.Fields {
		declared[f.Key] = true
	}
	var undeclared []string
	for k := range output {
		if !declared[k] {
			undeclared = append(undeclared, k)
		}
	}
	sort.Strings(undeclared)
	if len(undeclared) > 0 {
		return fmt.Errorf("connectortest: output for %s carries undeclared fields %v", obj.Name, undeclared)
	}
	return nil
}

// sameIdentity compares the id-like fields of two outputs: a probe adopting
// an interrupted write may read back fields (timestamps, links) the create
// response did not carry, but it must be the same record.
func sameIdentity(a, b map[string]any) bool {
	for _, k := range []string{"id", "row_index", "message_id", "event_id", "file_id", "folder_id"} {
		if av, ok := a[k]; ok {
			if bv, ok := b[k]; ok && fmt.Sprint(av) != fmt.Sprint(bv) {
				return false
			}
		}
	}
	return true
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(err.Error())
	b.WriteString(connectors.MessageOf(err))
	fmt.Fprintf(&b, "%+v", err)
	for e := errors.Unwrap(err); e != nil; e = errors.Unwrap(e) {
		b.WriteString(e.Error())
	}
	return b.String()
}

func findSecret(text string, secrets []string) string {
	for _, s := range secrets {
		if s != "" && strings.Contains(text, s) {
			return s
		}
	}
	return ""
}

// findSecretIn deep-walks a value for secret material, returning the path.
func findSecretIn(v any, secrets []string) string {
	return walk(reflect.ValueOf(v), "$", secrets)
}

func walk(v reflect.Value, path string, secrets []string) string {
	if !v.IsValid() {
		return ""
	}
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return ""
		}
		return walk(v.Elem(), path, secrets)
	case reflect.String:
		if findSecret(v.String(), secrets) != "" {
			return path
		}
	case reflect.Map:
		for _, k := range v.MapKeys() {
			if findSecret(fmt.Sprint(k.Interface()), secrets) != "" {
				return path + "." + fmt.Sprint(k.Interface())
			}
			if hit := walk(v.MapIndex(k), path+"."+fmt.Sprint(k.Interface()), secrets); hit != "" {
				return hit
			}
		}
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			if findSecret(string(v.Bytes()), secrets) != "" {
				return path
			}
			return ""
		}
		for i := range v.Len() {
			if hit := walk(v.Index(i), fmt.Sprintf("%s[%d]", path, i), secrets); hit != "" {
				return hit
			}
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if !v.Type().Field(i).IsExported() {
				continue
			}
			if hit := walk(v.Field(i), path+"."+v.Type().Field(i).Name, secrets); hit != "" {
				return hit
			}
		}
	}
	return ""
}

// MemoryEffects is an in-memory connectors.Effects for tests.
type MemoryEffects struct {
	mu      sync.Mutex
	records map[connectors.EffectKey]connectors.Effect
}

// NewMemoryEffects returns an empty store.
func NewMemoryEffects() *MemoryEffects {
	return &MemoryEffects{records: make(map[connectors.EffectKey]connectors.Effect)}
}

// Claim implements connectors.Effects.
func (m *MemoryEffects) Claim(_ context.Context, key connectors.EffectKey, fp []byte) (connectors.Effect, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.records[key]
	if ok && !(existing.State == connectors.EffectReleased && bytes.Equal(existing.Fingerprint, fp)) {
		return existing, false, nil
	}
	m.records[key] = connectors.Effect{State: connectors.EffectPending, Fingerprint: fp}
	return connectors.Effect{}, true, nil
}

// Complete implements connectors.Effects.
func (m *MemoryEffects) Complete(_ context.Context, key connectors.EffectKey, e connectors.Effect) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.records[key]; ok && cur.State != connectors.EffectPending {
		return nil
	}
	m.records[key] = e
	return nil
}

// Interrupt resets a completed claim to pending, as if the process died after
// dispatching and before recording the outcome.
func (m *MemoryEffects) Interrupt(key connectors.EffectKey) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.records[key]; ok {
		m.records[key] = connectors.Effect{State: connectors.EffectPending, Fingerprint: cur.Fingerprint}
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
