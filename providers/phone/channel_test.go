package phone_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/providers/phone"
	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retelltest"
)

// newChannel builds a bound descriptor's channel over a fresh fake and store.
func newChannel(t *testing.T, srv *retelltest.Server, store phone.CallStore) shadway.Channel {
	t.Helper()
	p, err := phone.New(phone.Config{
		APIKey: retelltest.APIKey, BaseURL: srv.URL(),
		VoiceAgentID: "agent_default", VoiceAgentVersion: 2,
		Store: store, Clock: memClock{now: time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p.Descriptor().Channel
}

func callExecution(ref string) shadway.Execution {
	return shadway.Execution{
		Action: shadway.Action{Name: phone.ActionCall, Params: map[string]any{
			"phone_number": "+14155550100", "objective": "confirm the delivery date",
		}},
		Credentials:    shadway.Credentials{Ref: ref},
		IdempotencyKey: "exec:t-nored:0:0",
	}
}

// manifestStore stands in for the app CallStore: it records the granted namespaces
// the channel derived from the delegation and stamps a compiled tool manifest onto
// the claimed record, the two halves the channel is responsible for wiring.
type manifestStore struct {
	*memStore
	manifest      string
	gotNamespaces []string
}

func (s *manifestStore) ClaimCall(ctx context.Context, rec phone.CallRecord) (phone.CallRecord, bool, error) {
	s.gotNamespaces = rec.GrantedNamespaces
	rec.ToolManifest = s.manifest
	return s.memStore.ClaimCall(ctx, rec)
}

// TestCallCarriesToolManifest proves the channel derives the granted namespaces
// from the forwarded delegation and injects the store-compiled manifest into the
// same create-call POST that places the call.
func TestCallCarriesToolManifest(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	store := &manifestStore{memStore: newMemStore(), manifest: "email.send(to, subject, body)"}
	ch := newChannel(t, srv, store)
	ref := phone.PackNumber(phone.Number{E164: "+13025550123"})

	ex := callExecution(ref)
	ex.Authority.Delegation = shadway.DelegationChain{{Capabilities: []string{"email", "phone"}}}
	res, err := ch.Execute(context.Background(), ex)
	if err != nil || !res.OK {
		t.Fatalf("placement = %+v %v, want ok", res, err)
	}

	if want := []string{"email", "phone"}; !slicesEqual(store.gotNamespaces, want) {
		t.Fatalf("granted namespaces the store saw = %v, want %v", store.gotNamespaces, want)
	}

	var body struct {
		Variables map[string]string `json:"retell_llm_dynamic_variables"`
	}
	if err := json.Unmarshal(srv.LastCreateBody(), &body); err != nil {
		t.Fatalf("create body is not valid JSON: %v", err)
	}
	if got := body.Variables["shadway_tool_manifest"]; got != store.manifest {
		t.Fatalf("tool manifest variable = %q, want %q", got, store.manifest)
	}
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestCallStrictNoRedial is the crash proof: an ambiguous placement (a 5xx after
// the POST reached Retell) settles indeterminate and is NEVER re-POSTed on
// replay — the record stays attempting and exactly one create-call ever leaves.
func TestCallStrictNoRedial(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	store := newMemStore()
	ch := newChannel(t, srv, store)
	ref := phone.PackNumber(phone.Number{E164: "+13025550123"})

	srv.FailNextCall(503) // the first POST reaches Retell, then times out upstream
	res, err := ch.Execute(context.Background(), callExecution(ref))
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Err != phone.ErrCodeCallIndeterminate || !res.Indeterminate {
		t.Fatalf("ambiguous placement = %+v, want indeterminate", res)
	}
	if got := srv.Attempts(); got != 1 {
		t.Fatalf("after first attempt, POSTs = %d, want 1", got)
	}

	// The crash-replay: the same operation id is re-driven. It must NOT POST again.
	replay, err := ch.Execute(context.Background(), callExecution(ref))
	if err != nil {
		t.Fatal(err)
	}
	if replay.OK || replay.Err != phone.ErrCodeCallIndeterminate {
		t.Fatalf("replay = %+v, want indeterminate", replay)
	}
	if got := srv.Attempts(); got != 1 {
		t.Fatalf("replay re-dialed: POSTs = %d, want still 1", got)
	}
}

// TestCallSuccessReplay proves a successful placement dispatches exactly once and
// a replay returns the identical result without a second call.
func TestCallSuccessReplay(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	store := newMemStore()
	ch := newChannel(t, srv, store)
	ref := phone.PackNumber(phone.Number{E164: "+13025550123"})

	first, err := ch.Execute(context.Background(), callExecution(ref))
	if err != nil || !first.OK {
		t.Fatalf("placement failed: %+v %v", first, err)
	}
	if first.Output["status"] != phone.StatusRegistered || first.Output["call_id"] == "" {
		t.Fatalf("output = %+v, want registered with a call id", first.Output)
	}
	replay, err := ch.Execute(context.Background(), callExecution(ref))
	if err != nil {
		t.Fatal(err)
	}
	if replay.Output["call_id"] != first.Output["call_id"] {
		t.Fatalf("replay call id %v != first %v", replay.Output["call_id"], first.Output["call_id"])
	}
	if got := srv.Dispatches(); got != 1 {
		t.Fatalf("dispatches = %d, want exactly 1", got)
	}
}

// TestCallNumberUnassigned proves a task with no number assigned (empty ref) is a
// recorded rejection, not a placed call.
func TestCallNumberUnassigned(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	ch := newChannel(t, srv, newMemStore())

	res, err := ch.Execute(context.Background(), callExecution(""))
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Err != phone.ErrCodeNumberUnassigned {
		t.Fatalf("res = %+v, want number_unassigned", res)
	}
	if srv.Attempts() != 0 {
		t.Fatal("an unassigned call must not reach the backend")
	}
}

// TestCallInvalidNumberIsDefinitive proves a definitive 4xx becomes a recorded
// rejection that replays as the same rejection — never a second call.
func TestCallInvalidNumberIsDefinitive(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	store := newMemStore()
	ch := newChannel(t, srv, store)
	ref := phone.PackNumber(phone.Number{E164: "+13025550123"})

	srv.FailNextCall(400)
	res, err := ch.Execute(context.Background(), callExecution(ref))
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Err != phone.ErrCodeInvalidNumber {
		t.Fatalf("res = %+v, want invalid_number", res)
	}
	replay, err := ch.Execute(context.Background(), callExecution(ref))
	if err != nil {
		t.Fatal(err)
	}
	if replay.Err != phone.ErrCodeInvalidNumber {
		t.Fatalf("replay = %+v, want the same invalid_number rejection", replay)
	}
	if srv.Attempts() != 1 {
		t.Fatalf("a definitive rejection must not re-dial: POSTs = %d", srv.Attempts())
	}
}

// TestGetCallOwnership proves phone.get_call refuses a call id the calling task
// did not place, without any Retell read.
func TestGetCallOwnership(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	store := newMemStore()
	ch := newChannel(t, srv, store)

	// A call placed by ANOTHER task's ref.
	const foreignCallID = "call_foreign"
	srv.SeedCall(foreignCallID, "ended", "")
	store.seed(phone.CallRecord{
		OperationID:    "exec:t-other:0:0",
		TaskID:         "t-other",
		Ref:            phone.PackNumber(phone.Number{E164: "+13025559999"}),
		Status:         phone.CallRegistered,
		ProviderCallID: foreignCallID,
	})

	res, err := ch.Execute(context.Background(), shadway.Execution{
		Action:         shadway.Action{Name: phone.ActionGetCall, Params: map[string]any{"call_id": foreignCallID}},
		Credentials:    shadway.Credentials{Ref: phone.PackNumber(phone.Number{E164: "+13025550123"})},
		IdempotencyKey: "exec:t-mine:0:0",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Err != phone.ErrCodeReadFailed {
		t.Fatalf("cross-task read = %+v, want read_failed", res)
	}
}
