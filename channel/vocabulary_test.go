package channel_test

import (
	"context"
	"testing"

	"github.com/shadwayhq/shadway-runtime"
	"github.com/shadwayhq/shadway-runtime/channel"
)

// emailVocab is a small vocabulary exercising required params, types, and
// bounds — enough to drive every rejection class through the proxy.
func emailVocab(t *testing.T) shadway.Vocabulary {
	t.Helper()
	v, err := shadway.NewVocabulary(shadway.ActionSpec{
		Name: "email.send",
		Params: []shadway.ParamSpec{
			{Key: "to", Type: shadway.ParamStringList, Required: true},
			{Key: "subject", Type: shadway.ParamString, Required: true, MaxLen: 16},
			{Key: "body", Type: shadway.ParamString, Required: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// vocabProxy wires a registry with the vocabulary bound, returning the spies.
func vocabProxy(t *testing.T) (*channel.Proxy, *spyChannel, *spyResolver) {
	t.Helper()
	reg := channel.NewRegistry()
	ch := &spyChannel{result: shadway.Result{OK: true}}
	if err := reg.Bind("email", ch, channel.WithActions(emailVocab(t))); err != nil {
		t.Fatal(err)
	}
	res := &spyResolver{creds: shadway.Credentials{Secret: "s3cret"}}
	p, err := channel.NewProxy(reg, res)
	if err != nil {
		t.Fatal(err)
	}
	return p, ch, res
}

// TestProxyRejectsSpecViolations is the shape interlock: a proposal that
// fails its declared vocabulary must produce a recorded rejection — never a
// credential read, never a channel invocation, never a Go error.
func TestProxyRejectsSpecViolations(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		action  shadway.Action
		wantErr string
	}{
		{
			name:    "undeclared action",
			action:  shadway.Action{Name: "email.forward"},
			wantErr: channel.ErrCodeUnknownAction,
		},
		{
			name: "missing required param",
			action: shadway.Action{Name: "email.send", Params: map[string]any{
				"to": []string{"a@x.com"}, "body": "hi",
			}},
			wantErr: channel.ErrCodeInvalidParams,
		},
		{
			name: "unexpected param",
			action: shadway.Action{Name: "email.send", Params: map[string]any{
				"to": []string{"a@x.com"}, "subject": "q", "body": "hi", "bcc_all": true,
			}},
			wantErr: channel.ErrCodeInvalidParams,
		},
		{
			name: "wrong type",
			action: shadway.Action{Name: "email.send", Params: map[string]any{
				"to": "a@x.com", "subject": "q", "body": "hi",
			}},
			wantErr: channel.ErrCodeInvalidParams,
		},
		{
			name: "over max_len",
			action: shadway.Action{Name: "email.send", Params: map[string]any{
				"to": []string{"a@x.com"}, "subject": "wildly overlong subject line", "body": "hi",
			}},
			wantErr: channel.ErrCodeInvalidParams,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p, ch, res := vocabProxy(t)

			out, err := p.Execute(context.Background(), channel.ExecuteRequest{
				Capability:    "email",
				Action:        tc.action,
				Decision:      allow(),
				CredentialRef: "cred-1",
			})
			if err != nil {
				t.Fatalf("Execute returned a Go error (%v); a spec violation must be a recorded result", err)
			}
			if out.Result.OK || out.Result.Err != tc.wantErr {
				t.Fatalf("Result = {OK:%v Err:%q}, want {OK:false Err:%q}", out.Result.OK, out.Result.Err, tc.wantErr)
			}
			if _, ok := out.Result.Output["violations"]; !ok {
				t.Error("Result.Output carries no violations detail")
			}
			if res.calls != 0 {
				t.Errorf("resolver was called %d times for a malformed proposal; shape rejection must precede credential resolution", res.calls)
			}
			if ch.called {
				t.Error("channel was invoked for a malformed proposal")
			}
		})
	}
}

// TestProxyPassesConformingActionVerbatim proves validation is a filter, not a
// transform: a conforming action reaches the channel exactly as proposed.
func TestProxyPassesConformingActionVerbatim(t *testing.T) {
	t.Parallel()
	p, ch, res := vocabProxy(t)

	action := shadway.Action{Name: "email.send", Params: map[string]any{
		"to": []any{"a@x.com", "b@x.com"}, "subject": "quote", "body": "hello",
	}}
	out, err := p.Execute(context.Background(), channel.ExecuteRequest{
		Capability:    "email",
		Action:        action,
		Decision:      allow(),
		CredentialRef: "cred-1",
	})
	if err != nil || !out.Result.OK {
		t.Fatalf("Execute = %+v, %v; want OK", out.Result, err)
	}
	if !ch.called || ch.gotAction.Name != action.Name {
		t.Fatalf("channel got %q, want %q", ch.gotAction.Name, action.Name)
	}
	if res.calls != 1 {
		t.Fatalf("resolver calls = %d, want 1", res.calls)
	}
}

// TestVocabLessBindingSkipsValidation pins the transitional contract: a
// binding made without WithActions behaves exactly as before vocabularies
// existed, so pre-standard channels (deck, until its lift) are untouched.
func TestVocabLessBindingSkipsValidation(t *testing.T) {
	t.Parallel()
	reg := channel.NewRegistry()
	ch := &spyChannel{result: shadway.Result{OK: true}}
	if err := reg.Bind("email", ch); err != nil {
		t.Fatal(err)
	}
	p, err := channel.NewProxy(reg, &spyResolver{})
	if err != nil {
		t.Fatal(err)
	}

	out, err := p.Execute(context.Background(), channel.ExecuteRequest{
		Capability: "email",
		Action:     shadway.Action{Name: "email.anything", Params: map[string]any{"junk": 1}},
		Decision:   allow(),
	})
	if err != nil || !out.Result.OK || !ch.called {
		t.Fatalf("vocab-less binding rejected an action: %+v, %v, called=%v", out.Result, err, ch.called)
	}
}

// TestBindRejectsForeignVocabulary: a vocabulary declared for one capability
// cannot be bound under another — the mismatch is a wiring bug and fails at
// the composition root.
func TestBindRejectsForeignVocabulary(t *testing.T) {
	t.Parallel()
	reg := channel.NewRegistry()
	if err := reg.Bind("phone", &spyChannel{}, channel.WithActions(emailVocab(t))); err == nil {
		t.Fatal("Bind accepted an email vocabulary for the phone capability")
	}
	// The zero Vocabulary declares no capability and is likewise rejected.
	if err := reg.Bind("email", &spyChannel{}, channel.WithActions(shadway.Vocabulary{})); err == nil {
		t.Fatal("Bind accepted a zero vocabulary")
	}
}
