package phone_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/protecteddata"
	"github.com/shadwayhq/shadway-runtime/providers/phone"
	"github.com/shadwayhq/shadway-runtime/providers/phone/internal/retelltest"
)

// protectedCallExecution is a placement carrying one authorized disclosure, the
// shape the proxy hands the channel after materializing from the broker.
func protectedCallExecution(ref string, aliases []any, values map[string]string) shadway.Execution {
	ex := shadway.Execution{
		Action: shadway.Action{Name: phone.ActionCall, Params: map[string]any{
			"phone_number": "+14155550100", "objective": "confirm the delivery date",
			"protected_aliases": aliases,
		}},
		Credentials:    shadway.Credentials{Ref: ref},
		IdempotencyKey: "exec:t-prot:0:0",
	}
	ex.Protected = make(map[string]protecteddata.Plaintext, len(values))
	for alias, value := range values {
		ex.Action.ProtectedDisclosures = append(ex.Action.ProtectedDisclosures, shadway.ProtectedDisclosure{
			ParamKey: "protected_aliases", Alias: alias, AuthorizationID: "auth_" + alias,
		})
		ex.Protected[alias] = protecteddata.NewPlaintext([]byte(value))
	}
	return ex
}

// A disclosed projection reaches the voice agent as a namespaced dynamic
// variable, and nothing else about the call changes.
func TestCallCarriesDisclosedProjectionAsDynamicVariable(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	ch := newChannel(t, srv, newMemStore())
	ref := phone.PackNumber(phone.Number{E164: "+13025550123"})

	ex := protectedCallExecution(ref, []any{"identity_ssn"}, map[string]string{"identity_ssn": "6789"})
	res, err := ch.Execute(context.Background(), ex)
	if err != nil {
		t.Fatal(err)
	}
	if !res.OK {
		t.Fatalf("placement = %+v, want ok", res)
	}

	var body struct {
		Variables map[string]string `json:"retell_llm_dynamic_variables"`
	}
	if err := json.Unmarshal(srv.LastCreateBody(), &body); err != nil {
		t.Fatalf("create body is not valid JSON: %v", err)
	}
	if got := body.Variables["protected_identity_ssn"]; got != "6789" {
		t.Fatalf("protected variable = %q, want the disclosed projection", got)
	}
	if body.Variables["objective"] != "confirm the delivery date" {
		t.Fatalf("variables = %+v, want the objective preserved", body.Variables)
	}
	// The alias itself is not a dynamic variable, and nothing carries the raw key.
	if _, ok := body.Variables["identity_ssn"]; ok {
		t.Fatal("the alias leaked into the call context under its bare name")
	}
}

// An alias the runtime did not disclose contributes no variable. The call still
// goes out; the voice agent simply does not have that value.
func TestCallOmitsUndisclosedAliases(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	ch := newChannel(t, srv, newMemStore())
	ref := phone.PackNumber(phone.Number{E164: "+13025550123"})

	ex := protectedCallExecution(ref, []any{"identity_ssn", "account_password"}, map[string]string{"identity_ssn": "6789"})
	if _, err := ch.Execute(context.Background(), ex); err != nil {
		t.Fatal(err)
	}
	var body struct {
		Variables map[string]string `json:"retell_llm_dynamic_variables"`
	}
	if err := json.Unmarshal(srv.LastCreateBody(), &body); err != nil {
		t.Fatal(err)
	}
	if _, ok := body.Variables["protected_account_password"]; ok {
		t.Fatal("an undisclosed alias produced a dynamic variable")
	}
}

// The alias list is part of the replay identity: the same operation id with a
// different set of disclosed values is a different logical call, refused rather
// than dialed a second time.
func TestCallReplayWithDifferentAliasesIsRefused(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	ch := newChannel(t, srv, newMemStore())
	ref := phone.PackNumber(phone.Number{E164: "+13025550123"})

	first := protectedCallExecution(ref, []any{"identity_ssn"}, map[string]string{"identity_ssn": "6789"})
	if _, err := ch.Execute(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	second := protectedCallExecution(ref, []any{"member_id"}, map[string]string{"member_id": "4242"})
	res, err := ch.Execute(context.Background(), second)
	if err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Err != phone.ErrCodeCallRejected {
		t.Fatalf("replay under a different alias set = %+v, want a rejection", res)
	}
	if got := srv.Attempts(); got != 1 {
		t.Fatalf("POSTs = %d, want still 1", got)
	}
}

// A protected value must reach the wire as escaped bytes, never through a Go
// string. The proof that matters here is that the encoding is correct for bytes
// JSON must escape.
func TestCallEncodesProtectedBytesWithoutCorruption(t *testing.T) {
	srv := retelltest.NewServer()
	t.Cleanup(srv.Close)
	ch := newChannel(t, srv, newMemStore())
	ref := phone.PackNumber(phone.Number{E164: "+13025550123"})

	const awkward = "a\"b\\c\nd\te"
	ex := protectedCallExecution(ref, []any{"identity_ssn"}, map[string]string{"identity_ssn": awkward})
	if _, err := ch.Execute(context.Background(), ex); err != nil {
		t.Fatal(err)
	}
	raw := srv.LastCreateBody()
	var body struct {
		Variables map[string]string `json:"retell_llm_dynamic_variables"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("create body is not valid JSON: %v", err)
	}
	if got := body.Variables["protected_identity_ssn"]; got != awkward {
		t.Fatalf("decoded protected variable = %q, want %q", got, awkward)
	}
	// The raw byte sequence must be escaped on the wire, not passed through.
	if bytes.Contains(raw, []byte("a\"b")) {
		t.Fatal("protected bytes reached the wire unescaped")
	}
}
